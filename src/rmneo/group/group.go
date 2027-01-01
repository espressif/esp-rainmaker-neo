// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package group

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"

	ddbu "github.com/espressif/esp-rainmaker-neo/src/awsutils/dynamodbutil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/lambdautil"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/customdata"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/sharing_request_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/user_group_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils/ids"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

	"github.com/espressif/esp-rainmaker-neo/src/espuser/auth"
	"github.com/espressif/esp-rainmaker-neo/src/espuser/db/user_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// Handlers map ErrGroupNotEmpty/ErrSubGroupNotEmpty to 409. Child nodes
// (IDs containing "--", see IsChildNode) are excluded from the count — they're
// managed by their parent and swept after the parent node is removed.
// ErrGroupAccessDenied/ErrSubGroupAccessDenied is mapped to a 4xx by handlers.
// ErrGroupDeleteForbidden/ErrSubGroupDeleteForbidden are mapped to 403: the caller can see the
// group/subgroup but lacks delete permission (e.g. secondary or subentity access), distinct
// from "not found/no access".
// ErrNodeAddForbidden is mapped to 403: the caller lacks group:editnodes on the target group (e.g. secondary access).
// ErrSubGroupNodesForbidden is mapped to 403: the caller can reach the subgroup but lacks group:editnodes (secondary or subentity access).
// ErrShareForbidden is mapped to 403: the caller is not a member, or lacks group:share.
var (
	ErrGroupNotEmpty           = errors.New("group not empty")
	ErrSubGroupNotEmpty        = errors.New("subgroup not empty")
	ErrGroupAccessDenied       = errors.New("group does not exist or access denied")
	ErrSubGroupAccessDenied    = errors.New("subgroup does not exist or access denied")
	ErrNodeAccessDenied        = errors.New("node is not in the group or not shared with the caller")
	ErrGroupDeleteForbidden    = errors.New("insufficient permissions to delete group")
	ErrSubGroupDeleteForbidden = errors.New("insufficient permissions to delete subgroup")
	ErrNodeAddForbidden        = errors.New("insufficient permissions to add node to group")
	ErrSubGroupNodesForbidden  = errors.New("insufficient permissions to edit subgroup nodes")
	ErrNotMatterCapable        = errors.New("group does not have Matter capability")
	ErrCapabilityAlreadyExists = errors.New("group already has capability")
	ErrSelfSharingRequest      = errors.New("cannot accept or reject your own sharing request")
	ErrShareForbidden          = errors.New("insufficient permissions to share this group")
)

// IsChildNode reports whether nodeID denotes a child (sub-)node under the
// RainMaker "--" naming convention: an ID of the form "<parent>--<suffix>"
// names a node lifecycle-managed by the parent named before the "--". Such
// nodes are added to and removed from groups by their parent's flow, not by end
// users — core enforces this generically (group emptiness ignores them, and the
// user-flow group-removal handler rejects direct removal).
func IsChildNode(nodeID string) bool {
	return strings.Contains(nodeID, "--")
}

// ContainsNonChildNode reports whether entries hold any non-child node. Used for
// group/subgroup emptiness, which ignores parent-managed child nodes.
func ContainsNonChildNode(entries map[string]*group_node_db.GroupNode) bool {
	for nodeID := range entries {
		if !IsChildNode(nodeID) {
			return true
		}
	}
	return false
}

type SubGroup struct {
	SubGroupID       string
	SubGroupName     string
	NodeGroupEntries map[string]*group_node_db.GroupNode // node_id -> group_node_item
	CustomData       customdata.EntityCustomData         // filled only by LoadCustomData
}

type Group struct {
	GroupID          string
	GroupName        string
	AccessType       utils.GroupAccessType
	NodeGroupEntries map[string]*group_node_db.GroupNode // node_id -> group_node_item
	SubGroups        []SubGroup                          // subgroup_id -> node_id -> group_node_item
	Capabilities     []string
	CapabilityData   map[string]map[string]interface{}
	CustomData       customdata.EntityCustomData // filled only by LoadCustomData
}

type GroupInDB struct {
	GroupID    string `json:"group_id"`
	GroupName  string `json:"group_name"`
	SubGroupID string `json:"sub_group_id,omitempty"`
}

// CreateGroupOptions contains optional parameters for group creation
type CreateGroupOptions struct {
	Capabilities []string                   `json:"capabilities,omitempty"`
	CustomData   customdata.CustomDataPatch `json:"custom_data,omitempty"` // nil writes no custom-data entry
}

// CreateGroupForUserWithOptions creates a new top-level group with optional capabilities.
// If opts is nil, a basic group without capabilities is created.
func CreateGroupForUserWithOptions(ctx *rmngctx.RmngContext, groupName string, opts *CreateGroupOptions) (*Group, error) {
	groupDB := group_db.NewGroupDB(ctx)
	userGroupDB := user_group_db.NewUserGroupDB(ctx)

	var group *Group
	var err error
	// Map of capability name to its data (each capability's data stored in separate column)
	var capabilityData map[string]map[string]interface{}

	var capabilities []string
	var customData customdata.CustomDataPatch
	if opts != nil {
		capabilities = opts.Capabilities
		customData = opts.CustomData
	}
	if err := ValidateCapabilities(capabilities); err != nil {
		return nil, rmerror.NewRMError(err, "invalid capabilities")
	}
	// The groupCreator is the group's primary; the checks do not depend on the group id, which is not chosen yet.
	groupCreator, _ := buildCustomDataCaller(ctx, "", utils.GroupPrimaryAccess)
	if err := customdata.ValidateInitialCustomData(newGroupCustomDataEntity(""), groupCreator, customData); err != nil {
		return nil, rmerror.NewRMError(errors.Join(ErrInvalidInitialCustomData, err), "invalid custom data in group create").WithClientStatus(rmerror.NewRMError(err, "").ClientError())
	}

	for i := 0; i < 3; i++ {
		groupID := ids.GenerateGroupID()
		group = &Group{
			GroupID:   groupID,
			GroupName: groupName,
		}

		// Generate capability data with the actual groupID (regenerated each retry).
		capabilityData, err = generateCapabilityData(ctx, group, capabilities)
		if err != nil {
			return nil, err
		}

		err = groupDB.CreateGroupWithCapabilities(groupID, groupName, capabilities, capabilityData)
		if err == nil {
			// Populate the group with capability data before returning
			group.Capabilities = capabilities
			group.CapabilityData = capabilityData
			break
		}
		if !ddbu.IsConditionFailed(err) {
			return nil, rmerror.NewRMError(err, "failed to create group in DynamoDB")
		}
		// If we reach here, it means we had a duplicate groupID. We'll retry in the next iteration.
	}

	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to create unique group after 3 attempts")
	}

	err = userGroupDB.CreateUserGroup(group.GroupID)
	if err != nil {
		// Delete the group we just created
		deleteErr := groupDB.DeleteGroup(group.GroupID)
		if deleteErr != nil {
			// Log the error, but don't return it as the primary error
			rlog.Error(ctx).Err(deleteErr).Send()
		}
		return nil, rmerror.NewRMError(err, "failed to associate user with group")
	}

	// Call OnUserJoinGroup for the creator for each capability
	if err := invokeCapabilityOnUserJoinGroup(ctx, group.GroupID, ctx.Accessor.GetID(), group.Capabilities); err != nil {
		rlog.Error(ctx).Err(err).Msg("Failed to invoke OnUserJoinGroup for capabilities")
		// Don't fail the group creation, just log the error
	}

	// With no custom_data there is no item yet: a GET reads {} and the first PATCH creates it.
	if len(customData) > 0 {
		if err := customdata.CreateInitialCustomData(ctx, newGroupCustomDataEntity(group.GroupID), groupCreator, customData); err != nil {
			// The row stays, so keep the reason's status; read it before the join, since rmerror follows single-error unwraps only.
			status, reason := rmerror.NewRMError(err, "").ClientError()
			return nil, rmerror.NewRMError(errors.Join(ErrCustomDataNotSaved, err), "failed to save custom data of a new entity").WithClientStatus(status, fmt.Sprintf("%s was created, but its custom data was not saved: %s. Send it with PATCH", "Group "+group.GroupID, reason))
		}
	}

	return group, nil
}

