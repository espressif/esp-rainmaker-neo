// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/utils/collections"

	iot_types "github.com/aws/aws-sdk-go-v2/service/iot/types"
	"github.com/aws/aws-sdk-go-v2/service/iotdataplane"
	"github.com/aws/smithy-go"
	"github.com/espressif/esp-cloud-common/go/rbac/rbac"

	ddbu "github.com/espressif/esp-rainmaker-neo/src/awsutils/dynamodbutil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/iotdputil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/iotutil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/s3util"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/nodes_online_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/hooks"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/builtin/matterbridge"
	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/builtin/mqtt"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/certutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils/cryptopolicy"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

type Node struct {
	ThingName    string
	Permissions  rbac.EntityPermissions
	Certificates []*iot_types.CertificateDescription
	// groups is the node's row as the node knows it: from its row, from the caller, or empty until known.
	groups group_node_db.NodesGroups
	// groupsFetched tells a node in no group from one never loaded, so a lookup reads the row at most once.
	groupsFetched bool
}

// SetCloudTransport names how the cloud reaches the node when the caller already knows it, so no row is read. Empty means mqtt.
func (n *Node) SetCloudTransport(name string) {
	if name == "" {
		name = transport.TransportMQTT
	}
	n.groups.CloudTransport = name
}

// SetNodesGroups hands the node its cloud transport and groups from a row the caller already read, so neither the shadow name nor the topic costs a read.
func (n *Node) SetNodesGroups(groups group_node_db.NodesGroups) {
	n.groups = groups
	n.groupsFetched = true
}

// CloudTransport reads the node's row only when nothing is known; a node whose groups were handed over without a transport, like one in no group, is on mqtt.
func (n *Node) CloudTransport(rmngCtx *rmngctx.RmngContext) (string, error) {
	if n.groups.CloudTransport != "" {
		return n.groups.CloudTransport, nil
	}
	if err := n.ensureGroups(rmngCtx); err != nil {
		return "", err
	}
	if n.groups.CloudTransport == "" {
		return transport.TransportMQTT, nil
	}
	return n.groups.CloudTransport, nil
}

// DataToDevice is the data to be sent to the device's topic from the cloud
type DataToDevice struct {
	Event []string
	Data  map[string]interface{}
	Node  *Node
}

func NewDataToDevice(node *Node) *DataToDevice {
	return &DataToDevice{
		Event: []string{},
		Data:  map[string]interface{}{},
		Node:  node,
	}
}

// GetParams retrieves device-specific parameters from the node's shadow data
// Returns the device parameters as a map, or an empty map if the device is not found
func (n *Node) GetParams(ctx *rmngctx.RmngContext, deviceName string) (map[string]interface{}, error) {
	// Get current device state from IoT shadow
	shadowData, err := n.ReadFromReportedShadow(ctx)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to get device shadow data")
	}

	// Extract device data from shadow params
	if shadowData.Params == nil {
		return map[string]interface{}{}, nil
	}

	deviceData, ok := shadowData.Params[deviceName]
	if !ok {
		return map[string]interface{}{}, nil
	}

	deviceDataMap, ok := deviceData.(map[string]interface{})
	if !ok {
		return nil, rmerror.NewRMError(fmt.Errorf("invalid device data format for device %s", deviceName), "invalid device data format")
	}

	return deviceDataMap, nil
}

func (d *DataToDevice) Send(ctx context.Context) error {
	if len(d.Event) > 0 {
		d.Data["event"] = d.Event
		rmngContext := rmngctx.NewRmngContextWithCtx(ctx, utils.NewSystemActor())
		err := d.Node.SendFromCloud(rmngContext, d.Data)
		if err != nil {
			return rmerror.NewRMError(err, "failed to publish to device from cloud")
		}
	}
	return nil
}

func NewNode(thingName string) *Node {
	n := &Node{
		ThingName: thingName,
	}
	// A node has all permissions to itself
	n.Permissions.SetAllow(utils.NodeAll.String(), thingName)
	return n
}

func (n *Node) GetID() string {
	return n.ThingName
}

func (n *Node) GetPermissions() *rbac.EntityPermissions {
	return &n.Permissions
}

// rollbackTracker tracks resources that need to be cleaned up in case of failure
type rollbackTracker struct {
	certID    string
	thingName string
	certArn   string
	cleanup   bool
}

func (r *rollbackTracker) rollback(ctx context.Context) {
	if !r.cleanup {
		return
	}

	if r.thingName != "" {
		if err := iotutil.DeleteThing(ctx, r.thingName); err != nil {
			rlog.Error(ctx).Err(err).Msg("failed to rollback thing creation")
		}
	}

	if r.certID != "" {
		if r.certArn != "" && r.thingName != "" {
			if err := iotutil.DetachThingPrincipal(ctx, r.thingName, r.certArn); err != nil {
				rlog.Error(ctx).Err(err).Msg("failed to rollback certificate attachment")
			}
		}
		if err := iotutil.DeleteCertificate(ctx, r.certID); err != nil {
			rlog.Error(ctx).Err(err).Msg("failed to rollback certificate registration")
		}
	}
}

// registerCertOrRecoverARN registers certPEM in IoT Core. On
// ResourceAlreadyExistsException (the retry-of-partial-success path, or the
// same-cert update path) it recovers the canonical ARN via DescribeCertificate
// and reports alreadyExisted = true. Callers use that flag to decide whether
// to track the cert for rollback — only the call that actually registered
// the cert should clean it up.
func registerCertOrRecoverARN(ctx context.Context, certPEM string) (arn string, alreadyExisted bool, err error) {
	rawArn, regErr := iotutil.RegisterCertificate(ctx, certPEM)
	if regErr == nil {
		return rawArn, false, nil
	}
	var apiErr smithy.APIError
	if !errors.As(regErr, &apiErr) || apiErr.ErrorCode() != "ResourceAlreadyExistsException" {
		return "", false, rmerror.NewRMError(regErr, "failed to register certificate")
	}
	rlog.Debug(ctx).Msg("certificate already registered, recovering ARN")
	certID, idErr := iotutil.GetCertIDFromPEM(certPEM)
	if idErr != nil {
		return "", false, rmerror.NewRMError(idErr, "failed to compute cert ID for already-registered certificate")
	}
	descArn, descErr := iotutil.DescribeCertificateARN(ctx, certID)
	if descErr != nil {
		return "", false, rmerror.NewRMError(descErr, "failed to recover ARN for already-registered certificate")
	}
	return descArn, true, nil
}

// registerInIotCore rolls back only what this call created, so a retry never deletes an earlier attempt's cert or thing.
func (n *Node) registerInIotCore(rmngCtx *rmngctx.RmngContext, certPEM string, reg Registration) error {
	// Initialize rollback tracker
	rb := &rollbackTracker{cleanup: true}
	defer rb.rollback(rmngCtx.Context)

	certArn, alreadyExisted, err := registerCertOrRecoverARN(rmngCtx.Context, certPEM)
	if err != nil {
		return err
	}

	// Only mark the cert for rollback if THIS call registered it. A cert that
	// pre-existed (retry path) belongs to a prior attempt and must not be
	// deleted by this attempt's rollback.
	if !alreadyExisted {
		certID, _ := iotutil.ExtractCertIDFromARN(certArn)
		rb.certID = certID
		rb.certArn = certArn
	}

	// Create a new thing in IoT Core. As with the cert, mark for rollback only
	// if THIS call created the Thing — a Thing left over from a prior attempt
	// must not be deleted by this attempt's rollback.
	createdThingHere := true
	err = iotutil.CreateThing(rmngCtx.Context, n.ThingName)
	if err != nil {
		var awsErr smithy.APIError
		if errors.As(err, &awsErr) && awsErr.ErrorCode() == "ResourceAlreadyExistsException" {
			rlog.Debug(rmngCtx).Msg("thing already exists")
			createdThingHere = false
		} else {
			return rmerror.NewRMError(err, "failed to create thing")
		}
	}
	if createdThingHere {
		rb.thingName = n.ThingName
	}

	// Attach the certificate to the thing
	err = iotutil.AttachCertificateToThing(rmngCtx.Context, n.ThingName, certArn)
	if err != nil {
		return rmerror.NewRMError(err, "failed to attach certificate to thing")
	}

	err = iotutil.AttachDefaultPolicy(rmngCtx.Context, certArn, reg.Services)
	if err != nil {
		var awsErr smithy.APIError
		if errors.As(err, &awsErr) && awsErr.ErrorCode() == "ResourceAlreadyExistsException" {
			rlog.Debug(rmngCtx).Msg("default policy already attached to thing")
		} else {
			return rmerror.NewRMError(err, "failed to attach default policy to thing")
		}
	}

	// A kvs node's signaling channel is created with its video policy, so no
	// registration path can grant one without the other. A failure fails
	// registration; the deferred rollback removes the half-provisioned cert/thing.
	if err := iotutil.EnsureSignalingChannel(rmngCtx.Context, n.ThingName, reg.Services); err != nil {
		return rmerror.NewRMError(err, "failed to create signaling channel")
	}

	// A role's policy is on the cert before the device connects; a failure fails registration and the deferred rollback removes the half-provisioned cert/thing.
	if err := AttachRolePolicies(rmngCtx, reg, certArn); err != nil {
		return rmerror.NewRMError(err, "failed to attach the role policies")
	}

	// If we reach here, everything succeeded
	rb.cleanup = false
	return nil
}

