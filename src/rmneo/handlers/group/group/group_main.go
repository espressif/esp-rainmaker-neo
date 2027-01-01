// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"net/http"
	"slices"

	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/customdata"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/sharing_request_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/user_group_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/principal"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngrequest"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
)

type CreateGroupRequest struct {
	GroupName    string                     `json:"group_name"`
	Capabilities []string                   `json:"capabilities,omitempty"`
	CustomData   customdata.CustomDataPatch `json:"custom_data,omitempty"`
}

type CreateGroupResponse struct {
	GroupID string                 `json:"group_id"`
	Matter  map[string]interface{} `json:"matter,omitempty"`
}

type ListGroupsResponse struct {
	Groups []GroupInfo `json:"groups"`
}

type GroupInfo struct {
	GroupID     string                       `json:"group_id"`
	GroupName   string                       `json:"group_name"`
	AccessType  string                       `json:"access_type"`
	NodeIDs     []string                     `json:"node_ids,omitempty"`
	NodeDetails map[string]NodeTransportInfo `json:"node_details,omitempty"`
	Subgroups   []SubGroupInfo               `json:"subgroups,omitempty"`
	Matter      map[string]interface{}       `json:"matter,omitempty"`
	CustomData  customdata.EntityCustomData  `json:"custom_data,omitempty"`
}

type SubGroupInfo struct {
	SubgroupID   string                      `json:"subgroup_id"`
	SubgroupName string                      `json:"subgroup_name"`
	NodeIDs      []string                    `json:"node_ids,omitempty"`
	CustomData   customdata.EntityCustomData `json:"custom_data,omitempty"`
}

type NodeTransportInfo struct {
	CloudTransport   string                 `json:"cloud_transport,omitempty"`
	Transports       []string               `json:"transports"`
	Roles            []string               `json:"roles"`
	TransportDetails map[string]interface{} `json:"transport_details,omitempty"`
	// Legacy handling: Transports under the name an app of the previous release reads, with mqtt as rmng.
	Capabilities []string `json:"capabilities,omitempty"`
	// Legacy handling: TransportDetails under the name an app of the previous release reads, keyed as Capabilities.
	CapabilityDetails map[string]interface{} `json:"capability_details,omitempty"`
}

type CreateSubgroupRequest struct {
	SubgroupName string                     `json:"subgroup_name"`
	CustomData   customdata.CustomDataPatch `json:"custom_data,omitempty"`
}

type CreateSubgroupResponse struct {
	SubgroupID string `json:"subgroup_id"`
}

type UpdateGroupRequest struct {
	GroupName string `json:"group_name" validate:"required"`
}

type UpdateSubgroupRequest struct {
	SubgroupName string `json:"subgroup_name" validate:"required"`
}

type GroupEditResponse struct {
	Message string `json:"message"`
}

// CreateSharingRequestRequest names the invitee by username — their email address
// or E.164 phone number, the same identifier signup and signin take. Internal user
// IDs are not accepted here: the owner knows the person by what they sign in with.
//
// Username may be left empty to create a QR-code sharing request instead: the
// response's request_id is meant to be encoded into a QR code by the client
// and claimed by whoever scans it, via
// POST /v1/sharing-requests/{requestId}/accept. Whoever claims it first spends
// it: the invite is single-use, and a decline by either side spends it too.
type CreateSharingRequestRequest struct {
	Username   string                `json:"username"`
	AccessType utils.GroupAccessType `json:"access_type,omitempty"`
}

const sharingRequestAcceptedMessage = "Invite sent if the user is registered with ESP RainMaker Neo"

type CreateSharingRequestResponse struct {
	RequestID string `json:"request_id"`
	Message   string `json:"message"`
}

type SharingRequestInfo struct {
	SharingRequestID   string `json:"sharing_request_id"`
	GroupID            string `json:"group_id"`
	SubgroupID         string `json:"subgroup_id"`
	AccessType         string `json:"access_type"`
	PrimaryUserID      string `json:"primary_user_id"`
	PrimaryEmail       string `json:"primary_email"`
	PrimaryPhoneNumber string `json:"primary_phone_number"`
}

type ListSharingRequestsResponse struct {
	SharingRequests []SharingRequestInfo `json:"sharing_requests"`
}

// GroupSharingRequestInfo is one pending request in a group's sent list. TargetUsername is only what the sharer typed, so the list never exposes contact details the sharer did not already have; it is empty for a QR-code request.
type GroupSharingRequestInfo struct {
	SharingRequestID   string `json:"sharing_request_id"`
	AccessType         string `json:"access_type"`
	SubgroupID         string `json:"subgroup_id"`
	IsQR               bool   `json:"is_qr"`
	TargetUsername     string `json:"target_username"`
	PrimaryUserID      string `json:"primary_user_id"`
	PrimaryEmail       string `json:"primary_email"`
	PrimaryPhoneNumber string `json:"primary_phone_number"`
	ExpirationTime     int64  `json:"expiration_time"`
}