// generateCapabilityData runs each capability's OnGroupCreate to produce the per-group
// data map (capability name -> DB fields). Shared by group creation and enabling
// capabilities on an existing group. Returns nil for an empty capability list.
func generateCapabilityData(ctx *rmngctx.RmngContext, group *Group, capabilities []string) (map[string]map[string]interface{}, error) {
	if len(capabilities) == 0 {
		return nil, nil
	}
	data := make(map[string]map[string]interface{})
	for _, capName := range capabilities {
		cap, ok := GetCapability(capName)
		if !ok {
			return nil, rmerror.NewRMError(nil, "capability is not registered: "+capName)
		}
		capData, err := cap.OnGroupCreate(ctx, group)
		if err != nil {
			return nil, rmerror.NewRMError(err, "failed to create capability data for "+capName)
		}
		data[capName] = capData.DBFields
	}
	return data, nil
}

// invokeCapabilityOnUserJoinGroup calls OnUserJoinGroup for userID for each capability of a group
func invokeCapabilityOnUserJoinGroup(ctx *rmngctx.RmngContext, groupID string, userID string, capabilities []string) error {
	for _, capName := range capabilities {
		cap, ok := GetCapability(capName)
		if !ok {
			continue
		}
		if err := cap.OnUserJoinGroup(ctx, groupID, userID); err != nil {
			return rmerror.NewRMError(err, "failed to invoke OnUserJoinGroup for capability "+capName)
		}
	}
	return nil
}

// invokeCapabilityOnUserExitGroup calls OnUserExitGroup for all capabilities of a group
func invokeCapabilityOnUserExitGroup(ctx *rmngctx.RmngContext, groupID string, userID string, accessType string, capabilities []string) error {
	for _, capName := range capabilities {
		cap, ok := GetCapability(capName)
		if !ok {
			continue
		}
		if err := cap.OnUserExitGroup(ctx, groupID, userID, accessType); err != nil {
			return rmerror.NewRMError(err, "failed to invoke OnUserExitGroup for capability "+capName)
		}
	}
	return nil
}

// GetUserGroupAccess checks the caller's access to the given group ID and
// populates their permissions. Succeeds for primary and secondary access. It does not succeed for subentity access.
func GetUserGroupAccess(ctx *rmngctx.RmngContext, groupID string) (utils.GroupAccessType, error) {
	userGroupDB := user_group_db.NewUserGroupDB(ctx)
	userGroupEntry, err := userGroupDB.GetUserGroup(groupID)
	if err != nil {
		return utils.GroupAccessType(""), err
	}
	return userGroupEntry.AccessType, nil
}

// GetUserSubGroupAccess verifies the caller has access to the given subgroup — either
// group-level access to the parent (primary/secondary) or subentity access that
// includes this specific subGroupID. Populates caller permissions on success.
func GetUserSubGroupAccess(ctx *rmngctx.RmngContext, parentGroupID, subGroupID string) (utils.GroupAccessType, error) {
	userGroupDB := user_group_db.NewUserGroupDB(ctx)
	userGroupEntry, err := userGroupDB.GetUserSubGroup(parentGroupID, subGroupID)
	if err != nil {
		return utils.GroupAccessType(""), err
	}
	return userGroupEntry.AccessType, nil
}

// GetUserNodeAccess grants the caller access to one node of the group without listing the group's nodes.
func GetUserNodeAccess(ctx *rmngctx.RmngContext, groupID, nodeID string) (*group_node_db.GroupNode, error) {
	grants, err := grantsForPrincipal(ctx, groupID)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to read the caller's grant")
	}
	if len(grants) == 0 {
		return nil, ErrGroupAccessDenied
	}
	row, err := group_node_db.NewGroupNodeDB(ctx).GetGroupNode(groupID, nodeID)
	if errors.Is(err, group_node_db.ErrNodeNotInGroup) {
		return nil, ErrNodeAccessDenied
	}
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to check the caller's access to the node")
	}
	return row, nil
}