func (n *Node) LoadCertificates(ctx context.Context) error {
	certificates, err := iotutil.GetThingCertificates(ctx, n.ThingName)
	if err != nil {
		return rmerror.NewRMError(err, "failed to get thing certificates")
	}
	n.Certificates = certificates

	return nil
}

// VerifySignature returns the attached certificate whose key verifies the signature over the challenge, so a caller can read what that certificate says about the node and never another one on the thing. Each key is checked over the hash cryptopolicy.ChallengeDigest pairs with it.
func (n *Node) VerifySignature(challenge []byte, signature []byte) (*x509.Certificate, error) {
	for _, cert := range n.Certificates {
		if cert == nil || cert.CertificatePem == nil {
			continue
		}
		block, _ := pem.Decode([]byte(*cert.CertificatePem))
		if block == nil {
			continue
		}

		parsedCert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}

		hash, challengeHash := cryptopolicy.ChallengeDigest(parsedCert.PublicKey, challenge)
		switch publicKey := parsedCert.PublicKey.(type) {
		case *rsa.PublicKey:
			err = rsa.VerifyPSS(publicKey, hash, challengeHash, signature, nil)
		case *ecdsa.PublicKey:
			if ecdsa.VerifyASN1(publicKey, challengeHash, signature) {
				err = nil
			} else {
				err = fmt.Errorf("ECDSA signature verification failed")
			}
		default:
			continue
		}

		if err == nil {
			return parsedCert, nil
		}
	}
	return nil, fmt.Errorf("invalid signature: no matching certificate found")
}

func (n *Node) fetchGroups(rmngCtx *rmngctx.RmngContext) error {
	groups, err := group.GetNodesGroup(rmngCtx, n.ThingName)
	if err != nil {
		return err
	}
	if groups.Group == "" {
		n.groupsFetched = true
		return nil
	}
	n.SetNodesGroups(groups)
	return nil
}

// ensureGroups loads the node's groups at most once; groups a caller handed over count as loaded.
func (n *Node) ensureGroups(rmngCtx *rmngctx.RmngContext) error {
	if n.groups.Group != "" || n.groupsFetched {
		return nil
	}
	return n.fetchGroups(rmngCtx)
}

func (n *Node) GetNodesGroups(rmngCtx *rmngctx.RmngContext) (group_node_db.NodesGroups, error) {
	if err := n.ensureGroups(rmngCtx); err != nil {
		return group_node_db.NodesGroups{}, err
	}
	return n.groups, nil
}

// GetShadowNameForNodeGroups generates a shadow name based on the node's group and subgroups
// The format is "params-{groupID}-{subgroup1}-{subgroup2}-..." where subgroups are sorted alphabetically
func GetShadowNameForNodeGroups(groups group_node_db.NodesGroups) string {
	return "params-" + GroupInfoStr(groups)
}

// GroupInfoStr is the group and its sorted subgroups as firmware names them in its notify topic and shadow: {g1, [s2, s1]} -> "g1-s1-s2".
func GroupInfoStr(groups group_node_db.NodesGroups) string {
	groupInfo := groups.Group
	sortedSubGroups := make([]string, len(groups.SubGroups))
	copy(sortedSubGroups, groups.SubGroups)
	sort.Strings(sortedSubGroups)
	for _, subGroupID := range sortedSubGroups {
		groupInfo += fmt.Sprintf("-%s", subGroupID)
	}
	return groupInfo
}

// Function to get indexed shadow name for the node
func (n *Node) getIndexedShadowName(rmngCtx *rmngctx.RmngContext) (string, error) {
	return "iparams", nil
}

// getShadowName returns the node's shadow name. A group-less node is not a
// special case: GetShadowNameForNodeGroups renders "params-" for an empty group,
// which is the name such a node publishes into and the one association deletes.
func (n *Node) getShadowName(rmngCtx *rmngctx.RmngContext) (string, error) {
	if err := n.ensureGroups(rmngCtx); err != nil {
		return "", rmerror.NewRMError(err, fmt.Sprintf("failed to fetch groups for node %s", n.ThingName))
	}
	return GetShadowNameForNodeGroups(n.groups), nil
}

func (n *Node) WriteToReportedShadow(rmngCtx *rmngctx.RmngContext, data ReportedOrDesiredShadow) error {
	return n.WriteToShadow(rmngCtx, "reported", data)
}

// WriteReportedState writes reported as the reported state of the node's params shadow, for a from-node message carrying more than ReportedOrDesiredShadow holds: embed ReportedOrDesiredShadow and add the extra fields beside it.
func (n *Node) WriteReportedState(rmngCtx *rmngctx.RmngContext, reported any) error {
	shadowName, err := n.writableShadowName(rmngCtx)
	if err != nil {
		return err
	}
	return n.updateShadow(rmngCtx, shadowName, map[string]any{"state": map[string]any{"reported": reported}})
}

func (n *Node) WriteToShadow(rmngCtx *rmngctx.RmngContext, target string, data ReportedOrDesiredShadow) error {
	shadowName, err := n.writableShadowName(rmngCtx)
	if err != nil {
		return err
	}
	return n.writeToShadow(rmngCtx, shadowName, target, data)
}

// writableShadowName checks the caller may write the node's shadow and names its params shadow.
func (n *Node) writableShadowName(rmngCtx *rmngctx.RmngContext) (string, error) {
	if err := rmngCtx.IsAuthorized(utils.NodeWriteShadow, n.ThingName); err != nil {
		return "", rmerror.NewRMError(err, "user does not have write access to the node")
	}
	shadowName, err := n.getShadowName(rmngCtx)
	if err != nil {
		return "", rmerror.NewRMError(err, "failed to get shadow name")
	}
	return shadowName, nil
}

// WriteToIndexedReportedShadow writes the data to the 'reported' indexed shadow of the node
func (n *Node) WriteToIndexedReportedShadow(rmngCtx *rmngctx.RmngContext, data ReportedOrDesiredShadow) error {
	if err := rmngCtx.IsAuthorized(utils.NodeWriteShadow, n.ThingName); err != nil {
		return rmerror.NewRMError(err, "user does not have write access to the node")
	}

	shadowName, err := n.getIndexedShadowName(rmngCtx)
	if err != nil {
		return rmerror.NewRMError(err, "failed to get indexed shadow name")
	}
	return n.writeToShadow(rmngCtx, shadowName, "reported", data)
}

// ClearUserTags clears user tags from the iparams shadow.
func (n *Node) ClearUserTags(rmngCtx *rmngctx.RmngContext) error {
	if err := rmngCtx.IsAuthorized(utils.NodeWriteShadow, n.ThingName); err != nil {
		return rmerror.NewRMError(err, "user does not have write access to the node")
	}

	shadowName, err := n.getIndexedShadowName(rmngCtx)
	if err != nil {
		return rmerror.NewRMError(err, "failed to get indexed shadow name")
	}

	// Explicit null using raw JSONfor "t" so the shadow merge deletes the tags.
	// Because WriteToIndexedReportedShadow() uses TagsObj.Tags which has omitempty, which would silently drop a nil map instead of emitting "t": null.
	payload := []byte(`{"state":{"reported":{"data":{"user":{"t":null}}}}}`)
	return iotdputil.UpdateThingShadow(rmngCtx.Context, n.ThingName, shadowName, payload)
}

// writeToShadow is a helper function to write data to a specific shadow
func (n *Node) writeToShadow(rmngCtx *rmngctx.RmngContext, shadowName string, target string, data ReportedOrDesiredShadow) error {
	var updatePayload IoTNodeShadow
	switch target {
	case "reported":
		updatePayload = IoTNodeShadow{
			State: &ShadowState{
				Reported: &data,
			},
		}
	case "desired":
		updatePayload = IoTNodeShadow{
			State: &ShadowState{
				Desired: &data,
			},
		}
	default:
		return rmerror.NewRMError(fmt.Errorf("invalid shadow target"), "")
	}
	return n.updateShadow(rmngCtx, shadowName, updatePayload)
}

// updateShadow sends update as the named shadow's update document.
func (n *Node) updateShadow(rmngCtx *rmngctx.RmngContext, shadowName string, update any) error {
	payload, err := json.Marshal(update)
	if err != nil {
		return err
	}
	if err := iotdputil.UpdateThingShadow(rmngCtx.Context, n.ThingName, shadowName, payload); err != nil {
		return rmerror.NewRMError(err, "failed to publish to shadow")
	}
	return nil
}

func (n *Node) SendFromCloud(rmngCtx *rmngctx.RmngContext, data map[string]interface{}) error {
	cloudTransport, err := n.transportImpl(rmngCtx)
	if err != nil {
		return err
	}
	return n.sent(rmngCtx, "from_cloud", cloudTransport.SendFromCloud(rmngCtx.Context, n.ThingName, data))
}

// SendParams drops data unsent, with no error, when the node's transport takes none.
func (n *Node) SendParams(rmngCtx *rmngctx.RmngContext, data map[string]interface{}) error {
	shadow, err := n.getShadowName(rmngCtx)
	if err != nil {
		return rmerror.NewRMError(err, "failed to get shadow name")
	}
	cloudTransport, err := n.transportImpl(rmngCtx)
	if err != nil {
		return err
	}
	return n.sent(rmngCtx, "params", cloudTransport.SendParams(rmngCtx.Context, n.ThingName, shadow, data))
}

// toNodeMember is what group control read about a member, handed to the member's to-node Lambda so it skips its row read; its JSON is the event's member field.
type toNodeMember struct {
	Group          string   `json:"group"`
	SubGroups      []string `json:"subgroups,omitempty"`
	CloudTransport string   `json:"cloud_transport"`
	Alias          string   `json:"alias,omitempty"`
}