type ListGroupSharingRequestsResponse struct {
	SharingRequests []GroupSharingRequestInfo `json:"sharing_requests"`
	NextKey         string                    `json:"next_key,omitempty"`
}

const sentByMe = "me"

type ListGroupUsersResponse struct {
	Users []GroupUserInfoResponse `json:"users"`
}

type GroupUserInfoResponse struct {
	UserID     string   `json:"user_id"`
	Email      string   `json:"email,omitempty"`
	Phone      string   `json:"phone_number,omitempty"`
	AccessType string   `json:"access_type"`
	Subgroups  []string `json:"subgroups,omitempty"`
}

// MatterNOCRequest is the request body for generating a Matter NOC
type MatterNOCRequest struct {
	CSR string `json:"csr"`
}

// MatterNOCResponse is the response for the Matter NOC API
type MatterNOCResponse struct {
	NOC          string `json:"noc"`
	MatterNodeID string `json:"matter_node_id"`
}

// handleMatterNOC generates a Node Operational Certificate for the current user in a Matter-enabled group.
// The user must provide a CSR (Certificate Signing Request) in the request body.
func handleMatterNOC(context context.Context, request events.APIGatewayProxyRequest, groupID string) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)

	// Parse request body
	var req MatterNOCRequest
	err := rmngrequest.ExtractRequestStruct(request, &req)
	if err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}

	if req.CSR == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing CSR")), nil
	}

	// Load the Matter group (verifies user access and Matter capability)
	matterGroup, err := group.LoadMatterGroupFromGrpID(ctx, groupID)
	if err != nil {
		rlog.Error(ctx).Err(err).Msg("Failed to load Matter group")
		// Determine appropriate error response
		if errors.Is(err, group.ErrNotMatterCapable) {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Group does not have Matter capability")), nil
		}
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Group not found")), nil
	}

	// Generate the NOC
	result, err := matterGroup.GetNOC(ctx, req.CSR)
	if err != nil {
		rlog.Error(ctx).Err(err).Msg("Failed to generate NOC")
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to generate NOC")), nil
	}

	response := MatterNOCResponse{
		NOC:          result.NOC,
		MatterNodeID: result.MatterNodeID,
	}

	return utils.APIGwRespJSON(http.StatusOK, response), nil
}

// AddGroupCapabilitiesRequest enables one or more capabilities on an existing group.
type AddGroupCapabilitiesRequest struct {
	Capabilities []string `json:"capabilities"`
}

// AddGroupCapabilitiesResponse is returned after capabilities are enabled on a group.
type AddGroupCapabilitiesResponse struct {
	Matter map[string]interface{} `json:"matter,omitempty"`
}

// handleAddGroupCapabilities enables the capabilities listed in the request body on an existing group. Enabling "matter" turns the group into a Matter fabric. The request is rejected when the group already has a requested capability or when the caller is not the group owner.
func handleAddGroupCapabilities(context context.Context, request events.APIGatewayProxyRequest, groupID string) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)

	if groupID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing group ID")), nil
	}

	var req AddGroupCapabilitiesRequest
	if err := rmngrequest.ExtractRequestStruct(request, &req); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}
	if len(req.Capabilities) == 0 {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing capabilities")), nil
	}

	updatedGroup, err := group.AddCapabilitiesToGroup(ctx, groupID, req.Capabilities)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		if errors.Is(err, group.ErrGroupAccessDenied) {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Group not found or not accessible")), nil
		}
		if errors.Is(err, group.ErrCapabilityAlreadyExists) {
			return utils.APIGwRespJSON(http.StatusConflict, utils.NewAPIStatus("Group already has the requested capability")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to update group capabilities")), nil
	}

	response := AddGroupCapabilitiesResponse{Matter: matterResponse(ctx, updatedGroup)}

	return utils.APIGwRespJSON(http.StatusOK, response), nil
}

func handleAcceptSharingRequest(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)
	requestID := request.PathParameters["requestId"]
	if requestID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing requestId")), nil
	}
	err := group.ApproveSharingRequest(ctx, requestID)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		if errors.Is(err, sharing_request_db.ErrSharingRequestNotFound) {
			return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Sharing request not found")), nil
		}
		if errors.Is(err, sharing_request_db.ErrSharingRequestExpired) {
			return utils.APIGwRespJSON(http.StatusGone, utils.NewAPIStatus("Sharing request has expired")), nil
		}
		if errors.Is(err, group.ErrSelfSharingRequest) {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Cannot accept your own sharing request")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to accept sharing request")), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, utils.NewAPIStatus("Request accepted successfully")), nil
}