// GetUserGroupSubgroupAccessWithData returns the caller's grant on groupID and populates their permissions. Unlike GetUserGroupAccess it succeeds for subentity access. Only GroupID, AccessType and the shared SubGroups' IDs are filled: {access: subentity, sub_entity_ids: ["s1"]} -> Group{AccessType: subentity, SubGroups: [{SubGroupID: "s1"}]}.
func GetUserGroupSubgroupAccessWithData(ctx *rmngctx.RmngContext, groupID string) (Group, error) {
	entries, err := user_group_db.NewUserGroupDB(ctx).ListGroupsForUser(groupID)
	if err != nil {
		return Group{}, rmerror.NewRMError(err, "failed to get user group")
	}
	if len(entries) == 0 {
		return Group{}, rmerror.NewRMError(ErrGroupAccessDenied, "caller has no grant on the group").WithClientStatus(http.StatusForbidden, "User does not have access to this group")
	}
	g := Group{GroupID: entries[0].GroupID, AccessType: entries[0].AccessType}
	for _, subGroupID := range entries[0].SubEntityIDs {
		g.SubGroups = append(g.SubGroups, SubGroup{SubGroupID: subGroupID})
	}
	// A subentity grant whose shared subgroups are all gone reaches nothing, so it is no access rather than the whole group.
	if !g.HasWholeGroupAccess() && len(g.SubGroups) == 0 {
		return Group{}, rmerror.NewRMError(ErrGroupAccessDenied, "grant covers no subgroup").WithClientStatus(http.StatusForbidden, "User does not have access to this group")
	}
	return g, nil
}

// NarrowToSubGroup limits g to one subgroup: a subentity grant must already share it, a whole-group grant reaches any subgroup that exists. An empty subGroupID returns g unchanged. Group{AccessType: primary} narrowed to "s1" -> Group{AccessType: subentity, SubGroups: [{SubGroupID: "s1"}]}.
func (g Group) NarrowToSubGroup(ctx *rmngctx.RmngContext, subGroupID string) (Group, error) {
	if subGroupID == "" {
		return g, nil
	}

	narrowed := Group{GroupID: g.GroupID, AccessType: utils.GroupSubEntityAccess, SubGroups: []SubGroup{{SubGroupID: subGroupID}}}
	if !g.HasWholeGroupAccess() {
		if !slices.ContainsFunc(g.SubGroups, func(sg SubGroup) bool { return sg.SubGroupID == subGroupID }) {
			return Group{}, rmerror.NewRMError(ErrSubGroupAccessDenied, "subgroup is not shared with the caller").WithClientStatus(http.StatusForbidden, "User does not have access to this subgroup")
		}
		return narrowed, nil
	}
	isSubGroup, err := group_db.NewGroupDB(ctx).IsSubGroup(g.GroupID, subGroupID)
	if err != nil {
		return Group{}, rmerror.NewRMError(err, "failed to check subgroup")
	}
	if !isSubGroup {
		return Group{}, rmerror.NewRMError(ErrSubGroupAccessDenied, "subgroup does not exist").WithClientStatus(http.StatusBadRequest, "Subgroup not found")
	}
	return narrowed, nil
}

// HasWholeGroupAccess decides by access type, not by an empty subgroup list, so a subentity member whose shared subgroups are all gone covers nothing. A Group loaded without its access type is not whole access.
func (g Group) HasWholeGroupAccess() bool {
	return g.AccessType == utils.GroupPrimaryAccess || g.AccessType == utils.GroupSecondaryAccess
}

// CreateSubGroup applies first-write defaults for the creator's role on the parent group.
func CreateSubGroup(ctx *rmngctx.RmngContext, parentGroupID, subGroupName string, customData customdata.CustomDataPatch) (*SubGroup, error) {
	groupDB := group_db.NewGroupDB(ctx)

	var subGroup *SubGroup

	// Check that we have access to the parent group
	access, err := GetUserGroupAccess(ctx, parentGroupID)
	if err != nil {
		return nil, rmerror.NewRMError(err, "parent group does not exist")
	}
	// The checks do not depend on the subgroup id, which is not chosen yet.
	subgroupCreator, _ := buildCustomDataCaller(ctx, parentGroupID, access)
	if err := customdata.ValidateInitialCustomData(newSubgroupCustomDataEntity(parentGroupID, ""), subgroupCreator, customData); err != nil {
		return nil, rmerror.NewRMError(errors.Join(ErrInvalidInitialCustomData, err), "invalid custom data in subgroup create").WithClientStatus(rmerror.NewRMError(err, "").ClientError())
	}

	for i := 0; i < 5; i++ {
		subGroupID := ids.GenerateSubGroupID()
		err = groupDB.CreateSubGroup(parentGroupID, subGroupName, subGroupID)
		if err == nil {
			subGroup = &SubGroup{
				SubGroupID:   subGroupID,
				SubGroupName: subGroupName,
			}
			break
		}
		if !ddbu.IsConditionFailed(err) {
			return nil, rmerror.NewRMError(err, "failed to create subgroup in DynamoDB")
		}
		// If we reach here, it means we had a duplicate subGroupID. We'll retry in the next iteration.
	}

	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to create unique subgroup after 3 attempts")
	}

	if len(customData) > 0 {
		if err := customdata.CreateInitialCustomData(ctx, newSubgroupCustomDataEntity(parentGroupID, subGroup.SubGroupID), subgroupCreator, customData); err != nil {
			// The row stays, so keep the reason's status; read it before the join, since rmerror follows single-error unwraps only.
			status, reason := rmerror.NewRMError(err, "").ClientError()
			return nil, rmerror.NewRMError(errors.Join(ErrCustomDataNotSaved, err), "failed to save custom data of a new entity").WithClientStatus(status, fmt.Sprintf("%s was created, but its custom data was not saved: %s. Send it with PATCH", "Subgroup "+subGroup.SubGroupID, reason))
		}
	}

	return subGroup, nil
}

// ListUserAccessibleGroups returns a map of groups and subgroups that the user has access to
// For example, if user has access to group1 and subgroup2a and subgroup2b, the function will return:
//
//	{
//		"groups": ["group1"],
//		"subgroups": {"group2":["subgroup2a", "subgroup2b"]}
//	}
func ListUserAccessibleGroups(ctx *rmngctx.RmngContext) (map[string]interface{}, error) {
	userGroupDB := user_group_db.NewUserGroupDB(ctx)
	userGroupEntry, err := userGroupDB.ListGroupsForUser("")
	if err != nil {
		return nil, err
	}

	group_access := make(map[string]interface{})
	group_access["groups"] = []string{}
	group_access["subgroups"] = make(map[string][]string)
	for _, group := range userGroupEntry {
		if len(group.SubEntityIDs) == 0 {
			group_access["groups"] = append(group_access["groups"].([]string), group.GroupID)
		} else {
			if _, ok := group_access["subgroups"].(map[string][]string)[group.GroupID]; !ok {
				group_access["subgroups"].(map[string][]string)[group.GroupID] = []string{}
			}
			group_access["subgroups"].(map[string][]string)[group.GroupID] = group.SubEntityIDs
		}
	}

	return group_access, nil
}