// SendGroupControl hands the node's transport a group control message for a node that cannot hear the group topic; the node's groups must already be set, as group control read them.
func (n *Node) SendGroupControl(rmngCtx *rmngctx.RmngContext, control map[string]interface{}, sentAt time.Time) error {
	groups, err := n.GetNodesGroups(rmngCtx)
	if err != nil {
		return err
	}
	cloudTransport, err := n.transportImpl(rmngCtx)
	if err != nil {
		return err
	}
	member, err := json.Marshal(toNodeMember{Group: groups.Group, SubGroups: groups.SubGroups, CloudTransport: groups.CloudTransport, Alias: groups.Alias})
	if err != nil {
		return rmerror.NewRMError(err, "failed to marshal the member for "+n.ThingName)
	}
	return cloudTransport.SendGroupControl(rmngCtx.Context, n.ThingName, GetShadowNameForNodeGroups(groups), member, control, sentAt)
}

// SetMemberGroups sets the groups group control passed in a to-node event's member, which only core writes, so the plugin's to-node Lambda skips its row read.
func (n *Node) SetMemberGroups(member json.RawMessage) error {
	var memberGroups toNodeMember
	if err := json.Unmarshal(member, &memberGroups); err != nil {
		return rmerror.NewRMError(err, "failed to read the to-node event's member")
	}
	n.SetNodesGroups(group_node_db.NodesGroups{Group: memberGroups.Group, SubGroups: memberGroups.SubGroups, CloudTransport: memberGroups.CloudTransport, Alias: memberGroups.Alias})
	return nil
}

func (n *Node) transportImpl(rmngCtx *rmngctx.RmngContext) (transport.Transport, error) {
	if err := rmngCtx.IsAuthorized(utils.NodePublishToDevice, n.ThingName); err != nil {
		return nil, rmerror.NewRMError(err, "user does not have publish to device access")
	}
	name, err := n.CloudTransport(rmngCtx)
	if err != nil {
		return nil, err
	}
	cloudTransport, err := transport.Get(name)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to describe the node's transport")
	}
	return cloudTransport, nil
}

func (n *Node) sent(rmngCtx *rmngctx.RmngContext, what string, err error) error {
	if errors.Is(err, transport.ErrNoToNode) {
		rlog.Debug(rmngCtx).Str("node_id", n.ThingName).Msg(what + " dropped: the node's transport takes none")
		return nil
	}
	return err
}

func (n *Node) NotifyCleanupGroupAddSync(rmngCtx *rmngctx.RmngContext, oldGroups group_node_db.NodesGroups, groupID string) error {
	n.groups.Group = groupID
	n.groups.SubGroups = []string{}

	// Set the group_id attribute on the IoT tßhing so the device can subscribe to group
	// control topics via the static policy variable ${iot:Connection.Thing.Attributes[group_id]}.
	// Best-effort: attribute update failure must not block the group membership operation.
	if err := iotutil.UpdateThingAttribute(rmngCtx.Context, n.ThingName, "group_id", groupID); err != nil {
		rlog.Error(rmngCtx).Err(err).Str("nodeID", n.ThingName).Str("groupID", groupID).Msg("failed to set group_id attribute on IoT thing")
	}

	err := n.MoveShadowFrom(rmngCtx, oldGroups)
	if err != nil {
		// Log error but continue
		rlog.Error(rmngCtx).Err(err).Send()
	}

	// Clear old user tags when moving from a different group
	if oldGroups.Group != "" {
		if err := n.ClearUserTags(rmngCtx); err != nil {
			rlog.Error(rmngCtx).Err(err).Send()
		}
	}

	return n.SendGetGroupInfo(rmngCtx.Context)
}

func (n *Node) NotifySubGroupUpdate(rmngCtx *rmngctx.RmngContext, oldGroups group_node_db.NodesGroups, subGroupID string, operationType group_node_db.SubGroupOperationType) error {
	n.groups.Group = oldGroups.Group
	// The row's transport, so the group-info message reaches a plugin node on its plugin's from_cloud topic.
	n.groups.CloudTransport = oldGroups.CloudTransport
	if operationType == group_node_db.SubGroupOperationTypeAdd {
		n.groups.SubGroups = append(oldGroups.SubGroups, subGroupID)
	} else {
		// A fresh slice, so oldGroups.SubGroups (used below for the old shadow name) is not mutated in place.
		n.groups.SubGroups = nil
		for _, subGroup := range oldGroups.SubGroups {
			if subGroup != subGroupID {
				n.groups.SubGroups = append(n.groups.SubGroups, subGroup)
			}
		}
	}

	err := n.MoveShadowFrom(rmngCtx, oldGroups)
	if err != nil {
		// Log error but continue
		rlog.Error(rmngCtx).Err(err).Send()
	}
	return n.SendGetGroupInfo(rmngCtx.Context)
}

func (n *Node) NotifyCleaupNodeFromGroupSync(rmngCtx *rmngctx.RmngContext, oldGroups group_node_db.NodesGroups) error {
	// Clear group information since node is no longer in any group; the transport stays the row's, so the message reaches a plugin node.
	n.groups.Group = ""
	n.groups.SubGroups = []string{}
	n.groups.CloudTransport = oldGroups.CloudTransport

	if err := iotutil.UpdateThingAttribute(rmngCtx.Context, n.ThingName, "group_id", ""); err != nil {
		rlog.Warn(rmngCtx).Err(err).Str("nodeID", n.ThingName).Msg("failed to clear group_id attribute on IoT thing")
	}

	// Delete the old group shadow
	err := n.DeleteShadow(rmngCtx, oldGroups)
	if err != nil {
		// Log error but continue
		rlog.Error(rmngCtx).Err(err).Send()
	}

	// Clear user tags from iparams shadow
	err = n.ClearUserTags(rmngCtx)
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
	}

	// Send notification to device that it's no longer part of any group
	return n.SendGetGroupInfo(rmngCtx.Context)
}

func (n *Node) CopyShadow(rmngCtx *rmngctx.RmngContext, oldShadowName, newShadowName string) error {
	iotClient := awscommon.GetIoTDataPlaneClient()

	getShadowInput := &iotdataplane.GetThingShadowInput{
		ShadowName: &oldShadowName,
		ThingName:  &n.ThingName,
	}

	getShadowOutput, err := iotClient.GetThingShadow(rmngCtx.Context, getShadowInput)
	if err != nil {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "ResourceNotFoundException" {
			return nil
		}
		return rmerror.NewRMError(err, "failed to get old shadow")
	}

	// Parse old shadow
	var shadowState IoTNodeShadow
	err = json.Unmarshal(getShadowOutput.Payload, &shadowState)
	if err != nil {
		// No sane shadow to copy
		return nil
	}

	// Only keep the state field
	if shadowState.State != nil {
		shadowStateToUpdate := IoTNodeShadow{
			State: shadowState.State,
		}

		shadowBytes, err := json.Marshal(shadowStateToUpdate)
		if err != nil {
			return rmerror.NewRMError(err, "failed to marshal shadow state")
		}

		err = iotdputil.UpdateThingShadow(rmngCtx.Context, n.ThingName, newShadowName, shadowBytes)
		if err != nil {
			return rmerror.NewRMError(err, "failed to update new shadow")
		}
	}

	return nil
}

// MoveShadow moves the contents from old shadow name to new shadow name and deletes the old shadow
func (n *Node) MoveShadowFrom(rmngCtx *rmngctx.RmngContext, oldGroup group_node_db.NodesGroups) error {
	newGroup, err := n.GetNodesGroups(rmngCtx)
	if err != nil {
		return rmerror.NewRMError(err, "failed to get new group")
	}
	return n.MoveShadow(rmngCtx, oldGroup, newGroup)
}

// MoveShadow moves the contents from old shadow name to new shadow name and deletes the old shadow
// This separate API is maintained for simplification in testing purposes
func (n *Node) MoveShadow(rmngCtx *rmngctx.RmngContext, oldGroup, newGroup group_node_db.NodesGroups) error {
	oldShadowName := GetShadowNameForNodeGroups(oldGroup)
	newShadowName := GetShadowNameForNodeGroups(newGroup)

	if oldGroup.Group == newGroup.Group {
		// Previous shadow is copied only when we are in the same group
		// This is to avoid scenarios where a device changed ownership, and the new owner
		// gets the old shadow
		err := n.CopyShadow(rmngCtx, oldShadowName, newShadowName)
		if err != nil {
			return err
		}
	}

	// Skip deletion if shadow names are the same
	if oldShadowName == newShadowName {
		return nil
	}

	return n.deleteShadowByName(rmngCtx, oldShadowName)
}

// DeleteShadow deletes the shadow associated with the old group configuration
func (n *Node) DeleteShadow(rmngCtx *rmngctx.RmngContext, oldGroups group_node_db.NodesGroups) error {
	if oldGroups.Group == "" {
		return nil
	}
	return n.deleteShadowByName(rmngCtx, GetShadowNameForNodeGroups(oldGroups))
}

// deleteShadowByName deletes a named shadow. ResourceNotFoundException is treated as success.
func (n *Node) deleteShadowByName(rmngCtx *rmngctx.RmngContext, shadowName string) error {
	iotClient := awscommon.GetIoTDataPlaneClient()
	_, err := iotClient.DeleteThingShadow(rmngCtx.Context, &iotdataplane.DeleteThingShadowInput{
		ShadowName: &shadowName,
		ThingName:  &n.ThingName,
	})
	if err != nil {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "ResourceNotFoundException" {
			return nil
		}
		return rmerror.NewRMError(err, "failed to delete shadow")
	}
	return nil
}