func handleRejectSharingRequest(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)
	requestID := request.PathParameters["requestId"]
	if requestID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing requestId")), nil
	}
	err := group.RejectSharingRequest(ctx, requestID)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		if errors.Is(err, sharing_request_db.ErrSharingRequestNotFound) {
			return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Sharing request not found")), nil
		}
		if errors.Is(err, sharing_request_db.ErrSharingRequestExpired) {
			return utils.APIGwRespJSON(http.StatusGone, utils.NewAPIStatus("Sharing request has expired")), nil
		}
		if errors.Is(err, group.ErrSelfSharingRequest) {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Cannot reject your own sharing request; withdraw it instead")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to reject sharing request")), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, utils.NewAPIStatus("Request rejected successfully")), nil
}

func handleWithdrawGroupSharingRequest(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)
	if ctx == nil {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Unauthorized")), nil
	}

	groupID := request.PathParameters["groupId"]
	requestID := request.PathParameters["requestId"]
	if groupID == "" || requestID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing group ID or request ID")), nil
	}

	if err := group.WithdrawSharingRequest(ctx, groupID, requestID); err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIErrorRespJSON(err), nil
	}
	return utils.APIGwRespNoContent(), nil
}

func handleListSharingRequests(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)

	sharingRequests, err := group.GetMySharingRequests(ctx)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to list sharing requests")), nil
	}

	sharingRequestInfos := make([]SharingRequestInfo, 0, len(sharingRequests))
	for _, sharingRequest := range sharingRequests {
		sharingRequestInfos = append(sharingRequestInfos, SharingRequestInfo{
			SharingRequestID:   sharingRequest.SharingRequestID,
			GroupID:            sharingRequest.GroupID,
			SubgroupID:         sharingRequest.SubgroupID(),
			AccessType:         sharingRequest.AccessType,
			PrimaryUserID:      sharingRequest.PrimaryUserID,
			PrimaryEmail:       sharingRequest.PrimaryEmail,
			PrimaryPhoneNumber: sharingRequest.PrimaryPhoneNumber,
		})
	}
	response := ListSharingRequestsResponse{
		SharingRequests: sharingRequestInfos,
	}

	return utils.APIGwRespJSON(http.StatusOK, response), nil
}

// handleListGroupSharingRequests serves GET on both the group and the subgroup sharing-requests routes; the subgroup route narrows the list to that subgroup.
func handleListGroupSharingRequests(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)
	if ctx == nil {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Unauthorized")), nil
	}

	groupID := request.PathParameters["groupId"]
	if groupID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing group ID")), nil
	}
	subGroupID := request.PathParameters["subGroupId"]

	sentBy := request.QueryStringParameters["sent_by"]
	if sentBy == sentByMe {
		sentBy = ctx.Accessor.GetID()
	}

	startKey := request.QueryStringParameters["start_key"]
	page, err := group.ListGroupSharingRequests(ctx, groupID, subGroupID, sentBy, rmngrequest.ParsePageSize(request.QueryStringParameters), startKey)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		switch {
		case errors.Is(err, group.ErrGroupAccessDenied):
			return utils.APIGwRespJSON(http.StatusForbidden, utils.NewAPIStatus("Group not found or not accessible")), nil
		case errors.Is(err, sharing_request_db.ErrListForbidden):
			return utils.APIGwRespJSON(http.StatusForbidden, utils.NewAPIStatus("Insufficient permissions to list sharing requests")), nil
		case errors.Is(err, sharing_request_db.ErrInvalidStartKey):
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid start_key")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to list sharing requests")), nil
	}

	infos := make([]GroupSharingRequestInfo, 0, len(page.Entries))
	for _, r := range page.Entries {
		infos = append(infos, GroupSharingRequestInfo{
			SharingRequestID:   r.SharingRequestID,
			AccessType:         r.AccessType,
			SubgroupID:         r.SubgroupID(),
			IsQR:               r.IsUnclaimed(),
			TargetUsername:     r.TargetUsername,
			PrimaryUserID:      r.PrimaryUserID,
			PrimaryEmail:       r.PrimaryEmail,
			PrimaryPhoneNumber: r.PrimaryPhoneNumber,
			ExpirationTime:     r.ExpirationTime,
		})
	}

	return utils.APIGwRespJSON(http.StatusOK, ListGroupSharingRequestsResponse{SharingRequests: infos, NextKey: page.NextKey}), nil
}

func handleCreateGroup(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)

	// Creating a main group
	var req CreateGroupRequest
	err := rmngrequest.ExtractRequestStruct(request, &req)
	if err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}

	// Build options from request
	opts := &group.CreateGroupOptions{Capabilities: req.Capabilities, CustomData: req.CustomData}

	createdGroup, err := group.CreateGroupForUserWithOptions(ctx, req.GroupName, opts)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		if errors.Is(err, group.ErrInvalidInitialCustomData) || errors.Is(err, group.ErrCustomDataNotSaved) {
			return utils.APIErrorRespJSON(err), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to create group")), nil
	}

	response := CreateGroupResponse{GroupID: createdGroup.GroupID, Matter: matterResponse(ctx, createdGroup)}

	return utils.APIGwRespJSON(http.StatusCreated, response), nil
}