// ListGroupsForUser retrieves all groups the caller can see, including their subgroups.
// It returns a slice of Group objects and any error that occurred.
func ListGroupsForUser(ctx *rmngctx.RmngContext, loadNodes bool) ([]Group, error) {
	return listGroupsForPrincipal(ctx, "", loadNodes)
}

// ListGroupForUser retrieves the group with the given groupId along with its subgroups and nodes,
// if the caller can see it. An empty result means no access or no such group.
func ListGroupForUser(ctx *rmngctx.RmngContext, groupId string, loadNodes bool) ([]Group, error) {
	return listGroupsForPrincipal(ctx, groupId, loadNodes)
}

// ListUsersForGroupOrSubGroup lists all users that have access to the specified group or sub-group.
// Returns a map of userID -> accessType.
func ListUsersForGroupOrSubGroup(ctx *rmngctx.RmngContext, groupId string, subGroupIDs []string) (map[string]utils.GroupAccessType, error) {
	userGroupDB := user_group_db.NewUserGroupDB(ctx)
	return userGroupDB.ListUsersForGroupOrSubGroup(groupId, subGroupIDs)
}

// groupGrant is one group a caller may see and the access they hold on it. Where grants come from
// is the only thing that differs between principals; turning them into loaded groups is shared.
type groupGrant struct {
	GroupID    string
	AccessType utils.GroupAccessType
}

// listGroupsForPrincipal returns the groups the caller can see, or only groupId when given; grantsForPrincipal is the one place users and devices differ.
func listGroupsForPrincipal(ctx *rmngctx.RmngContext, groupId string, loadNodes bool) ([]Group, error) {
	grants, err := grantsForPrincipal(ctx, groupId)
	if err != nil {
		return nil, err
	}
	return loadGrantedGroups(ctx, grants, loadNodes)
}

func grantsForPrincipal(ctx *rmngctx.RmngContext, groupId string) ([]groupGrant, error) {
	if dev, ok := ctx.Accessor.(rmngctx.NodeScopedAccessor); ok {
		return deviceGrants(ctx, dev, groupId), nil
	}
	return userGrants(ctx, groupId)
}

// userGrants reads a user's grants from their user-group-assoc rows.
func userGrants(ctx *rmngctx.RmngContext, groupId string) ([]groupGrant, error) {
	entries, err := user_group_db.NewUserGroupDB(ctx).ListGroupsForUser(groupId)
	if err != nil {
		return nil, err
	}
	grants := make([]groupGrant, 0, len(entries))
	for _, entry := range entries {
		grants = append(grants, groupGrant{GroupID: entry.GroupID, AccessType: entry.AccessType})
	}
	return grants, nil
}

// deviceGrants yields the single group a device principal is bound to, or nothing.
//
// The group was read from the node's live membership when the context was built (see
// rmneo/principal), so a node moved between groups follows the move on its next request, matching
// how the MQTT plane revokes via the group_id attribute. The grant is re-checked here rather than
// trusted, so the DB-layer gate stays the authority. Out of scope yields no grant rather than an
// error, so callers keep their existing "did I find the group" check.
func deviceGrants(ctx *rmngctx.RmngContext, dev rmngctx.NodeScopedAccessor, groupId string) []groupGrant {
	scoped := dev.ScopedGroupID()
	if scoped == "" || (groupId != "" && groupId != scoped) {
		return nil
	}
	if err := ctx.IsAuthorized(utils.GroupListSubEntities, scoped); err != nil {
		return nil
	}
	return []groupGrant{{GroupID: scoped, AccessType: utils.GroupDeviceAccess}}
}

// loadGrantedGroups turns grants into groups with their subgroups and, if asked, their nodes.
// Loading nodes is also what grants the caller per-node access on the group's members.
func loadGrantedGroups(ctx *rmngctx.RmngContext, grants []groupGrant, loadNodes bool) ([]Group, error) {
	var groups []Group
	for _, grant := range grants {
		group, err := LoadGroup(ctx, grant.GroupID)
		if err != nil {
			return nil, err
		}
		group.AccessType = grant.AccessType
		if loadNodes {
			if err := group.LoadNodes(ctx); err != nil {
				return nil, err
			}
		}
		groups = append(groups, *group)
	}
	return groups, nil
}

// LoadGroup populates the group with its name, subgroups, and capability data
func LoadGroup(ctx *rmngctx.RmngContext, groupID string) (*Group, error) {
	groupDB := group_db.NewGroupDB(ctx)

	dbGroups, err := groupDB.ListRowsWithGroupID(groupID)
	if err != nil {
		return nil, err
	}

	group := &Group{
		GroupID: groupID,
	}
	var subGroups []SubGroup
	for _, dbGroup := range dbGroups {
		if dbGroup.SubGroupID == "NONE" {
			group.GroupID = dbGroup.GroupID
			group.GroupName = dbGroup.GroupName
			group.Capabilities = dbGroup.Capabilities
			group.CapabilityData = dbGroup.CapabilityData
		} else {
			subGroups = append(subGroups, SubGroup{
				SubGroupID:   dbGroup.SubGroupID,
				SubGroupName: dbGroup.GroupName,
			})
		}
	}
	group.SubGroups = subGroups
	return group, nil
}

// GetGroupByID retrieves a group by its ID, including capability data
func GetGroupByID(ctx *rmngctx.RmngContext, groupID string) (*Group, error) {
	groupDB := group_db.NewGroupDB(ctx)

	dbGroup, err := groupDB.GetGroupByID(groupID)
	if err != nil {
		return nil, err
	}

	return &Group{
		GroupID:        dbGroup.GroupID,
		GroupName:      dbGroup.GroupName,
		Capabilities:   dbGroup.Capabilities,
		CapabilityData: dbGroup.CapabilityData,
	}, nil
}