// SendAlexaEnabled sends a notification to the device about its Alexa enabled status
func (n *Node) SendAlexaEnabled(ctx context.Context) error {
	data := NewDataToDevice(n)
	AppendGetAlexaEn(data, true)
	err := data.Send(ctx)
	if err != nil {
		return err
	}
	return nil
}

// UpdateAlexaEnabled updates the Alexa enabled status for the node
func (n *Node) UpdateAlexaEnabled(ctx context.Context, enabled bool) error {
	rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, n)
	nodeDetailsDB := node_details_db.NewNodeDetailsDB(rmngCtx)
	return nodeDetailsDB.UpdateServiceData("alexa_en", enabled)
}

func HandleGetAlexaEnWithNodeDetails(ctx context.Context, n *Node, responseData *DataToDevice, nodeDetails *node_details_db.NodeDetails) error {
	alexaEnabled := false
	if nodeDetails != nil {
		enabled, err := nodeDetails.GetServiceData("alexa_en")
		if err == nil && enabled != nil {
			if enabledBool, ok := enabled.(bool); ok {
				alexaEnabled = enabledBool
			}
		}
	}

	AppendGetAlexaEn(responseData, alexaEnabled)
	return nil
}

// AppendGetAlexaEn appends Alexa enabled status to the response
func AppendGetAlexaEn(data *DataToDevice, alexaEnabled bool) {
	data.Event = append(data.Event, "getAlexaEn")
	data.Data["getAlexaEn"] = map[string]interface{}{
		"enabled": alexaEnabled,
	}
}

// SendGVAEnabled sends a notification to the device about its GVA enabled status
func (n *Node) SendGVAEnabled(ctx context.Context) error {
	data := NewDataToDevice(n)
	AppendGetGVAEn(data, true)
	err := data.Send(ctx)
	if err != nil {
		return err
	}
	return nil
}

// UpdateGVAEnabled updates the GVA enabled status for the node
func (n *Node) UpdateGVAEnabled(ctx context.Context, enabled bool) error {
	rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, n)
	nodeDetailsDB := node_details_db.NewNodeDetailsDB(rmngCtx)
	return nodeDetailsDB.UpdateServiceData("gva_en", enabled)
}

// HandleGetGVAEnWithNodeDetails handles the getGVAEn event with pre-fetched NodeDetails
func HandleGetGVAEnWithNodeDetails(ctx context.Context, n *Node, responseData *DataToDevice, nodeDetails *node_details_db.NodeDetails) error {
	gvaEnabled := false
	if nodeDetails != nil {
		enabled, err := nodeDetails.GetServiceData("gva_en")
		if err == nil && enabled != nil {
			if enabledBool, ok := enabled.(bool); ok {
				gvaEnabled = enabledBool
			}
		}
	}

	AppendGetGVAEn(responseData, gvaEnabled)
	return nil
}

// AppendGetGVAEn appends GVA enabled status to the response
func AppendGetGVAEn(data *DataToDevice, gvaEnabled bool) {
	data.Event = append(data.Event, "getGVAEn")
	data.Data["getGVAEn"] = map[string]interface{}{
		"enabled": gvaEnabled,
	}
}

// SendSTEnabled sends a notification to the device about its SmartThings enabled status
func (n *Node) SendSTEnabled(ctx context.Context) error {
	data := NewDataToDevice(n)
	AppendGetSTEn(data, true)
	err := data.Send(ctx)
	if err != nil {
		return err
	}
	return nil
}

// UpdateSTEnabled updates the SmartThings enabled status for the node
func (n *Node) UpdateSTEnabled(ctx context.Context, enabled bool) error {
	rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, n)
	nodeDetailsDB := node_details_db.NewNodeDetailsDB(rmngCtx)
	return nodeDetailsDB.UpdateServiceData("st_en", enabled)
}

// HandleGetSTEnWithNodeDetails handles the getSTEn event with pre-fetched NodeDetails
func HandleGetSTEnWithNodeDetails(ctx context.Context, n *Node, responseData *DataToDevice, nodeDetails *node_details_db.NodeDetails) error {
	stEnabled := false
	if nodeDetails != nil {
		enabled, err := nodeDetails.GetServiceData("st_en")
		if err == nil && enabled != nil {
			if enabledBool, ok := enabled.(bool); ok {
				stEnabled = enabledBool
			}
		}
	}

	AppendGetSTEn(responseData, stEnabled)
	return nil
}

// AppendGetSTEn appends SmartThings enabled status to the response
func AppendGetSTEn(data *DataToDevice, stEnabled bool) {
	data.Event = append(data.Event, "getSTEn")
	data.Data["getSTEn"] = map[string]interface{}{
		"enabled": stEnabled,
	}
}

// SendGetGroupInfo generates the group info for the node and sends it to the device
func (n *Node) SendGetGroupInfo(ctx context.Context) error {
	data := NewDataToDevice(n)
	err := n.HandleGetGroupInfo(ctx, data)
	if err != nil {
		return err
	}
	return data.Send(ctx)
}

// HandleGetGroupInfo gets the group info for the node and adds it to the response
func (n *Node) HandleGetGroupInfo(ctx context.Context, response *DataToDevice) error {
	rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, n)
	// TODO: redundant read, an earlier func in the notify path already fetched this node's group info, optimise
	groups, err := n.GetNodesGroups(rmngCtx)
	if err != nil {
		return rmerror.NewRMError(err, "error getting group for node")
	}

	grpInfo := map[string]interface{}{}
	if len(groups.SubGroups) == 0 {
		if groups.Group != "" {
			// Only encode if group exists, otherwise its an empty map
			grpInfo["pgrp"] = groups.Group
		}
	} else {
		// If subgroups are present, then group obviously exists
		grpInfo["pgrp"] = groups.Group
		grpInfo["subgrps"] = groups.SubGroups
	}

	response.Event = append(response.Event, "getGroupInfo")
	response.Data["getGroupInfo"] = grpInfo
	return nil
}

func (n *Node) HandleSetNodeConfig(ctx context.Context, nodeConfig map[string]interface{}, response *DataToDevice) error {
	rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, n)
	configService := config.NewConfigService()

	prior, err := configService.SetNodeConfig(rmngCtx, nodeConfig)
	if err == nil {
		// Ahead of the hook: a failed hook makes the device upload again, and that upload no longer differs from what is stored.
		n.emitConfigChangeIfNeeded(rmngCtx, prior, nodeConfig)
		err = hooks.OnNodeConfigUploaded(rmngCtx, hooks.Node{NodeID: n.ThingName, CloudTransport: prior.CloudTransport()})
	}

	result := map[string]interface{}{"status": "success"}
	if err != nil {
		result = map[string]interface{}{"status": "error", "error": err.Error()}
	}
	response.Event = append(response.Event, "setNodeConfig")
	response.Data["setNodeConfig"] = result
	return err
}

// emitConfigChangeIfNeeded diffs the device list and, when it changed and the
// node is in a group, percolates a config_change to the notifications Lambda.
// Best-effort: never fails the setNodeConfig ACK.
func (n *Node) emitConfigChangeIfNeeded(rmngCtx *rmngctx.RmngContext, prior *node_details_db.NodeDetails, nodeConfig map[string]interface{}) {
	prevConfig, err := prior.GetServiceData(config.NewConfigService().GetName())
	if err != nil {
		rlog.Warn(rmngCtx).Err(err).Msg("failed to read the previous node config for VA diff; skipping config change notify")
		return
	}
	// No previous config is a first write, so every device diffs as added.
	var oldCfg config.NodeCfg
	if prevConfig != nil {
		if oldCfg, err = config.ToNodeCfg(prevConfig); err != nil {
			rlog.Warn(rmngCtx).Err(err).Msg("failed to decode previous node config for VA diff; skipping config change notify")
			return
		}
	}
	newCfg, err := config.ToNodeCfg(nodeConfig)
	if err != nil {
		rlog.Warn(rmngCtx).Err(err).Msg("failed to decode new node config for VA diff; skipping config change notify")
		return
	}
	diff := config.DiffDevices(oldCfg, newCfg)
	if !diff.HasChanges() {
		return
	}
	groups, err := n.GetNodesGroups(rmngCtx)
	if err != nil {
		rlog.Warn(rmngCtx).Err(err).Msg("failed to get node groups for config change notify; skipping")
		return
	}
	if groups.Group == "" {
		return
	}
	EmitConfigChangeAsync(rmngCtx, n.ThingName, groups.Group, groups.SubGroups, diff, newCfg)
}

// The app writes the timezone straight to the shadow, so nothing else bounds it.
const maxTimezoneLen = 64

// ReadTimezone reads the shadow, not a copy on the record, as the app writes the timezone straight to the shadow: {"Time": {"TZ": "Asia/Kolkata"}} -> "Asia/Kolkata".
func (n *Node) ReadTimezone(rmngCtx *rmngctx.RmngContext, nodeCfg config.NodeCfg) (string, error) {
	if !nodeCfg.HasTimezone() {
		return "", nil // The config declares no timezone param.
	}
	reported, err := n.ReadFromReportedShadow(rmngCtx)
	if err != nil {
		return "", rmerror.NewRMError(err, "failed to read the node's reported shadow")
	}
	tz := nodeCfg.GetTimezone(reported.Params)
	if len(tz) > maxTimezoneLen {
		rlog.Warn(rmngCtx).Str("node_id", n.ThingName).Int("tz_len", len(tz)).Msg("Ignored the node's timezone, which is too long")
		return "", nil
	}
	return tz, nil
}