func handleCreateSubgroup(context context.Context, request events.APIGatewayProxyRequest, groupID string) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)

	var req CreateSubgroupRequest
	err := rmngrequest.ExtractRequestStruct(request, &req)
	if err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}

	createdSubgroup, err := group.CreateSubGroup(ctx, groupID, req.SubgroupName, req.CustomData)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		if errors.Is(err, group.ErrInvalidInitialCustomData) || errors.Is(err, group.ErrCustomDataNotSaved) {
			return utils.APIErrorRespJSON(err), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to create subgroup")), nil
	}

	response := CreateSubgroupResponse{
		SubgroupID: createdSubgroup.SubGroupID,
	}

	return utils.APIGwRespJSON(http.StatusCreated, response), nil
}

func handleListGroups(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)

	groups, err := group.ListGroupsForUser(ctx, true)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to list groups")), nil
	}

	roles := group.RolesOfNodes(ctx, groups...)

	if includesCustomData(request) {
		if err := group.LoadCustomData(ctx, groups); err != nil {
			rlog.Error(ctx).Err(err).Send()
			return utils.APIErrorRespJSON(err), nil
		}
	}
	groupInfos := make([]GroupInfo, 0, len(groups))
	for _, grp := range groups {
		groupInfo, err := convertToGroupInfo(ctx, &grp, roles)
		if err != nil {
			rlog.Error(ctx).Err(err).Send()
			continue
		}
		groupInfos = append(groupInfos, groupInfo)
	}

	response := ListGroupsResponse{
		Groups: groupInfos,
	}

	return utils.APIGwRespJSON(http.StatusOK, response), nil
}

// handleGetGroup returns one group by id. Unlike GET /v1/groups, which enumerates the caller's
// groups, this one is keyed on the path, so a caller that knows a group id can ask for exactly it.
// ListGroupForUser resolves access for whoever is asking — a user from their membership row, a
// device such as a RainMaker Neo Controller from its node's group — and loading the nodes is what grants
// the per-node access that later reads check. A caller with no access and a group that does not
// exist both answer 404, so the response never reveals whether a group exists.
func handleGetGroup(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)
	if ctx == nil {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Unauthorized")), nil
	}

	groupID := request.PathParameters["groupId"]
	if groupID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing group ID")), nil
	}

	groups, err := group.ListGroupForUser(ctx, groupID, true)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to load group")), nil
	}
	if len(groups) == 0 {
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Group not found")), nil
	}

	if includesCustomData(request) {
		if err := group.LoadCustomData(ctx, groups); err != nil {
			rlog.Error(ctx).Err(err).Send()
			return utils.APIErrorRespJSON(err), nil
		}
	}
	roles := group.RolesOfNodes(ctx, groups[0])
	groupInfo, err := convertToGroupInfo(ctx, &groups[0], roles)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to build group")), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, groupInfo), nil
}

// Custom data is opt-in: each group and subgroup may carry 64 KB, which can cross the Lambda response limit.
func includesCustomData(request events.APIGatewayProxyRequest) bool {
	return slices.Contains(rmngrequest.ParseQueryList(request.QueryStringParameters, "include"), "custom_data")
}

func convertToGroupInfo(ctx *rmngctx.RmngContext, grp *group.Group, roles map[string][]string) (GroupInfo, error) {
	subgroupInfos := make([]SubGroupInfo, 0, len(grp.SubGroups))
	for _, subgroup := range grp.SubGroups {
		subgroupInfos = append(subgroupInfos, SubGroupInfo{
			SubgroupID:   subgroup.SubGroupID,
			SubgroupName: subgroup.SubGroupName,
			NodeIDs:      group_node_db.GetNodeIDs(subgroup.NodeGroupEntries),
			CustomData:   subgroup.CustomData,
		})
	}

	accessType := string(grp.AccessType)
	if grp.AccessType == utils.GroupSubEntityAccess {
		accessType = "subgroup"
	}

	groupInfo := GroupInfo{
		GroupID:     grp.GroupID,
		GroupName:   grp.GroupName,
		AccessType:  accessType,
		NodeIDs:     group_node_db.GetNodeIDs(grp.NodeGroupEntries),
		NodeDetails: make(map[string]NodeTransportInfo),
		Subgroups:   subgroupInfos,
		CustomData:  grp.CustomData,
	}

	for nodeID, groupNode := range grp.NodeGroupEntries {
		info := NodeTransportInfo{
			CloudTransport: groupNode.CloudTransport,
			Transports:     groupNode.Transports,
			Roles:          roles[nodeID],
		}
		if info.Transports == nil {
			info.Transports = []string{}
		}
		if info.Roles == nil {
			info.Roles = []string{}
		}
		details := make(map[string]interface{})
		for _, name := range info.Transports {
			if transportDetail := transportDetails(groupNode, name); transportDetail != nil {
				details[name] = transportDetail
			}
		}
		if len(details) > 0 {
			info.TransportDetails = details
			info.CapabilityDetails = legacyDetails(details)
		}
		// Legacy handling: an app of the previous release reads capabilities and capability_details.
		info.Capabilities = group_node_db.LegacyCapabilitiesOf(info.Transports)
		groupInfo.NodeDetails[nodeID] = info
	}

	groupInfo.Matter = matterResponse(ctx, grp)

	return groupInfo, nil
}