// AddCapabilitiesToGroup enables one or more capabilities on an existing group.
// Owner-only access is enforced by AddCapability's IsAuthorized check at the DB layer.
// Each capability's per-group data is generated via its OnGroupCreate hook, and every
// existing member is provisioned via its OnUserJoinGroup hook — so capability-specific
// behaviour (e.g. Matter) stays behind the capability abstraction.
func AddCapabilitiesToGroup(ctx *rmngctx.RmngContext, groupID string, capabilities []string) (*Group, error) {
	if len(capabilities) == 0 {
		return nil, rmerror.NewRMError(nil, "no capabilities provided")
	}

	if err := ValidateCapabilities(capabilities); err != nil {
		return nil, rmerror.NewRMError(err, "invalid capabilities")
	}

	// Populates the caller's permissions for the DB authorization checks below.
	// Wrap the ErrGroupAccessDenied sentinel (not the raw err) so callers can
	// errors.Is it to a 4xx, matching UpdateGroup/DeleteSubGroup.
	if _, err := GetUserGroupAccess(ctx, groupID); err != nil {
		return nil, rmerror.NewRMError(ErrGroupAccessDenied, "group does not exist or access denied")
	}

	groupDB := group_db.NewGroupDB(ctx)
	grp := &Group{
		GroupID:        groupID,
		CapabilityData: make(map[string]map[string]interface{}),
	}

	capabilityData, err := generateCapabilityData(ctx, grp, capabilities)
	if err != nil {
		return nil, err
	}

	for _, capName := range capabilities {
		// AddCapability rejects an already-enabled capability via a conditional write.
		if err := groupDB.AddCapability(groupID, capName, capabilityData[capName]); err != nil {
			if ddbu.IsConditionFailed(err) {
				return nil, rmerror.NewRMError(ErrCapabilityAlreadyExists, "group already has capability: "+capName)
			}
			return nil, rmerror.NewRMError(err, "failed to enable capability "+capName+" on group")
		}
		grp.Capabilities = append(grp.Capabilities, capName)
		grp.CapabilityData[capName] = capabilityData[capName]
	}

	// Provision per-user capability state for every existing member, as if each joined
	// the newly-enabled capabilities. Hooks are idempotent per capability.
	members, err := user_group_db.NewUserGroupDB(ctx).ListAllUsersForGroup(groupID)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to list group members")
	}
	for _, member := range members {
		if err := invokeCapabilityOnUserJoinGroup(ctx, groupID, member.UserID, capabilities); err != nil {
			rlog.Error(ctx).Err(err).Str("user_id", member.UserID).Msg("Failed to provision capability state for member")
		}
	}

	return grp, nil
}

func IsSubGroup(ctx *rmngctx.RmngContext, groupID, subGroupID string) (bool, error) {
	groupDB := group_db.NewGroupDB(ctx)

	return groupDB.IsSubGroup(groupID, subGroupID)
}

// UpdateGroup updates the information of a group
func UpdateGroup(ctx *rmngctx.RmngContext, groupID string, groupName string) error {
	if err := requireGroupAccess(ctx, groupID); err != nil {
		return err
	}

	groupDB := group_db.NewGroupDB(ctx)
	if err := groupDB.UpdateGroup(groupID, groupName); err != nil {
		return rmerror.NewRMError(err, "failed to update group information")
	}

	return nil
}

// UpdateSubGroup updates the information of a subgroup
func UpdateSubGroup(ctx *rmngctx.RmngContext, groupID string, subGroupID string, subGroupName string) error {
	// Check that we have access to the parent group OR the specific subgroup
	_, err := GetUserSubGroupAccess(ctx, groupID, subGroupID)
	if err != nil {
		return rmerror.NewRMError(errors.Join(ErrSubGroupAccessDenied, err), "subgroup does not exist or access denied")
	}

	// Update the subgroup
	groupDB := group_db.NewGroupDB(ctx)
	err = groupDB.UpdateSubGroup(groupID, subGroupID, subGroupName)
	if err != nil {
		return rmerror.NewRMError(err, "failed to update subgroup information")
	}

	return nil
}

// DeleteGroup deletes an empty group and its pending sharing requests. Returns ErrGroupNotEmpty if any user node or subgroup remains.
func DeleteGroup(ctx *rmngctx.RmngContext, groupID string) error {
	userGroupDB := user_group_db.NewUserGroupDB(ctx)

	if err := requireGroupAccess(ctx, groupID); err != nil {
		return err
	}

	// Load-bearing for the wipe dispatched at the end: that runs under the system actor, which authorizes nothing, so this is the only check between a caller holding GroupDeleteAutomation but not GroupDelete and the loss of a group's automations.
	if err := ctx.IsAuthorized(utils.GroupDelete, groupID); err != nil {
		return rmerror.NewRMError(errors.Join(ErrGroupDeleteForbidden, err), "insufficient permissions to delete group")
	}

	// Reject if any subgroup exists (LoadGroup surfaces empty ones too,
	// which GetGroupNodes would miss) or any user node is attached.
	loaded, err := LoadGroup(ctx, groupID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to load group")
	}
	if len(loaded.SubGroups) > 0 {
		return ErrGroupNotEmpty
	}
	grpNodes, _, err := GetGroupNodes(ctx, groupID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to enumerate group nodes")
	}
	if ContainsNonChildNode(grpNodes) {
		return ErrGroupNotEmpty
	}

	// Before the group's rows, so a failure here leaves the group whole and the caller can retry.
	if err := sharing_request_db.NewSharingRequestDB(ctx).DeleteGroupSharingRequests(groupID); err != nil {
		return rmerror.NewRMError(err, "failed to delete the group's sharing requests")
	}

	groupDB := group_db.NewGroupDB(ctx)
	err = groupDB.DeleteGroup(groupID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to delete group")
	}

	err = userGroupDB.DeleteUserGroupByGroupID(groupID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to delete user-group mappings")
	}

	// After the rows, so a PATCH that starts later finds no row and cannot recreate the data; a leftover is unreachable once the group is gone.
	if err := customdata.DeleteCustomData(ctx, newGroupCustomDataEntity(groupID)); err != nil {
		rlog.Warn(ctx).Err(err).Str("groupID", groupID).Msg("failed to delete custom data of deleted group")
	}

	CleanupGroupAsync(ctx, groupID)

	return nil
}

type nodeDataResetEvent struct {
	NodeIDs     []string `json:"node_ids"`
	OldGroupID  string   `json:"old_group_id"`
	GroupDelete bool     `json:"group_delete"`
}

func CleanupGroupAsync(ctx *rmngctx.RmngContext, groupID string) {
	event := nodeDataResetEvent{OldGroupID: groupID, GroupDelete: true}
	if err := lambdautil.InvokeAsync(ctx.Context, os.Getenv("NODE_DATA_RESET_FUNCTION_NAME"), event); err != nil {
		rlog.Error(ctx).Err(err).Str("groupID", groupID).Msg("failed to invoke automation cleanup for deleted group")
	}
}