// ReadLocationConsent is true when the shadow holds no consent, as it is on by default and the device sends no location without it.
func (n *Node) ReadLocationConsent(rmngCtx *rmngctx.RmngContext, nodeCfg config.NodeCfg) (bool, error) {
	if !nodeCfg.HasLocationConsent() {
		return true, nil
	}
	reported, err := n.ReadFromReportedShadow(rmngCtx)
	if err != nil {
		return false, rmerror.NewRMError(err, "failed to read the node's reported shadow")
	}
	given, ok := nodeCfg.GetLocationConsent(reported.Params)
	return !ok || given, nil
}

// ReadFromReportedShadow reads the data from the 'reported' shadow of the node
func (n *Node) ReadFromReportedShadow(rmngCtx *rmngctx.RmngContext) (ReportedOrDesiredShadow, error) {
	return n.ReadFromShadow(rmngCtx, "reported")
}

func (n *Node) ReadFromShadow(rmngCtx *rmngctx.RmngContext, target string) (ReportedOrDesiredShadow, error) {
	if err := rmngCtx.IsAuthorized(utils.NodeReadShadow, n.ThingName); err != nil {
		return ReportedOrDesiredShadow{}, rmerror.NewRMError(err, "user does not have read access to the node")
	}

	shadowName, err := n.getShadowName(rmngCtx)
	if err != nil {
		return ReportedOrDesiredShadow{}, rmerror.NewRMError(err, "failed to get shadow name")
	}

	iotClient := awscommon.GetIoTDataPlaneClient()
	getThingShadowInput := &iotdataplane.GetThingShadowInput{
		ThingName:  &n.ThingName,
		ShadowName: &shadowName,
	}

	output, err := iotClient.GetThingShadow(rmngCtx.Context, getThingShadowInput)
	if err != nil {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "ResourceNotFoundException" {
			return ReportedOrDesiredShadow{}, nil
		}
		return ReportedOrDesiredShadow{}, rmerror.NewRMError(err, "failed to get shadow")
	}

	var shadowState IoTNodeShadow
	err = json.Unmarshal(output.Payload, &shadowState)
	if err != nil {
		return ReportedOrDesiredShadow{}, rmerror.NewRMError(err, "failed to unmarshal shadow state")
	}

	if shadowState.State == nil {
		return ReportedOrDesiredShadow{}, nil
	}

	switch target {
	case "reported":
		if shadowState.State.Reported == nil {
			return ReportedOrDesiredShadow{}, nil
		}
		return *shadowState.State.Reported, nil
	case "desired":
		if shadowState.State.Desired == nil {
			return ReportedOrDesiredShadow{}, nil
		}
		return *shadowState.State.Desired, nil
	default:
		return ReportedOrDesiredShadow{}, rmerror.NewRMError(nil, "invalid target state")
	}
}

func HandleGetSchedVerWithNodeDetails(ctx context.Context, n *Node, responseData *DataToDevice, nodeDetails *node_details_db.NodeDetails) error {
	var version int64 = 0
	if nodeDetails != nil {
		versionPtr, err := nodeDetails.GetServiceVersion("schedule")
		if err == nil && versionPtr != nil {
			version = *versionPtr
		}
	}

	AppendGetSchedVer(responseData, &version)
	return nil
}

// AppendGetSchedVer appends schedule version to the response
func AppendGetSchedVer(data *DataToDevice, version *int64) {
	data.Event = append(data.Event, "getSchedVer")
	data.Data["getSchedVer"] = map[string]interface{}{
		"version": version,
	}
}

// AppendGetTimeSync appends the current server time (epoch ms) to the response.
// Lets devices set their wall clock over the existing MQTT connection instead
// of waiting for SNTP to converge; accuracy is bounded by message latency.
func AppendGetTimeSync(data *DataToDevice) {
	data.Event = append(data.Event, "getTimeSync")
	data.Data["getTimeSync"] = map[string]interface{}{
		"time": time.Now().UnixMilli(),
	}
}

// HandleGetSchedDetails handles the getSchedDetails event with pre-fetched NodeDetails
func HandleGetSchedDetailsWithNodeDetails(ctx context.Context, n *Node, responseData *DataToDevice, nodeDetails *node_details_db.NodeDetails) error {
	scheduleMap := make(map[string]interface{})
	var version int64 = 0

	if nodeDetails != nil {
		scheduleData, err := nodeDetails.GetServiceData("schedule")
		if err == nil && scheduleData != nil {
			if scheduleDataMap, ok := scheduleData.(map[string]interface{}); ok {
				scheduleMap = scheduleDataMap
			}
		}

		// Get version
		versionPtr, err := nodeDetails.GetServiceVersion("schedule")
		if err == nil && versionPtr != nil {
			version = *versionPtr
		}
	}

	AppendGetSchedDetails(ctx, responseData, scheduleMap, &version)
	return nil
}

// AppendGetSchedDetails appends schedule details to the response
func AppendGetSchedDetails(ctx context.Context, data *DataToDevice, scheduleData map[string]interface{}, version *int64) {
	rlog.Debug(ctx).Interface("scheduleData", scheduleData).Int64("version", *version).Msg("Appending schedule details to response")
	data.Event = append(data.Event, "getSchedDetails")

	// Create response with version field
	response := make(map[string]interface{})
	for k, v := range scheduleData {
		response[k] = v
	}
	response["version"] = version

	data.Data["getSchedDetails"] = response
}

// SendScheduleDetails sends the device the schedules on details, the record as the caller just wrote it.
func (n *Node) SendScheduleDetails(ctx context.Context, details *node_details_db.NodeDetails) error {
	return n.sendFromRecord(ctx, details, HandleGetSchedDetailsWithNodeDetails)
}

// sendFromRecord sends what add puts together from the node's record, on the transport the record names: a node just removed from its group has no row left to name one.
func (n *Node) sendFromRecord(ctx context.Context, details *node_details_db.NodeDetails, add func(context.Context, *Node, *DataToDevice, *node_details_db.NodeDetails) error) error {
	if n.groups.CloudTransport == "" {
		n.SetCloudTransport(details.CloudTransport())
	}
	data := NewDataToDevice(n)
	if err := add(ctx, n, data, details); err != nil {
		return rmerror.NewRMError(err, "failed to build the message to the device")
	}
	return data.Send(ctx)
}

// HandleGetTriggerVerWithNodeDetails handles the getTriggerVer event with pre-fetched NodeDetails
func HandleGetTriggerVerWithNodeDetails(ctx context.Context, n *Node, responseData *DataToDevice, nodeDetails *node_details_db.NodeDetails) error {
	var version int64 = 0
	if nodeDetails != nil {
		versionPtr, err := nodeDetails.GetServiceVersion("trigger")
		if err == nil && versionPtr != nil {
			version = *versionPtr
		}
	}

	AppendGetTriggerVer(responseData, &version)
	return nil
}

// AppendGetTriggerVer appends trigger version to the response
func AppendGetTriggerVer(data *DataToDevice, version *int64) {
	data.Event = append(data.Event, "getTriggerVer")
	data.Data["getTriggerVer"] = map[string]interface{}{
		"version": version,
	}
}

// HandleGetTriggerDetailsWithNodeDetails handles the getTriggerDetails event with pre-fetched NodeDetails
func HandleGetTriggerDetailsWithNodeDetails(ctx context.Context, n *Node, responseData *DataToDevice, nodeDetails *node_details_db.NodeDetails) error {
	triggerMap := make(map[string]interface{})
	var version int64 = 0

	if nodeDetails != nil {
		triggerData, err := nodeDetails.GetServiceData("trigger")
		if err == nil && triggerData != nil {
			if data, ok := triggerData.(map[string]interface{}); ok {
				triggerMap = data
			}
		}

		// Get version
		versionPtr, err := nodeDetails.GetServiceVersion("trigger")
		if err == nil && versionPtr != nil {
			version = *versionPtr
		}
	}

	AppendGetTriggerDetails(ctx, responseData, triggerMap, &version)
	return nil
}

// AppendGetTriggerDetails appends trigger details to the response
func AppendGetTriggerDetails(ctx context.Context, data *DataToDevice, triggerData map[string]interface{}, version *int64) {
	rlog.Debug(ctx).Interface("triggerData", triggerData).Int64("version", *version).Msg("Appending trigger details to response")
	data.Event = append(data.Event, "getTriggerDetails")

	// Create response with version field
	response := make(map[string]interface{})
	for k, v := range triggerData {
		response[k] = v
	}
	response["version"] = version

	data.Data["getTriggerDetails"] = response
}

// SendTriggerDetails sends the device the triggers on details, the record as the caller just wrote it.
func (n *Node) SendTriggerDetails(ctx context.Context, details *node_details_db.NodeDetails) error {
	return n.sendFromRecord(ctx, details, HandleGetTriggerDetailsWithNodeDetails)
}

// publicAssetsRegion is where upload_rmng_outputs.py creates the public-assets bucket, whatever the stack region.
const publicAssetsRegion = "us-east-1"

// clientOutputsLocation returns the public-assets bucket and key that
// upload_rmng_outputs.py writes the sanitized client outputs to. The bucket is
// account-scoped and always lives in us-east-1; the object is region-partitioned.
func clientOutputsLocation() (string, string) {
	bucket := "rmng-public-assets-" + awscommon.GetAccountId()
	key := awscommon.GetRmngRegion() + "/rmng-client-outputs.json"
	return bucket, key
}