// Legacy handling: legacyDetails lists details under the capability names the previous release's app reads: {"mqtt": d} -> {"rmng": d}.
func legacyDetails(details map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(details))
	for name, detail := range details {
		out[group_node_db.LegacyCapabilitiesOf([]string{name})[0]] = detail
	}
	return out
}

// transportDetails is the detail of one of the node's transports: Matter's node id is derived from the node id, and any other transport's is what its plugin stored on the row.
func transportDetails(groupNode *group_node_db.GroupNode, name string) map[string]interface{} {
	if name == transport.TransportMatter {
		return map[string]interface{}{"matter_node_id": group.MatterNodeIDFromThingName(groupNode.NodeID)}
	}
	return groupNode.TransportDetails[name]
}

func handlePostGroup(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	// Check if we're creating a subgroup
	groupID := request.PathParameters["groupId"]
	if groupID != "" {
		// Creating a subgroup
		return handleCreateSubgroup(ctx, request, groupID)
	} else {
		return handleCreateGroup(ctx, request)
	}
}

func handlePatchGroup(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)

	groupID := request.PathParameters["groupId"]
	if groupID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing group ID")), nil
	}

	var req UpdateGroupRequest
	if err := rmngrequest.ExtractRequestStruct(request, &req); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}

	if err := group.UpdateGroup(ctx, groupID, req.GroupName); err != nil {
		rlog.Error(ctx).Err(err).Send()
		if errors.Is(err, group.ErrGroupAccessDenied) {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Group not found or not accessible")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to update group name")), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, utils.NewAPIStatus("success")), nil
}

func handlePatchSubGroup(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)

	groupID := request.PathParameters["groupId"]
	subgroupID := request.PathParameters["subGroupId"]
	if groupID == "" || subgroupID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing group ID or subgroup ID")), nil
	}

	var req UpdateSubgroupRequest
	if err := rmngrequest.ExtractRequestStruct(request, &req); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}

	if err := group.UpdateSubGroup(ctx, groupID, subgroupID, req.SubgroupName); err != nil {
		rlog.Error(ctx).Err(err).Send()
		if errors.Is(err, group.ErrSubGroupAccessDenied) {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Subgroup not found or not accessible")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to update subgroup name")), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, utils.NewAPIStatus("success")), nil
}

// subGroupId is empty on the group route.
func handleGetCustomData(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)
	if ctx == nil {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Unauthorized")), nil
	}
	data, err := group.GetCustomData(ctx, request.PathParameters["groupId"], request.PathParameters["subGroupId"], rmngrequest.ParseQueryList(request.QueryStringParameters, "keys"))
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIErrorRespJSON(err), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, data), nil
}

type customDataRequest struct {
	CustomData customdata.CustomDataPatch `json:"custom_data"`
}

func handlePatchCustomData(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)
	if ctx == nil {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Unauthorized")), nil
	}
	if err := customdata.CheckRequestBodySize(request.Body); err != nil {
		return utils.APIErrorRespJSON(err), nil
	}
	var req customDataRequest
	if err := rmngrequest.ExtractRequestStruct(request, &req); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}
	data, err := group.UpdateCustomData(ctx, request.PathParameters["groupId"], request.PathParameters["subGroupId"], req.CustomData)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIErrorRespJSON(err), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, data), nil
}

func handleDeleteCustomData(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)
	if ctx == nil {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Unauthorized")), nil
	}
	if err := group.ClearCustomData(ctx, request.PathParameters["groupId"], request.PathParameters["subGroupId"]); err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIErrorRespJSON(err), nil
	}
	return utils.APIGwRespNoContent(), nil
}