// DeleteSubGroup deletes an empty subgroup and its pending sharing requests, and removes it from every user's sub_entity_ids. Returns ErrSubGroupNotEmpty if any user node still carries the subgroup tag; child nodes do not count and stay in the parent group.
func DeleteSubGroup(ctx *rmngctx.RmngContext, groupID string, subGroupID string) error {
	if subGroupID == sharing_request_db.WholeGroupSubEntityID {
		return rmerror.NewRMError(group_db.ErrSubGroupNotFound, "the whole-group marker is not a subgroup")
	}

	_, err := GetUserSubGroupAccess(ctx, groupID, subGroupID)
	if err != nil {
		return rmerror.NewRMError(errors.Join(ErrSubGroupAccessDenied, err), "subgroup does not exist or access denied")
	}

	// Early exit
	if err := ctx.IsAuthorized(utils.GroupDeleteSubGroup, groupID); err != nil {
		return rmerror.NewRMError(errors.Join(ErrSubGroupDeleteForbidden, err), "insufficient permissions to delete subgroup")
	}

	_, subgrpNodes, err := GetGroupNodes(ctx, groupID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to enumerate group nodes")
	}
	if ContainsNonChildNode(subgrpNodes[subGroupID]) {
		return ErrSubGroupNotEmpty
	}

	// Before the subgroup row: once it is gone, a retry of a failed delete is refused as not found.
	if err := sharing_request_db.NewSharingRequestDB(ctx).DeleteSubGroupSharingRequests(groupID, subGroupID); err != nil {
		return rmerror.NewRMError(err, "failed to delete the subgroup's sharing requests")
	}

	groupDB := group_db.NewGroupDB(ctx)
	err = groupDB.DeleteSubGroup(groupID, subGroupID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to delete subgroup")
	}

	// After the row, so a later PATCH cannot recreate the data (custom-data.md Known limitations).
	if err := customdata.DeleteCustomData(ctx, newSubgroupCustomDataEntity(groupID, subGroupID)); err != nil {
		rlog.Warn(ctx).Err(err).Str("subGroupID", subGroupID).Msg("failed to delete custom data of deleted subgroup")
	}

	userGroupDB := user_group_db.NewUserGroupDB(ctx)
	err = userGroupDB.DeleteUserSubgroupBySubgroupID(groupID, subGroupID)
	if err != nil {
		rlog.Error(ctx).Err(err).Msg("Failed to clean up user-subgroup mappings")
		// Don't fail the deletion — the subgroup is already removed
	}

	return nil
}

// CheckCanShareGroup returns ErrShareForbidden unless the caller is a member of groupID holding group:share. It never looks at an invitee, so callers can run it before resolving one.
func CheckCanShareGroup(ctx *rmngctx.RmngContext, groupID string) error {
	if _, err := GetUserGroupAccess(ctx, groupID); err != nil {
		return rmerror.NewRMError(errors.Join(ErrShareForbidden, err), "insufficient permissions to share this group")
	}
	if err := ctx.IsAuthorized(utils.GroupShare, groupID); err != nil {
		return rmerror.NewRMError(errors.Join(ErrShareForbidden, err), "insufficient permissions to share this group")
	}
	return nil
}

// ShareTarget names a sharing request's invitee. UserID is the resolved account, empty when Username resolved to none; Username is what the sharer typed, empty for a QR-code request.
type ShareTarget struct {
	UserID   string
	Username string
}

// ShareGroupWithTarget with an empty target is the QR-code flow: anyone holding the returned request ID can claim it, and a Username with no UserID stores a decoy request (see sharing_request_db).
func ShareGroupWithTarget(ctx *rmngctx.RmngContext, groupID string, target ShareTarget, accessType utils.GroupAccessType, primaryUserInfo auth.UserInfo) (string, error) {
	if err := requireGroupAccess(ctx, groupID); err != nil {
		return "", err
	}

	if target.UserID == ctx.Accessor.GetID() {
		return "", rmerror.NewRMError(nil, "Cannot share with self")
	}

	sharingRequestDB := sharing_request_db.NewSharingRequestDB(ctx)
	requestID, err := sharingRequestDB.CreateSharingRequest(target.UserID, target.Username, groupID, sharing_request_db.WholeGroupSubEntityID, string(accessType), primaryUserInfo.Email, primaryUserInfo.PhoneNumber)
	if err != nil {
		return "", rmerror.NewRMError(err, "failed to create sharing request")
	}
	return requestID, nil
}

// UnshareGroup unshares a group with a user.
func UnshareGroup(ctx *rmngctx.RmngContext, groupID string, targetUserID string) error {
	if err := requireGroupAccess(ctx, groupID); err != nil {
		return err
	}

	userGroupDB := user_group_db.NewUserGroupDB(ctx)

	// Get target user's access type BEFORE removal (needed for capability callbacks)
	var accessType string
	targetEntry, err := userGroupDB.GetUserGroupItemByUserID(targetUserID, groupID)
	if err != nil {
		// Log but continue - the user may not be in the group
		rlog.Error(ctx).Err(err).Msg("Failed to get target user's group access")
	} else if targetEntry != nil {
		accessType = string(targetEntry.AccessType)
	}

	// Remove the user FIRST. The capability hooks below have side effects that outlive the request — the Matter hook rotates a fabric CAT ID, invalidating every NOC already issued under it — so they must not run until the removal has passed its own authorization check (GroupShare) and the last-primary guard, and committed. Ordering them before the removal let a call that was ultimately rejected keep its side effects.
	if err := userGroupDB.UnshareUserGroup(groupID, targetUserID); err != nil {
		return err
	}

	// Get group to find its capabilities
	group, err := GetGroupByID(ctx, groupID)
	if err != nil {
		// Log but don't fail — the user is already out. The caller's in-context permissions survive their own row being deleted, so a self-leave still authorizes the hooks below.
		rlog.Error(ctx).Err(err).Msg("Failed to get group for capability callbacks")
		return nil
	}
	if accessType != "" && len(group.Capabilities) > 0 {
		// Call OnUserExitGroup for each capability
		if err := invokeCapabilityOnUserExitGroup(ctx, groupID, targetUserID, accessType, group.Capabilities); err != nil {
			rlog.Error(ctx).Err(err).Msg("Failed to invoke OnUserExitGroup for capabilities")
			// Don't fail the unshare, just log the error
		}
	}

	return nil
}