// HandleGetServerConfig answers with the server config keys that the request tree names.
func HandleGetServerConfig(ctx context.Context, n *Node, request map[string]interface{}, responseData *DataToDevice) error {
	bucket, key := clientOutputsLocation()

	content, err := s3util.GetObjectContent(ctx, bucket, key, s3util.WithRegion(publicAssetsRegion))
	if err != nil {
		return rmerror.NewRMError(err, "failed to fetch server config from S3")
	}

	outputs := make(map[string]interface{})
	if len(content) > 0 {
		if err := json.Unmarshal(content, &outputs); err != nil {
			return rmerror.NewRMError(err, "failed to parse server config")
		}
	}

	AppendGetServerConfig(responseData, SelectServerConfig(request, outputs))
	return nil
}

// SelectServerConfig copies the string values the request tree names, where null marks a key and an object marks a level:
// {"rmng-base": {"StackRegion": null, "Nope": null}} -> {"rmng-base": {"StackRegion": "us-east-1"}}. Unknown keys, non-string values and empty levels are omitted.
func SelectServerConfig(request, outputs map[string]interface{}) map[string]interface{} {
	selected := make(map[string]interface{})
	for name, req := range request {
		stored, ok := outputs[name]
		if !ok {
			continue
		}
		switch req := req.(type) {
		case nil:
			if value, isString := stored.(string); isString {
				selected[name] = value
			}
		case map[string]interface{}:
			level, isLevel := stored.(map[string]interface{})
			if !isLevel {
				continue
			}
			if sub := SelectServerConfig(req, level); len(sub) > 0 {
				selected[name] = sub
			}
		}
	}
	return selected
}

func AppendGetServerConfig(data *DataToDevice, outputs map[string]interface{}) {
	data.Event = append(data.Event, "getServerConfig")
	data.Data["getServerConfig"] = outputs
}

func GetGroupIDFromShadowName(shadowName string) (string, []string, error) {
	groupID := ""
	subGroupIDs := []string{}
	if strings.HasPrefix(shadowName, "params-") {
		parts := strings.Split(shadowName, "-")
		if len(parts) > 1 {
			groupID = parts[1]
			for i := 2; i < len(parts); i++ {
				subGroupIDs = append(subGroupIDs, parts[i])
			}
		}
	}
	return groupID, subGroupIDs, nil
}

// CreateAdminGroupIfNotExists creates admin groups if they don't already exist.
// If parentGroupName is provided, validates hierarchy and creates parent/child as needed.
// If parentGroupName is empty, groups are created flat (no parent validation).
func CreateAdminGroupIfNotExists(ctx context.Context, groupNames []string, parentGroupName string) error {
	parentExists := true // no parent to create when flat
	if parentGroupName != "" {
		parentDesc, err := iotutil.DescribeThingGroup(ctx, parentGroupName)
		if err != nil {
			return rmerror.NewRMError(err, fmt.Sprintf("failed to describe parent group %s", parentGroupName))
		}
		parentExists = parentDesc != nil
	}

	for _, groupName := range groupNames {
		desc, err := iotutil.DescribeThingGroup(ctx, groupName)
		if err != nil {
			return rmerror.NewRMError(err, fmt.Sprintf("failed to describe thing group %s", groupName))
		}

		if desc != nil {
			// Group exists — if a parent was requested, validate hierarchy
			if parentGroupName != "" {
				existingParent := ""
				if desc.ThingGroupMetadata != nil && desc.ThingGroupMetadata.ParentGroupName != nil {
					existingParent = *desc.ThingGroupMetadata.ParentGroupName
				}
				if existingParent != parentGroupName {
					return rmerror.NewRMError(
						fmt.Errorf("group %s already exists under parent %q, expected parent %q", groupName, existingParent, parentGroupName),
						"admin group parent mismatch",
					)
				}
			}
			continue
		}

		// Group does not exist — ensure parent exists first (if specified)
		if parentGroupName != "" && !parentExists {
			err = iotutil.CreateThingGroup(ctx, parentGroupName, "")
			if err != nil {
				return rmerror.NewRMError(err, fmt.Sprintf("failed to create parent group %s", parentGroupName))
			}
			parentExists = true
		}

		err = iotutil.CreateThingGroup(ctx, groupName, parentGroupName)
		if err != nil {
			return rmerror.NewRMError(err, fmt.Sprintf("failed to create thing group %s", groupName))
		}
	}
	return nil
}

// AddToAdminGroups adds the node to a thing group
func (n *Node) AddToAdminGroups(rmngCtx *rmngctx.RmngContext, groupNames []string) error {
	if rmngCtx == nil {
		return rmerror.NewRMError(nil, "context is nil, cannot add to admin groups")
	}
	// Then add the thing to the group
	for _, groupName := range groupNames {
		if groupName == "" {
			continue
		}
		err := iotutil.AddThingToGroup(rmngCtx.Context, n.ThingName, groupName)
		if err != nil {
			return rmerror.NewRMError(err, fmt.Sprintf("failed to add thing to group %s", groupName))
		}
	}
	return nil
}

// ReadFromIndexedReportedShadow reads the 'reported' section of the indexed shadow (iparams)
func (n *Node) ReadFromIndexedReportedShadow(rmngCtx *rmngctx.RmngContext) (ReportedOrDesiredShadow, error) {
	if err := rmngCtx.IsAuthorized(utils.NodeReadShadow, n.ThingName); err != nil {
		return ReportedOrDesiredShadow{}, rmerror.NewRMError(err, "user does not have read access to the node")
	}

	shadowName, err := n.getIndexedShadowName(rmngCtx)
	if err != nil {
		return ReportedOrDesiredShadow{}, rmerror.NewRMError(err, "failed to get indexed shadow name")
	}

	iotClient := awscommon.GetIoTDataPlaneClient()
	getThingShadowInput := &iotdataplane.GetThingShadowInput{
		ThingName:  &n.ThingName,
		ShadowName: &shadowName,
	}

	output, err := iotClient.GetThingShadow(rmngCtx.Context, getThingShadowInput)
	if err != nil {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "ResourceNotFoundException" {
			return ReportedOrDesiredShadow{}, nil
		}
		return ReportedOrDesiredShadow{}, rmerror.NewRMError(err, "failed to get indexed shadow")
	}

	var shadowState IoTNodeShadow
	err = json.Unmarshal(output.Payload, &shadowState)
	if err != nil {
		return ReportedOrDesiredShadow{}, rmerror.NewRMError(err, "failed to unmarshal indexed shadow state")
	}

	if shadowState.State == nil || shadowState.State.Reported == nil {
		return ReportedOrDesiredShadow{}, nil
	}

	return *shadowState.State.Reported, nil
}

// UpdateTagsMap writes tags from a map to the indexed shadow. Values can be strings or nil (to delete).
func (n *Node) UpdateTagsMap(rmngCtx *rmngctx.RmngContext, tags map[string]interface{}, tagsType TagType) error {
	if len(tags) == 0 {
		return nil
	}

	var shadow ReportedOrDesiredShadow
	tagsObj := &TagsObj{Tags: tags}

	switch tagsType {
	case TagTypeAdmin:
		shadow = ReportedOrDesiredShadow{Data: &Data{Admin: tagsObj}}
	case TagTypeDevice:
		shadow = ReportedOrDesiredShadow{Data: &Data{Device: tagsObj}}
	case TagTypeUser:
		shadow = ReportedOrDesiredShadow{Data: &Data{User: tagsObj}}
	default:
		return rmerror.NewRMError(fmt.Errorf("invalid tag type: %s", tagsType), "")
	}

	err := n.WriteToIndexedReportedShadow(rmngCtx, shadow)
	if err != nil {
		return rmerror.NewRMError(err, "failed to write tags to indexed shadow")
	}

	return nil
}

// AddTags parses "key:value" strings and writes them to the indexed shadow.
func (n *Node) AddTags(rmngCtx *rmngctx.RmngContext, tags []string, tagsType TagType) error {
	if len(tags) == 0 {
		return nil
	}

	tagsMap := make(map[string]interface{})
	for _, tagNameValue := range tags {
		parts := strings.SplitN(tagNameValue, ":", 2)
		if len(parts) < 2 {
			rlog.Error(rmngCtx).Msgf("Invalid tag format: %s", tagNameValue)
			continue
		}
		tagsMap[parts[0]] = parts[1]
	}

	return n.UpdateTagsMap(rmngCtx, tagsMap, tagsType)
}

func GetNodeIdFromCert(cert *x509.Certificate) string {
	return cert.Subject.CommonName
}