func handleDeleteGroup(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)

	groupID := request.PathParameters["groupId"]

	// Load the user's group permissions into the authorization context so that
	// GetGroupNodes (which checks GroupListSubEntities) can succeed.
	if _, err := group.GetUserGroupAccess(ctx, groupID); err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Group not found or not accessible")), nil
	}

	if err := group.DeleteGroup(ctx, groupID); err != nil {
		rlog.Error(ctx).Err(err).Send()
		if errors.Is(err, group.ErrGroupNotEmpty) {
			return utils.APIGwRespJSON(http.StatusConflict, utils.NewAPIStatus("group not empty")), nil
		}
		if errors.Is(err, group.ErrGroupDeleteForbidden) {
			return utils.APIGwRespJSON(http.StatusForbidden, utils.NewAPIStatus("insufficient permissions to delete group")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to delete group")), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, utils.NewAPIStatus("Group deleted successfully")), nil
}

// toGroupUserInfoResponses maps enriched group users to the wire response. The
// subgroup list is exposed only for subgroup-access members; primary and
// secondary members carry no subgroups field.
func toGroupUserInfoResponses(users []group.GroupUserInfo) []GroupUserInfoResponse {
	userInfos := make([]GroupUserInfoResponse, 0, len(users))
	for _, u := range users {
		info := GroupUserInfoResponse{
			UserID:     u.UserID,
			Email:      u.Email,
			Phone:      u.Phone,
			AccessType: string(u.AccessType),
		}
		if u.AccessType == utils.GroupSubEntityAccess {
			info.AccessType = "subgroup"
			info.Subgroups = u.SubEntityIDs
		}
		userInfos = append(userInfos, info)
	}
	return userInfos
}

func handleListGroupUsers(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)
	if ctx == nil {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Unauthorized")), nil
	}

	groupID := request.PathParameters["groupId"]
	if groupID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing group ID")), nil
	}

	users, err := group.ListUsersForGroup(ctx, groupID)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to list group users")), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, ListGroupUsersResponse{Users: toGroupUserInfoResponses(users)}), nil
}

func handleDeleteSubgroup(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)

	groupID := request.PathParameters["groupId"]
	subGroupID := request.PathParameters["subGroupId"]

	err := group.DeleteSubGroup(ctx, groupID, subGroupID)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		if errors.Is(err, group.ErrSubGroupAccessDenied) {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Group not found or not accessible")), nil
		}
		if errors.Is(err, group.ErrSubGroupDeleteForbidden) {
			return utils.APIGwRespJSON(http.StatusForbidden, utils.NewAPIStatus("Insufficient permissions to delete subgroup")), nil
		}
		if errors.Is(err, group.ErrSubGroupNotEmpty) {
			return utils.APIGwRespJSON(http.StatusConflict, utils.NewAPIStatus("subgroup not empty")), nil
		}
		if errors.Is(err, group_db.ErrSubGroupNotFound) {
			return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Subgroup not found")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to delete subgroup")), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, utils.NewAPIStatus("Subgroup deleted successfully")), nil
}

// resolveUserID resolves a {userId} path segment to a real user ID, confirming
// the user exists. Returns the empty string if it does not resolve.
//
// Only a real user ID is accepted here — GET /v1/groups/{groupId}/users hands
// those out, so removal always works straight off the member listing. User names
// are the share-side identifier only.
func resolveUserID(ctx *rmngctx.RmngContext, userID string) string {
	if targetUser, err := user.NewUserFromUserID(ctx, userID); err == nil {
		return targetUser.UserID
	}
	return ""
}

func handleDeleteGroupUser(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)

	groupID := request.PathParameters["groupId"]
	userID := request.PathParameters["userId"]
	if groupID == "" || userID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing group ID or user ID")), nil
	}

	// Handle "me" as current user ID
	if userID == "me" {
		userID = ctx.Accessor.GetID()
	}

	// Confirm the user ID from the path resolves to a real user.
	userID = resolveUserID(ctx, userID)
	if userID == "" {
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("User not found")), nil
	}

	err := group.UnshareGroup(ctx, groupID, userID)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		if errors.Is(err, user_group_db.ErrLastPrimaryUser) {
			return utils.APIGwRespJSON(http.StatusConflict, utils.NewAPIStatus("Cannot remove the last primary user from the group")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to remove member")), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, utils.NewAPIStatus("Member removed successfully")), nil
}

func handleSharingRequest(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)

	var req CreateSharingRequestRequest
	err := rmngrequest.ExtractRequestStruct(request, &req)
	if err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}

	groupID := request.PathParameters["groupId"]
	if groupID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing group ID")), nil
	}

	// Checked before the username is resolved, so a caller who may not share learns nothing about which usernames are registered: every refusal is this same 403.
	if err := group.CheckCanShareGroup(ctx, groupID); err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusForbidden, utils.NewAPIStatus("Insufficient permissions to share this group")), nil
	}

	// An empty username requests the QR-code flow: create a real, claimable
	// unclaimed request instead of resolving a specific invitee up front.
	target := group.ShareTarget{Username: req.Username}
	if req.Username != "" {
		// An unresolved username still stores a request, a decoy nobody can claim, so neither this 201 nor a listing of the group's requests reveals whether the username is registered.
		targetUser, err := user.NewUserFromUserName(ctx, req.Username)
		if err != nil {
			rlog.Error(ctx).Err(err).Send()
			if errors.Is(err, user.ErrInvalidUserName) {
				return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("username must be an email address or an E.164 phone number")), nil
			}
		} else {
			target.UserID = targetUser.UserID
		}
	}

	subgroupID := request.PathParameters["subGroupId"]
	var requestID string
	var shareErr error

	primaryUserInfo := ctx.Accessor.(*user.User).UserInfo

	// Share subgroup
	if subgroupID != "" {
		requestID, shareErr = group.ShareSubGroupWithTarget(ctx, groupID, subgroupID, target, primaryUserInfo)
	} else { // Share group
		// This route grants group-level access only, subgroup shares take the branch above and carry the subgroup in the path. Collapsing everything but "primary" to the least-privilege default keeps a subgroup access type from ever reaching the DB layer, where it would name no subgroup.
		accessType := req.AccessType
		if accessType != utils.GroupPrimaryAccess {
			accessType = utils.GroupSecondaryAccess
		}
		requestID, shareErr = group.ShareGroupWithTarget(ctx, groupID, target, accessType, primaryUserInfo)

	}

	if shareErr != nil {
		rlog.Error(ctx).Err(shareErr).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to create sharing request")), nil
	}

	return utils.APIGwRespJSON(http.StatusCreated, CreateSharingRequestResponse{
		RequestID: requestID,
		Message:   sharingRequestAcceptedMessage,
	}), nil
}