// ShareSubGroupWithTarget always grants secondary access, so the invitee reaches only the subgroup's nodes and can never share it further; an empty target is the QR-code flow, as in ShareGroupWithTarget.
func ShareSubGroupWithTarget(ctx *rmngctx.RmngContext, parentGroupID string, subGroupID string, target ShareTarget, primaryUserInfo auth.UserInfo) (string, error) {
	// check if we have permission to access the group
	_, err := GetUserGroupAccess(ctx, parentGroupID)
	if err != nil {
		return "", rmerror.NewRMError(err, "parent group does not exist")
	}

	if target.UserID == ctx.Accessor.GetID() {
		return "", rmerror.NewRMError(nil, "Cannot share with self")
	}

	sharingRequestDB := sharing_request_db.NewSharingRequestDB(ctx)
	requestID, err := sharingRequestDB.CreateSharingRequest(target.UserID, target.Username, parentGroupID, subGroupID, string(utils.GroupSubEntityAccess), primaryUserInfo.Email, primaryUserInfo.PhoneNumber)
	if err != nil {
		return "", rmerror.NewRMError(err, "failed to create sharing request")
	}
	return requestID, nil
}

// UnshareSubGroup removes a user's access to a subgroup.
func UnshareSubGroup(ctx *rmngctx.RmngContext, parentGroupID string, subGroupID string, targetUserID string) error {
	if _, err := GetUserSubGroupAccess(ctx, parentGroupID, subGroupID); err != nil {
		return rmerror.NewRMError(err, "parent group does not exist")
	}

	userGroupDB := user_group_db.NewUserGroupDB(ctx)
	return userGroupDB.UnshareUserSubGroup(parentGroupID, subGroupID, targetUserID)
}

// claimSharingRequest resolves a sharing request for accept/reject (see lookUpSharingRequest) and refuses its own sender, who withdraws it instead.
func claimSharingRequest(sharingRequestDB *sharing_request_db.SharingRequestDB, sharingRequestID string) (*sharing_request_db.SharingRequestEntry, bool, error) {
	sharingRequest, unclaimed, err := lookUpSharingRequest(sharingRequestDB, sharingRequestID)
	if err != nil {
		return nil, false, err
	}
	if sharingRequest.PrimaryUserID == sharingRequestDB.Ctx.Accessor.GetID() {
		return nil, false, rmerror.NewRMError(ErrSelfSharingRequest, "cannot accept or reject your own sharing request")
	}
	return sharingRequest, unclaimed, nil
}

// lookUpSharingRequest finds a request addressed to the caller or an unclaimed QR-code one; the bool says which, since that decides the row's key.
func lookUpSharingRequest(sharingRequestDB *sharing_request_db.SharingRequestDB, sharingRequestID string) (*sharing_request_db.SharingRequestEntry, bool, error) {
	sharingRequest, err := sharingRequestDB.GetSharingRequestbyID(sharingRequestID)
	if err == nil {
		return sharingRequest, false, nil
	}
	// Only "no request addressed to this caller" is worth a second look; a real
	// DynamoDB failure or an expired request must surface as itself rather than
	// be retried as an unclaimed lookup that would report it as a 404.
	if !errors.Is(err, sharing_request_db.ErrSharingRequestNotFound) {
		return nil, false, err
	}

	// Not addressed to the caller, so it may be an unclaimed (QR code) request,
	// which anyone holding the request ID is entitled to claim.
	sharingRequest, err = sharingRequestDB.GetUnclaimedSharingRequest(sharingRequestID)
	if err != nil {
		return nil, false, err
	}
	return sharingRequest, true, nil
}

// deleteClaimedSharingRequest removes the request row using whichever key it was
// actually stored under.
func deleteClaimedSharingRequest(sharingRequestDB *sharing_request_db.SharingRequestDB, sharingRequestID string, unclaimed bool) error {
	if unclaimed {
		return sharingRequestDB.DeleteUnclaimedSharingRequest(sharingRequestID)
	}
	return sharingRequestDB.DeleteSharingRequest(sharingRequestID)
}

// ApproveSharingRequest confirms a sharing request for a user with the group or sub-group
func ApproveSharingRequest(ctx *rmngctx.RmngContext, sharingRequestID string) error {
	sharingRequestDB := sharing_request_db.NewSharingRequestDB(ctx)
	sharingRequest, unclaimed, err := claimSharingRequest(sharingRequestDB, sharingRequestID)
	if err != nil {
		return err
	}

	// Spend the request before granting access, so a withdraw or reject that lands after the read above wins instead of being overtaken.
	if err := deleteClaimedSharingRequest(sharingRequestDB, sharingRequestID, unclaimed); err != nil {
		return err
	}

	// The recipient is whoever is accepting right now. For a claimed request
	// this already matches ctx.Accessor.GetID(); for an unclaimed (QR code)
	// request the stored UserID is only the placeholder key, so it must be
	// overwritten before the group/user_group mapping is created.
	sharingRequest.UserID = ctx.Accessor.GetID()

	userGroupDB := user_group_db.NewUserGroupDB(ctx)
	err = userGroupDB.ConfirmSharingRequest(sharingRequest)
	if err != nil {
		return err
	}

	// Get the group to find its capabilities
	group, err := GetGroupByID(ctx, sharingRequest.GroupID)
	if err != nil {
		// Log but don't fail - the sharing was already confirmed
		rlog.Error(ctx).Err(err).Msg("Failed to get group for capability callbacks")
		return nil
	}

	// Call OnUserJoinGroup for the joining user for each capability
	if err := invokeCapabilityOnUserJoinGroup(ctx, group.GroupID, ctx.Accessor.GetID(), group.Capabilities); err != nil {
		rlog.Error(ctx).Err(err).Msg("Failed to invoke OnUserJoinGroup for capabilities")
		// Don't fail the sharing approval, just log the error
	}

	return nil
}

// RejectSharingRequest rejects a sharing request for a user with the group or sub-group
func RejectSharingRequest(ctx *rmngctx.RmngContext, sharingRequestID string) error {
	sharingRequestDB := sharing_request_db.NewSharingRequestDB(ctx)
	_, unclaimed, err := claimSharingRequest(sharingRequestDB, sharingRequestID)
	if err != nil {
		return err
	}

	// A QR code invite is single-use, so a scanner declining spends it just as a named recipient declining does.
	return deleteClaimedSharingRequest(sharingRequestDB, sharingRequestID, unclaimed)
}