func ValidateCAAndGetNodeId(nodeCert string, caCert string) (string, error) {
	certBlock, _ := pem.Decode([]byte(nodeCert))
	if certBlock == nil {
		return "", rmerror.NewRMError(fmt.Errorf("failed to parse the uploaded certificate"), "")
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return "", rmerror.NewRMError(fmt.Errorf("failed to parse certificate"), "")
	}
	if err := cryptopolicy.CheckPublicKey(cert.PublicKey); err != nil {
		return "", rmerror.NewRMError(err, "certificate key is not allowed").WithClientStatus(http.StatusBadRequest, "The certificate key type or size is not supported")
	}

	if transport, err := TransportFromCertificate(cert); err != nil {
		return "", err
	} else if transport != "" {
		return "", rmerror.NewRMError(ErrPluginCertificate, "certificate names the "+transport+" transport").WithClientStatus(http.StatusBadRequest, "The certificate belongs to a plugin's claim")
	}

	if caCert != "" {
		caCertBlock, _ := pem.Decode([]byte(caCert))
		if caCertBlock == nil {
			return "", rmerror.NewRMError(fmt.Errorf("failed to parse the uploaded ca certificate"), "")
		}

		caCert, err := x509.ParseCertificate(caCertBlock.Bytes)
		if err != nil {
			return "", rmerror.NewRMError(err, "failed to parse CA certificate")
		}
		if err := cryptopolicy.CheckPublicKey(caCert.PublicKey); err != nil {
			return "", rmerror.NewRMError(err, "CA certificate key is not allowed").WithClientStatus(http.StatusBadRequest, "The CA certificate key type or size is not supported")
		}

		if err := certutil.VerifyCertificateChain(cert, caCert); err != nil {
			return "", rmerror.NewRMError(err, "Certificate chain verification failed")
		}
	}

	return GetNodeIdFromCert(cert), nil
}

// applyMetadata adds the node to admin groups and writes tags. Shared
// between the register and update flows — both apply the same idempotent
// calls with the same error wrapping. Each block is a no-op when its input
// slice is empty.
func (n *Node) applyMetadata(rmngCtx *rmngctx.RmngContext, adminGroupNames []string, tags []string) error {
	if len(adminGroupNames) > 0 {
		if err := n.AddToAdminGroups(rmngCtx, adminGroupNames); err != nil {
			return rmerror.NewRMError(err, "failed to add to admin groups")
		}
	}
	if len(tags) > 0 {
		if err := n.AddTags(rmngCtx, tags, TagTypeAdmin); err != nil {
			return rmerror.NewRMError(err, "failed to add tags")
		}
	}
	return nil
}

func RegisterNodeInRmng(rmngCtx *rmngctx.RmngContext, cert string, caCert string, adminGroupNames []string, tags []string, adminId string, reg Registration) (string, error) {
	if rmngCtx == nil {
		return "", rmerror.NewRMError(nil, "context is nil, cannot register node")
	}
	nodeId, err := ValidateCAAndGetNodeId(cert, caCert)
	if err != nil {
		return "", rmerror.NewRMError(err, "failed to validate ca or cert and get node id")
	}
	rmngCtx.EnrichLogger("nid", nodeId)

	if err := ValidateNodeID(nodeId); err != nil {
		return nodeId, err
	}

	n := NewNode(nodeId)

	// Cheap pre-check so a duplicate costs one read instead of a full IoT Core
	// provisioning round trip — re-submitting a 10k-row CSV would otherwise
	// register 10k certs and things before every row failed. The conditional put
	// below is still the authoritative check: two concurrent registrations of the
	// same cert both pass this read, and only one wins the put.
	// Read scoped to this one node: the callers hold nodeadmin:*, which does not
	// cover node:get, and granting it deployment-wide would be far wider than the
	// check needs.
	if err := rmngCtx.SetAllow(utils.NodeGet, nodeId); err != nil {
		return "", rmerror.NewRMError(err, "failed to grant permissions")
	}

	detailsDB := node_details_db.NewNodeDetailsDB(rmngCtx)
	if existing, err := detailsDB.GetNodeDetails(nodeId); err != nil {
		rlog.Warn(rmngCtx).Err(err).Msg("failed to check for an existing node row, continuing")
	} else if existing != nil {
		return nodeId, ErrNodeAlreadyRegistered
	}

	if err := n.registerInIotCore(rmngCtx, cert, reg); err != nil {
		return nodeId, rmerror.NewRMError(err, "failed to register")
	}

	// AddNode's conditional put is what detects a re-registration. Other write
	// failures stay non-fatal: the row is opportunistic and downstream lookups
	// treat its absence like any other missing row.
	details := node_details_db.NewNodeDetails(nodeId, transport.TransportMQTT, reg.Roles, reg.Services)
	details.RegTs, details.AdminID = time.Now().Unix(), adminId
	if err := detailsDB.AddNode(details); err != nil {
		if ddbu.IsConditionFailed(err) {
			return nodeId, ErrNodeAlreadyRegistered
		}
		rlog.Warn(rmngCtx).Err(err).Msg("failed to record node details row")
	}

	if err := n.applyMetadata(rmngCtx, adminGroupNames, tags); err != nil {
		return nodeId, err
	}

	rlog.Info(rmngCtx).Msgf("Node registered successfully")
	return nodeId, nil
}

// ErrNodeNotFound is returned by UpdateNodeInRmng when the target node has no
// row in node_details. Callers (the bulk update container) record this as a
// failure with a clean reason rather than treating it as a transport error.
var ErrNodeNotFound = errors.New("node not found")

// ErrNodeOnPlugin is returned by UpdateNodeInRmng for a certificate update on a plugin node; only that plugin's claim, or a Wi-Fi claim, changes its identity.
var ErrNodeOnPlugin = errors.New("node is on a plugin transport")

// ErrPluginCertificate is returned for a certificate whose subject names a plugin transport: only that plugin's claim issues one, so an admin or Wi-Fi path never accepts it.
var ErrPluginCertificate = errors.New("certificate names a plugin transport")

// ErrNodeAlreadyRegistered is returned by RegisterNodeInRmng when the node is
// already registered. Handlers map it to HTTP 409; use UpdateNodeInRmng to
// modify an existing node.
var ErrNodeAlreadyRegistered = errors.New("node already registered")

// ErrInvalidNodeID is returned by ValidateNodeID, and so by RegisterNodeInRmng, for an ID a plugin's child-naming rules forbid (docs/en/specs/bridge.md §3.1).
var ErrInvalidNodeID = errors.New(`node id must not contain "--" or end in "-"`)

// ValidateNodeID rejects an ID a parent's "<parent>--*" policy grant could match (bridge.md §3.1): "node1" -> nil; "a--b" or "a-" -> ErrInvalidNodeID.
func ValidateNodeID(nodeID string) error {
	if group.IsChildNode(nodeID) || strings.HasSuffix(nodeID, "-") {
		return ErrInvalidNodeID
	}
	return nil
}

// UpdateNodeInRmng applies metadata updates (admin groups, tags) and
// optionally a cert update to an existing registered node.
//
// newCertPEM == "" means the cert binding is left untouched. When non-empty,
// the new cert is registered (idempotent — recovers ARN if already
// registered), attached to the Thing, given the default policy, and any
// previously-attached certs are detached and deactivated. This is the
// "operator correction" use case: a wrong PEM was registered and needs to be
// replaced with the right one. Note: cloud-side only — nothing here pushes
// the new cert to the device, which is what distinguishes this from key
// rotation.
//
// Existence is checked against node_details (the project's source of truth
// for "is this node ours?"); a missing row is reported as ErrNodeNotFound so
// the caller can record it cleanly.
//
// All operations are idempotent: re-running this for the same nodeID with
// the same inputs is a no-op — making update-jobs safe to retry by the same
// failed-nodes-export workflow as registration.
//
// Roles and services are left untouched: callers such as bulk update do not state what the node is.
func UpdateNodeInRmng(rmngCtx *rmngctx.RmngContext, nodeID string, newCertPEM string, adminGroupNames []string, tags []string, reg Registration) error {
	details, _, err := lookUpNode(rmngCtx, nodeID)
	if err != nil {
		return err
	}

	n := NewNode(nodeID)

	if newCertPEM != "" {
		// Only a claim changes a node's transport; a certificate from an admin on a plugin node would bind an MQTT identity to a node that has no session.
		if !transport.IsBuiltIn(details.CloudTransport()) {
			return ErrNodeOnPlugin
		}
		oldCerts, err := snapshotOldCerts(rmngCtx, n, newCertPEM)
		if err != nil {
			return rmerror.NewRMError(err, "failed to update node certificate")
		}
		// A bulk update states no services or roles, so the new cert keeps the old certs' policies and never drops file, video or a plugin's access (#266).
		keep, err := oldCertPolicies(rmngCtx, oldCerts)
		if err != nil {
			return rmerror.NewRMError(err, "failed to update node certificate")
		}
		if err := bindNewCert(rmngCtx, n, newCertPEM, reg, keep); err != nil {
			return rmerror.NewRMError(err, "failed to update node certificate")
		}
		if err := retireOldCerts(rmngCtx, n, oldCerts); err != nil {
			return rmerror.NewRMError(err, "failed to update node certificate")
		}
	}

	return n.applyMetadata(rmngCtx, adminGroupNames, tags)
}