func handleDeleteSubgroupUser(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)

	groupID := request.PathParameters["groupId"]
	subgroupID := request.PathParameters["subGroupId"]
	userID := request.PathParameters["userId"]
	if groupID == "" || subgroupID == "" || userID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing group ID, subgroup ID, or user ID")), nil
	}

	// Handle "me" as current user ID
	if userID == "me" {
		userID = ctx.Accessor.GetID()
	}

	// Confirm the user ID from the path resolves to a real user.
	userID = resolveUserID(ctx, userID)
	if userID == "" {
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("User not found")), nil
	}

	err := group.UnshareSubGroup(ctx, groupID, subgroupID, userID)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to remove member")), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, utils.NewAPIStatus("Member removed successfully")), nil
}

func handleUpdateSubgroupNodeOperation(context context.Context, request events.APIGatewayProxyRequest, groupID string, subGroupID string, nodeID string, action string) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)
	var err_str string

	var operationType group_node_db.SubGroupOperationType
	switch action {
	case "add":
		operationType = group_node_db.SubGroupOperationTypeAdd
		err_str = "Failed to add node to subgroup"
	case "remove":
		operationType = group_node_db.SubGroupOperationTypeRemove
		err_str = "Failed to remove node from subgroup"
	}
	err := node.ShadowNodeUpdateSubGroup(ctx, nodeID, groupID, subGroupID, operationType)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		if errors.Is(err, group.ErrSubGroupNodesForbidden) {
			return utils.APIGwRespJSON(http.StatusForbidden, utils.NewAPIStatus("Insufficient permissions to edit subgroup nodes")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus(err_str)), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, GroupEditResponse{Message: "success"}), nil
}

func handleRemoveNodeFromGroup(context context.Context, request events.APIGatewayProxyRequest, groupID string, nodeID string) (events.APIGatewayProxyResponse, error) {
	// Child nodes (IDs containing "--") are lifecycle-managed by their parent
	// node's flow, not by end users. Direct removal here would bypass the
	// parent's own teardown (e.g. its child registry + IoT Thing cleanup),
	// leaving orphaned state, so reject it. The parent's system-flow removal
	// (ShadowNodeRemoveFromGroupAuthorized) is unguarded and still works.
	if group.IsChildNode(nodeID) {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("child nodes are managed by their parent node and cannot be removed from a group directly")), nil
	}
	ctx := principal.FromAPIRequest(context, request)

	err := node.ShadowNodeRemoveFromGroup(ctx, nodeID, groupID)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		if errors.Is(err, group.ErrGroupAccessDenied) {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Group not found or not accessible")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to remove node from group")), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, GroupEditResponse{Message: "success"}), nil
}

func handleListSubgroupUsers(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)
	if ctx == nil {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Unauthorized")), nil
	}

	groupID := request.PathParameters["groupId"]
	subGroupID := request.PathParameters["subGroupId"]

	if groupID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing group ID")), nil
	}

	if subGroupID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing subGroup ID")), nil
	}

	users, err := group.ListUsersForSubGroup(ctx, groupID, subGroupID)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to list subgroup users")), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, ListGroupUsersResponse{Users: toGroupUserInfoResponses(users)}), nil
}