// WithdrawSharingRequest takes back a pending sharing request of the group, named or QR code, so it can no longer be accepted. Any primary user of the group can withdraw any of its requests, whoever sent them.
func WithdrawSharingRequest(ctx *rmngctx.RmngContext, groupID, sharingRequestID string) error {
	if err := requireGroupAccess(ctx, groupID); err != nil {
		return err
	}
	err := sharing_request_db.NewSharingRequestDB(ctx).WithdrawGroupSharingRequest(groupID, sharingRequestID)
	switch {
	case errors.Is(err, sharing_request_db.ErrWithdrawForbidden):
		return rmerror.NewRMError(err, "withdraw denied").WithClientStatus(http.StatusForbidden, "Insufficient permissions to withdraw sharing requests")
	case errors.Is(err, sharing_request_db.ErrSharingRequestNotFound):
		return rmerror.NewRMError(err, "sharing request not pending in the group").WithClientStatus(http.StatusNotFound, "Sharing request not found")
	}
	return err
}

// GetMySharingRequests returns all the sharing requests for the current user
// Ideally, we might want to return the entire sharing request entry, since the user can take
// the 'approve' action based on it
func GetMySharingRequests(ctx *rmngctx.RmngContext) ([]*sharing_request_db.SharingRequestEntry, error) {
	sharingRequestDB := sharing_request_db.NewSharingRequestDB(ctx)
	sharingRequests, err := sharingRequestDB.GetMySharingRequests()
	if err != nil {
		return nil, err
	}
	return sharingRequests, nil
}

// ListGroupSharingRequests lists a group's pending sharing requests for its primary users. A non-empty subGroupID narrows the list to that subgroup; a non-empty sentBy keeps only the requests that user sent.
func ListGroupSharingRequests(ctx *rmngctx.RmngContext, groupID, subGroupID, sentBy string, limit int64, startKey string) (*sharing_request_db.ListGroupSharingRequestsOutput, error) {
	if err := requireGroupAccess(ctx, groupID); err != nil {
		return nil, err
	}
	return sharing_request_db.NewSharingRequestDB(ctx).ListGroupSharingRequests(groupID, subGroupID, sentBy, limit, startKey)
}

// requireGroupAccess fails with ErrGroupAccessDenied (403) unless the caller has group-level access to groupID; subgroup-only access is not enough. A failed read is not a denial, so it stays a 500.
func requireGroupAccess(ctx *rmngctx.RmngContext, groupID string) error {
	_, err := GetUserGroupAccess(ctx, groupID)
	if errors.Is(err, user_group_db.ErrUserGroupNotFound) {
		return rmerror.NewRMError(errors.Join(ErrGroupAccessDenied, err), "group does not exist or access denied").WithClientStatus(http.StatusForbidden, "Group not found or not accessible")
	}
	if err != nil {
		return rmerror.NewRMError(err, "failed to check group access")
	}
	return nil
}

// GroupUserInfo represents a user's access to a group, enriched with user details.
type GroupUserInfo struct {
	UserID       string
	Email        string
	Phone        string
	AccessType   utils.GroupAccessType
	SubEntityIDs []string
}

// enrichGroupUsers batch-fetches user details for the given users and fills in
// each one's Email/Phone in place. Users without a details row are left as-is.
// A fetch failure is logged, not returned — callers still get the base data.
// Callers build the base GroupUserInfo (UserID/AccessType/SubEntityIDs); this
// only adds the contact fields.
func enrichGroupUsers(ctx *rmngctx.RmngContext, users []GroupUserInfo) []GroupUserInfo {
	if len(users) == 0 {
		return users
	}

	userIDs := make([]string, 0, len(users))
	for _, u := range users {
		userIDs = append(userIDs, u.UserID)
	}

	userDetails, err := user_details_db.NewUserDetailsDB(ctx).BatchGetUserDetailsByIDs(userIDs)
	if err != nil {
		rlog.Warn(ctx).Err(err).Msg("failed to fetch user details, returning without email/phone")
		return users
	}

	detailsMap := make(map[string]*user_details_db.UserDetailsEntry, len(userDetails))
	for i := range userDetails {
		detailsMap[userDetails[i].UserID] = &userDetails[i]
	}

	for i := range users {
		if details, ok := detailsMap[users[i].UserID]; ok {
			users[i].Email = details.Email
			users[i].Phone = details.PhoneNumber
		}
	}
	return users
}

// ListUsersForGroup returns all users who have access to the specified group,
// enriched with their email/phone from the user_details table.
func ListUsersForGroup(ctx *rmngctx.RmngContext, groupID string) ([]GroupUserInfo, error) {
	_, err := GetUserGroupAccess(ctx, groupID)
	if err != nil {
		return nil, err
	}

	userGroupDB := user_group_db.NewUserGroupDB(ctx)
	entries, err := userGroupDB.ListAllUsersForGroup(groupID)
	if err != nil {
		return nil, err
	}

	result := make([]GroupUserInfo, 0, len(entries))
	for _, e := range entries {
		result = append(result, GroupUserInfo{
			UserID:       e.UserID,
			AccessType:   e.AccessType,
			SubEntityIDs: e.SubEntityIDs,
		})
	}

	return enrichGroupUsers(ctx, result), nil
}

// ListUsersForSubGroup returns all users who have access to the specified subgroup,
// enriched with their email/phone from the user_details table. When accessType is
// empty, the listing scope defaults to the caller's access level: primary users get
// the full member listing ("all"), while lower-privilege members can only discover
// the group's primary owners ("primary").
func ListUsersForSubGroup(ctx *rmngctx.RmngContext, groupID, subGroupID string) ([]GroupUserInfo, error) {
	// Populates the caller's permissions and gates access to the subgroup.
	if _, err := GetUserSubGroupAccess(ctx, groupID, subGroupID); err != nil {
		return nil, err
	}

	// The DB layer scopes the listing to the caller's access level (full vs primary-only).
	userGroupDB := user_group_db.NewUserGroupDB(ctx)
	entries, err := userGroupDB.ListUsersForGroupOrSubGroup(groupID, []string{subGroupID})
	if err != nil {
		return nil, err
	}

	result := make([]GroupUserInfo, 0, len(entries))
	for userID, at := range entries {
		// Scope the reported subgroups to the one being listed — this endpoint must
		// not leak which other subgroups a user belongs to.
		result = append(result, GroupUserInfo{
			UserID:       userID,
			AccessType:   at,
			SubEntityIDs: []string{subGroupID},
		})
	}

	return enrichGroupUsers(ctx, result), nil
}