// ReplaceNodeInRmng is UpdateNodeInRmng for a claim, whose services and roles replace the node's and which moves a plugin node onto its own session; a missing record is ErrNodeNotFound.
func ReplaceNodeInRmng(rmngCtx *rmngctx.RmngContext, nodeID, certPEM string, tags []string, reg Registration) error {
	details, detailsDB, err := lookUpNode(rmngCtx, nodeID)
	if err != nil {
		return err
	}
	node := NewNode(nodeID)

	if transport.IsBuiltIn(details.CloudTransport()) {
		if err := replaceCertificate(rmngCtx, detailsDB, details, node, certPEM, reg); err != nil {
			return err
		}
		return node.applyMetadata(rmngCtx, nil, tags)
	}

	if _, err := ValidateCAAndGetNodeId(certPEM, ""); err != nil {
		return rmerror.NewRMError(err, "invalid cert PEM")
	}
	newCertID, err := iotutil.GetCertIDFromPEM(certPEM)
	if err != nil {
		return rmerror.NewRMError(err, "failed to compute cert ID for new cert")
	}
	// Association reads the transport from whichever certificate verifies, so the plugin's must stop first. If the bind below then fails the node stays on the plugin with no active certificate, and the device's next claim repeats the sequence.
	if err := iotutil.DeactivateAttachedCertsExcept(rmngCtx.Context, node.ThingName, newCertID); err != nil {
		return rmerror.NewRMError(err, "failed to deactivate the node's certificates")
	}
	if err := bindNewCert(rmngCtx, node, certPEM, reg, nil); err != nil {
		return rmerror.NewRMError(err, "failed to bind the node's certificate")
	}
	groupNodeDB := group_node_db.NewGroupNodeDB(rmngCtx)
	row, err := groupNodeDB.GetGroupNodeByNodeID(nodeID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to read the node's group row")
	}
	// Ahead of the record, so a failure leaves the node on the plugin and the device's next claim repeats it; a node in no group has no row to move.
	if row != nil {
		// The claimant owns the device, not necessarily its group, and the claim rewrites only this node's row.
		if err := rmngCtx.SetAllow(utils.GroupEditNodes, row.GroupID); err != nil {
			return rmerror.NewRMError(err, "failed to grant the group row's edit")
		}
		if err := groupNodeDB.SyncNodeTransports(row, group_node_db.MQTTNode, reg.Roles); err != nil {
			return rmerror.NewRMError(err, "failed to move the node's group row onto mqtt")
		}
	}
	if err := detailsDB.ClaimDirectNode(nodeID, details.CloudTransport(), reg.Roles, reg.Services); err != nil {
		return rmerror.NewRMError(err, "failed to move the node onto mqtt")
	}
	hooks.OnNodeRolesChanged(rmngCtx, hooks.Node{NodeID: nodeID, CloudTransport: details.CloudTransport()})
	return node.applyMetadata(rmngCtx, nil, tags)
}

// lookUpNode reads the node's record; a missing one is ErrNodeNotFound.
func lookUpNode(rmngCtx *rmngctx.RmngContext, nodeID string) (*node_details_db.NodeDetails, *node_details_db.NodeDetailsDB, error) {
	if rmngCtx == nil {
		return nil, nil, rmerror.NewRMError(nil, "context is nil, cannot update node")
	}
	rmngCtx.EnrichLogger("nid", nodeID)

	details, err := GetRecord(rmngCtx, nodeID)
	if err != nil {
		return nil, nil, rmerror.NewRMError(err, "failed to look up node")
	}
	if details == nil {
		return nil, nil, ErrNodeNotFound
	}
	return details, node_details_db.NewNodeDetailsDB(rmngCtx), nil
}

// replaceCertificate swaps a node's certificate for a claim's, and the claim's roles and services replace the stored ones.
func replaceCertificate(rmngCtx *rmngctx.RmngContext, detailsDB *node_details_db.NodeDetailsDB, details *node_details_db.NodeDetails, node *Node, certPEM string, reg Registration) error {
	oldCerts, err := snapshotOldCerts(rmngCtx, node, certPEM)
	if err != nil {
		return rmerror.NewRMError(err, "failed to replace node certificate")
	}
	// A claim's services and roles decide alone, so a node re-claimed without one loses its policy.
	if err := bindNewCert(rmngCtx, node, certPEM, reg, nil); err != nil {
		return rmerror.NewRMError(err, "failed to replace node certificate")
	}
	if err := retireOldCerts(rmngCtx, node, oldCerts); err != nil {
		return rmerror.NewRMError(err, "failed to replace node certificate")
	}
	oldRoles := details.Roles()
	// Ahead of the record, so a failure leaves the roles different and the next claim repeats this and the hook below.
	if !slices.Equal(oldRoles, reg.Roles) {
		if err := group_node_db.NewGroupNodeDB(rmngCtx).SetRoles(node.ThingName, reg.Roles); err != nil {
			return rmerror.NewRMError(err, "failed to copy the node's roles to its group row")
		}
	}
	// The record takes the replacement cert's roles and services even when the claim states none.
	if err := detailsDB.SetRolesAndServices(node.ThingName, reg.Roles, reg.Services); err != nil {
		return rmerror.NewRMError(err, "failed to update node roles and services")
	}
	// A role the node lost tells its stack, so it can clean up, e.g. delete a demoted parent's children.
	if lost := collections.Difference(oldRoles, reg.Roles); len(lost) > 0 {
		hooks.OnNodeRolesChanged(rmngCtx, hooks.Node{NodeID: node.ThingName, CloudTransport: details.CloudTransport(), Roles: lost})
	}
	return nil
}

// snapshotOldCerts validates newCertPEM and lists the Thing's certs other than the new one, taken before anything is attached so retireOldCerts knows exactly what to clean up.
func snapshotOldCerts(rmngCtx *rmngctx.RmngContext, n *Node, newCertPEM string) ([]*iot_types.CertificateDescription, error) {
	if _, err := ValidateCAAndGetNodeId(newCertPEM, ""); err != nil {
		return nil, rmerror.NewRMError(err, "invalid cert PEM")
	}
	newCertID, err := iotutil.GetCertIDFromPEM(newCertPEM)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to compute cert ID for new cert")
	}
	existingCerts, err := iotutil.GetThingCertificates(rmngCtx.Context, n.ThingName)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to list existing thing certificates")
	}
	var oldCerts []*iot_types.CertificateDescription
	for _, cert := range existingCerts {
		if cert == nil || cert.CertificateId == nil || *cert.CertificateId == newCertID {
			continue
		}
		oldCerts = append(oldCerts, cert)
	}
	return oldCerts, nil
}

// oldCertPolicies returns the policies attached to oldCerts; read it before touching the Thing so a failed read leaves the node as it was.
func oldCertPolicies(rmngCtx *rmngctx.RmngContext, oldCerts []*iot_types.CertificateDescription) ([]string, error) {
	var policies []string
	for _, cert := range oldCerts {
		if cert.CertificateArn == nil {
			continue
		}
		names, err := iotutil.ListAttachedPolicies(rmngCtx.Context, *cert.CertificateArn)
		if err != nil {
			return nil, rmerror.NewRMError(err, fmt.Sprintf("failed to read policies of old cert %s", *cert.CertificateId))
		}
		policies = append(policies, names...)
	}
	return policies, nil
}

// bindNewCert attaches the old cert's extra policies to the new one, so a replacement keeps every grant the node had.
func bindNewCert(rmngCtx *rmngctx.RmngContext, node *Node, newCertPEM string, reg Registration, extraPolicies []string) error {
	newCertArn, _, err := registerCertOrRecoverARN(rmngCtx.Context, newCertPEM)
	if err != nil {
		return err
	}
	if err := iotutil.AttachCertificateToThing(rmngCtx.Context, node.ThingName, newCertArn); err != nil {
		return rmerror.NewRMError(err, "failed to attach new cert to thing")
	}
	if err := iotutil.AttachDefaultPolicy(rmngCtx.Context, newCertArn, reg.Services); err != nil {
		return rmerror.NewRMError(err, "failed to attach default policy to new cert")
	}
	if err := iotutil.AttachPolicies(rmngCtx.Context, newCertArn, extraPolicies); err != nil {
		return rmerror.NewRMError(err, "failed to carry old cert policies to new cert")
	}
	// Same rule as first registration: the video policy comes with its channel.
	if err := iotutil.EnsureSignalingChannel(rmngCtx.Context, node.ThingName, reg.Services); err != nil {
		return rmerror.NewRMError(err, "failed to create signaling channel for replacement cert")
	}
	if err := AttachRolePolicies(rmngCtx, reg, newCertArn); err != nil {
		return rmerror.NewRMError(err, "failed to attach the role policies to the replacement cert")
	}
	return nil
}

// retireOldCerts deactivates and detaches oldCerts: an operator correction is defeated if the wrong cert stays active alongside the new one.
func retireOldCerts(rmngCtx *rmngctx.RmngContext, n *Node, oldCerts []*iot_types.CertificateDescription) error {
	arns := make([]string, 0, len(oldCerts))
	for _, cert := range oldCerts {
		if cert.CertificateArn != nil {
			arns = append(arns, *cert.CertificateArn)
		}
	}
	return iotutil.DeactivateListedCertsExcept(rmngCtx.Context, n.ThingName, arns, "")
}

// SessionMatches reports whether the stored session entry matches the
// incoming event. Both fields are checked because MQTT persistent
// sessions keep the same SessionID across reconnects — only
// VersionNumber increments. ReceivePresence sends neither, so there a newer stored connect is what makes a disconnect stale.
func SessionMatches(current nodes_online_db.NodesOnlineEntry, event transport.PresenceEvent) bool {
	if current.SessionID != event.SessionID || current.VersionNumber != event.VersionNumber {
		return false
	}
	return event.SessionID != "" || current.Timestamp <= event.Timestamp
}

// BuildDisconnectShadow constructs the reported shadow payload for a
// node that has gone offline, including disconnect metadata when present.
func BuildDisconnectShadow(event transport.PresenceEvent) ReportedOrDesiredShadow {
	shadow := ReportedOrDesiredShadow{Online: utils.Ptr(false)}
	if event.DisconnectReason != "" || event.Timestamp != 0 {
		shadow.DisconnectInfo = &DisconnectInfo{
			LastDisconnectReason:    event.DisconnectReason,
			LastDisconnectTimestamp: event.Timestamp,
		}
	}
	return shadow
}