func handleRequest(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	// These are safe to access even if the key doesn't exist (returns empty string)
	groupID := request.PathParameters["groupId"]
	subgroupID := request.PathParameters["subGroupId"]
	nodeID := request.PathParameters["nodeId"]

	switch request.Resource {

	// --- Sharing Requests (Global) ---
	case "/v1/sharing-requests/received":
		if request.HTTPMethod == "GET" {
			return handleListSharingRequests(ctx, request)
		}
	case "/v1/sharing-requests/{requestId}/accept":
		if request.HTTPMethod == "POST" {
			return handleAcceptSharingRequest(ctx, request)
		}
	case "/v1/sharing-requests/{requestId}/reject":
		if request.HTTPMethod == "POST" {
			return handleRejectSharingRequest(ctx, request)
		}

	// --- Matter NOC ---
	case "/v1/groups/{groupId}/matter-nocs":
		if request.HTTPMethod == "POST" {
			// pathParts[2] in your old code corresponds to groupID here
			return handleMatterNOC(ctx, request, groupID)
		}

	// --- Group Capabilities (e.g. enabling Matter to convert a group to a fabric) ---
	case "/v1/groups/{groupId}/capabilities":
		if request.HTTPMethod == "POST" {
			return handleAddGroupCapabilities(ctx, request, groupID)
		}

	// --- Group & Subgroup Sharing Requests ---
	case "/v1/groups/{groupId}/sharing-requests",
		"/v1/groups/{groupId}/subgroups/{subGroupId}/sharing-requests":
		switch request.HTTPMethod {
		case "GET":
			return handleListGroupSharingRequests(ctx, request)
		case "POST":
			return handleSharingRequest(ctx, request)
		}

	case "/v1/groups/{groupId}/sharing-requests/{requestId}":
		if request.HTTPMethod == "DELETE" {
			return handleWithdrawGroupSharingRequest(ctx, request)
		}

	// --- Group Users ---
	case "/v1/groups/{groupId}/users":
		if request.HTTPMethod == "GET" {
			return handleListGroupUsers(ctx, request)
		}
	case "/v1/groups/{groupId}/users/{userId}":
		if request.HTTPMethod == "DELETE" {
			return handleDeleteGroupUser(ctx, request)
		}
	case "/v1/groups/{groupId}/subgroups/{subGroupId}/users/{userId}":
		if request.HTTPMethod == "DELETE" {
			return handleDeleteSubgroupUser(ctx, request)
		}

	// --- Node Operations ---
	case "/v1/groups/{groupId}/nodes/{nodeId}":
		switch request.HTTPMethod {
		case "DELETE":
			return handleRemoveNodeFromGroup(ctx, request, groupID, nodeID)
		}

	// --- Subgroup Node Operations ---
	// TODO: check if GET for /v1/groups/{groupId}/subgroups/{subGroupId}/nodes/{nodeId} is needed to retrieve node configuration within a subgroup
	case "/v1/groups/{groupId}/subgroups/{subGroupId}/nodes/{nodeId}":
		switch request.HTTPMethod {
		case "PUT":
			return handleUpdateSubgroupNodeOperation(ctx, request, groupID, subgroupID, nodeID, "add")
		case "DELETE":
			return handleUpdateSubgroupNodeOperation(ctx, request, groupID, subgroupID, nodeID, "remove")
		}

	// --- General Group Operations ---
	case "/v1/groups":
		switch request.HTTPMethod {
		case "GET":
			return handleListGroups(ctx, request)
		case "POST":
			return handlePostGroup(ctx, request)
		}

	case "/v1/groups/{groupId}":
		switch request.HTTPMethod {
		case "GET":
			return handleGetGroup(ctx, request)
		case "PATCH":
			return handlePatchGroup(ctx, request)
		case "DELETE":
			return handleDeleteGroup(ctx, request)
		}

	case "/v1/groups/{groupId}/subgroups":
		if request.HTTPMethod == "POST" {
			return handlePostGroup(ctx, request)
		}

	case "/v1/groups/{groupId}/subgroups/{subGroupId}":
		switch request.HTTPMethod {
		case "PATCH":
			return handlePatchSubGroup(ctx, request)
		case "DELETE":
			return handleDeleteSubgroup(ctx, request)
		}

	case "/v1/groups/{groupId}/custom-data",
		"/v1/groups/{groupId}/subgroups/{subGroupId}/custom-data":
		switch request.HTTPMethod {
		case "GET":
			return handleGetCustomData(ctx, request)
		case "PATCH":
			return handlePatchCustomData(ctx, request)
		case "DELETE":
			return handleDeleteCustomData(ctx, request)
		}

	case "/v1/groups/{groupId}/subgroups/{subGroupId}/users":
		if request.HTTPMethod == "GET" {
			return handleListSubgroupUsers(ctx, request)
		}

	default:
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Not found")), nil
	}

	return utils.APIGwRespJSON(http.StatusMethodNotAllowed, utils.NewAPIStatus("Method not allowed")), nil
}

func main() {
	lambda.Start(handleRequest)
}

// matterResponse is the group's Matter fabric data for a response; nil when the group is not a Matter group.
func matterResponse(ctx *rmngctx.RmngContext, grp *group.Group) map[string]interface{} {
	if _, ok := grp.CapabilityData[transport.TransportMatter]; !ok {
		return nil
	}
	matterCapability, ok := group.GetCapability(transport.TransportMatter)
	if !ok {
		return nil
	}
	data, err := matterCapability.GetResponseData(ctx, grp)
	if err != nil {
		rlog.Error(ctx).Err(err).Msg("failed to get the group's Matter data")
		return nil
	}
	return data
}
