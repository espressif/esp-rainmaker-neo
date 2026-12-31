// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Sidewalk claiming: assign a node ID to a device MAC address, mint the device's Sidewalk credentials, and return both to the phone app.
//
// See docs/en/specs/sidewalk.md section 5. A node has one wireless device, named by alias_sidewalk on its record, and every claim reuses it: only a node naming none, or naming one AWS no longer has, mints, because every mint spends a device-profile signature and AWS documents nothing about getting one back.
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/iotutil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/ssmutil"
	"github.com/espressif/esp-rainmaker-neo/src/claim"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/mfg"
	sidewalktransport "github.com/espressif/esp-rainmaker-neo/src/sidewalk/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/parallel"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngrequest"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iotwireless"
	"github.com/aws/aws-sdk-go-v2/service/iotwireless/types"
	"github.com/google/uuid"
)

// claimResource must byte-match the path the CDK builds from its resource segments (src/sidewalk/handlers/core.py), or every request is a 404.
const claimResource = "/v1/sidewalk/claim"

// deviceProfileParameterEnv names the SSM parameter holding the device profile new devices are minted against. It is read at claim time, so an operator moving to a new profile changes SSM and redeploys nothing.
const deviceProfileParameterEnv = "SIDEWALK_DEVICE_PROFILE_PARAMETER"

// fromNodeDestinationNameEnv is the IoT Wireless destination this deployment's from-node messages arrive on.
const fromNodeDestinationNameEnv = "SIDEWALK_FROM_NODE_DESTINATION_NAME"

// locationDestinationNameEnv is the IoT Wireless destination the positions AWS resolves for this deployment's devices go to.
const locationDestinationNameEnv = "SIDEWALK_LOCATION_DESTINATION_NAME"

// deploymentTagEnv is this deployment's value for deploymentTagKey. The claim role reaches only wireless devices carrying it, because every deployment in an account shares us-east-1.
const deploymentTagEnv = "SIDEWALK_DEPLOYMENT_TAG"

const (
	managedByTag   = "ManagedBy"
	managedByValue = "rmng-sidewalk"
	nodeIDTag      = "node_id"
	// Must match DEPLOYMENT_TAG_KEY in src/sidewalk/handlers/core.py: the IAM conditions key on it.
	deploymentTagKey = "rmng_deployment"
)

// What the caller is told; the error's own text is for the log.
const (
	msgNotConfigured = "Sidewalk is not configured on this deployment"
	msgThrottled     = "AWS IoT Wireless is busy; retry later"
	msgUnreadable    = "Sidewalk settings could not be read; retry later"
	msgMintFailed    = "Failed to mint the device's Sidewalk credentials"
	msgRetry         = "Another claim of this device is in progress; retry shortly"
	msgIssueFailed   = "Failed to issue certificate"
	msgMisconfigured = "Claiming is misconfigured"
	// msgOtherPlugin refuses a node on another plugin's transport; a node on its own connection, e.g. a Wi-Fi one, is moved in place.
	msgOtherPlugin = "This node is on another plugin's transport, or has a role"
)

// errDeviceGone: AWS no longer has the wireless device the record names, or the device profile it was minted against.
var errDeviceGone = errors.New("the wireless device is gone")

var alias = sidewalktransport.Alias

// ClaimRequest is the body of POST /v1/sidewalk/claim. The field name and its normalisation match assisted claiming's.
type ClaimRequest struct {
	MacAddr string `json:"mac_addr" validate:"required"`
}

// ClaimResponse is what the app writes to the device. MfgBinaryB64 carries the device's private keys and SMSN, so it is never logged; the app decodes it and writes raw bytes. Certificate is the claiming CA's certificate over the device's P-256 key and CACertificate its issuer, as the Wi-Fi claim returns them.
type ClaimResponse struct {
	NodeID        string `json:"node_id"`
	MfgBinaryB64  string `json:"mfg_binary_b64"`
	Certificate   string `json:"certificate"`
	CACertificate string `json:"ca_certificate"`
}

func handleRequest(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	// Fail closed when claiming is off, as the Wi-Fi claim does. A Sidewalk claim is always user-authenticated.
	if request.Resource != claimResource || claim.LoadActiveClaimVariant(ctx) != claim.VariantUserAuthenticated {
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Not found")), nil
	}
	if request.HTTPMethod != http.MethodPost {
		return utils.APIGwRespJSON(http.StatusMethodNotAllowed, utils.NewAPIStatus("Method not allowed")), nil
	}

	// The caller dimension is what bounds minting: a wireless device is minted against the caller's own claiming allowance, and two callers claiming one MAC get two node ids.
	rctx, callerID, status := claim.ResolveCaller(ctx, request)
	if status != 0 {
		return utils.APIGwRespJSON(status, utils.NewAPIStatus("Unauthorized")), nil
	}

	resp, err := claimDevice(rctx, callerID, request)
	if err != nil {
		rlog.Error(rctx).Err(err).Msg("Sidewalk claim failed")
		return utils.APIErrorRespJSON(err), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, resp), nil
}

// claimDevice assigns a node ID to a MAC address and mints the device's Sidewalk credentials against the deployment's device profile.
func claimDevice(rctx *rmngctx.RmngContext, callerID string, request events.APIGatewayProxyRequest) (*ClaimResponse, error) {
	var req ClaimRequest
	if err := rmngrequest.ExtractRequestStruct(request, &req); err != nil {
		return nil, rmerror.NewRMError(err, "invalid claim request").WithClientStatus(http.StatusBadRequest, "mac_addr is required")
	}
	key, err := claim.VariantUserAuthenticated.NewClaimKey(req.MacAddr, callerID)
	if err != nil {
		return nil, rmerror.NewRMError(err, "invalid mac_addr").WithClientStatus(http.StatusBadRequest, "mac_addr must be 12 or 16 hexadecimal characters")
	}
	rctx.EnrichLogger("mac_addr", key.MacAddr)

	m, err := newMinter(rctx)
	if err != nil {
		return nil, err
	}
	return m.claim(key)
}

// newMinter reads the deployment's Sidewalk settings.
func newMinter(rctx *rmngctx.RmngContext) (*minter, error) {
	parameter, fromNodeDestination, deployment := os.Getenv(deviceProfileParameterEnv), os.Getenv(fromNodeDestinationNameEnv), os.Getenv(deploymentTagEnv)
	locationDestination := os.Getenv(locationDestinationNameEnv)
	if parameter == "" || fromNodeDestination == "" || locationDestination == "" || deployment == "" {
		return nil, rmerror.NewRMError(nil, "the function's Sidewalk settings are not set").WithClientStatus(http.StatusServiceUnavailable, msgNotConfigured)
	}
	profileID, err := ssmutil.GetParameterTTLCached(rctx.Context, parameter)
	if ssmutil.IsParameterNotFound(err) || (err == nil && profileID == "") {
		return nil, rmerror.NewRMError(err, "no device profile in parameter "+parameter).WithClientStatus(http.StatusServiceUnavailable, msgNotConfigured)
	}
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to read parameter "+parameter).WithClientStatus(http.StatusServiceUnavailable, msgUnreadable)
	}
	return &minter{
		rctx:                rctx,
		profileID:           profileID,
		fromNodeDestination: fromNodeDestination,
		locationDestination: locationDestination,
		deployment:          deployment,
		wireless:            awscommon.GetIoTWirelessClient(),
	}, nil
}

// minter carries one claim's fixed inputs through the reservation, the device and its certificate.
type minter struct {
	rctx                *rmngctx.RmngContext
	key                 claim.ClaimKey
	nodeID              string                       // the caller's reserved node; empty until reserved
	details             *node_details_db.NodeDetails // the record retireOtherType judged; nil when there is none
	profileID           string
	fromNodeDestination string
	locationDestination string
	deployment          string
	wireless            awscommon.IoTWirelessClientInterface
	profiles            map[string]*iotwireless.GetDeviceProfileOutput // read and checked, by id
	ca                  issuing
}

// claim checks the deployment, reserves and types the node, then reuses the device the record names or mints one.
func (m *minter) claim(key claim.ClaimKey) (*ClaimResponse, error) {
	// Ahead of the reservation, so a misconfigured deployment changes nothing and spends none of the caller's quota.
	reads := []func() error{
		func() error { _, err := m.deviceProfile(); return err },
		m.loadIssuer,
	}
	if _, _, _, err := parallel.ProcessParallel(m.rctx.Context, reads, func(_ context.Context, read func() error) (struct{}, error) { return struct{}{}, read() }); err != nil {
		return nil, err
	}
	if err := m.reserve(key); err != nil {
		return nil, err
	}
	if err := m.readRecord(); err != nil {
		return nil, err
	}
	if err := m.retireOtherType(); err != nil {
		return nil, err
	}
	if err := m.typeNode(); err != nil {
		return nil, err
	}

	recorded := m.details.Alias(alias)
	if recorded == "" {
		return m.mint("")
	}
	resp, err := m.reuse(recorded)
	switch {
	case err == nil:
		return resp, nil
	case errors.Is(err, errDeviceGone):
		return m.mint(recorded)
	}
	return nil, err
}

// reserve gets or creates the caller's node id for the MAC, spending quota only on a new one.
func (m *minter) reserve(key claim.ClaimKey) error {
	nodeID, _, err := claim.ReserveNodeID(m.rctx, claim.VariantUserAuthenticated, key)
	var exceeded claim.QuotaExceededError
	if errors.As(err, &exceeded) {
		return rmerror.NewRMError(err, "no claiming allowance left").WithClientStatus(http.StatusForbidden, fmt.Sprintf("node quota reached (max %d)", exceeded.Max))
	}
	if err != nil {
		return rmerror.NewRMError(err, "failed to reserve node id")
	}
	m.key, m.nodeID = key, nodeID
	m.rctx.EnrichLogger("node_id", nodeID)
	if err := m.rctx.SetAllowMultiple([]string{utils.NodeGet.String(), utils.NodeUpdate.String(), utils.NodeEditGroups.String()}, nodeID); err != nil {
		return rmerror.NewRMError(err, "failed to grant node access")
	}
	return nil
}

// readRecord reads the node's record, and the device it names.
func (m *minter) readRecord() error {
	details, err := node.GetRecord(m.rctx, m.nodeID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to read node record")
	}
	m.details = details
	return nil
}

// retireOtherType retires the certificates of a node that is not yet a Sidewalk one before anything is typed, minted or attached, so association cannot verify a reflashed device's old key. A thing with no record counts: a Wi-Fi registration whose record write failed leaves one.
func (m *minter) retireOtherType() error {
	details := m.details
	if details.CloudTransport() == sidewalktransport.Name {
		return nil
	}
	// The refusal typeNode would make, made before the node's working identity is retired: another plugin's node, or one holding a role.
	if !transport.IsBuiltIn(details.CloudTransport()) || len(details.Roles()) > 0 {
		return rmerror.NewRMError(nil, "the node is a "+details.CloudTransport()+" node with roles "+strings.Join(details.Roles(), ",")).WithClientStatus(http.StatusForbidden, msgOtherPlugin)
	}
	if err := iotutil.DeactivateAttachedCertsExcept(m.rctx.Context, m.nodeID, ""); err != nil {
		return rmerror.NewRMError(err, "failed to deactivate the node's certificates")
	}
	return nil
}

// typeNode makes the record a Sidewalk node, in place for a Wi-Fi node of the same reservation. The write holds only while the record is as retireOtherType read it: a Wi-Fi claim landing in between would keep a certificate nothing retired.
func (m *minter) typeNode() error {
	if err := m.rctx.SetAllow(utils.NodeAdminAdd, m.nodeID); err != nil {
		return rmerror.NewRMError(err, "failed to grant the cloud transport write")
	}
	// Already a Sidewalk node: certify re-reads the cloud transport before it attaches, so a Wi-Fi move since the read still answers retry.
	if m.details.CloudTransport() == sidewalktransport.Name {
		return nil
	}
	if err := node.ClaimForPlugin(m.rctx, m.nodeID, sidewalktransport.Name, m.details); err != nil {
		return rmerror.NewRMError(err, "failed to type the node")
	}
	return nil
}

// reuse answers with an existing device and a new certificate for it, whichever profile it was minted against: its signature is already spent, and a profile switch must not re-mint every device on the old one.
func (m *minter) reuse(wirelessDeviceID string) (*ClaimResponse, error) {
	device, err := m.getDevice(wirelessDeviceID)
	if err != nil {
		return nil, err
	}
	if err := m.enablePositioning(device); err != nil {
		return nil, rmerror.NewRMError(err, "failed to turn on the reused device's positioning")
	}
	// The certificate goes on the thing, which may be gone since the mint.
	if err := m.registerNode(); err != nil {
		return nil, err
	}
	return m.respond(device)
}

// mint creates the node's device in place of previous ("" for none) and names it on the record before anything else can fail, so a retry reuses it rather than minting again.
func (m *minter) mint(previous string) (*ClaimResponse, error) {
	// The thing first, so a failure here spends no signature.
	if err := m.registerNode(); err != nil {
		return nil, err
	}
	// A concurrent claim may have named a device since this one read the record: reuse it rather than spend a signature.
	details, err := node.GetRecord(m.rctx, m.nodeID)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to re-read node record")
	}
	if current := details.Alias(alias); current != "" && current != previous {
		return m.reuseWinner(current)
	}
	created, err := m.wireless.CreateWirelessDevice(m.rctx.Context, &iotwireless.CreateWirelessDeviceInput{
		Type:               types.WirelessDeviceTypeSidewalk,
		Name:               aws.String(m.nodeID),
		DestinationName:    aws.String(m.fromNodeDestination),
		Positioning:        types.PositioningConfigStatusEnabled,
		Sidewalk:           &types.SidewalkCreateWirelessDevice{DeviceProfileId: aws.String(m.profileID), Positioning: m.positioning()},
		ClientRequestToken: aws.String(uuid.NewString()),
		Tags: []types.Tag{
			{Key: aws.String(managedByTag), Value: aws.String(managedByValue)},
			{Key: aws.String(nodeIDTag), Value: aws.String(m.nodeID)},
			{Key: aws.String(deploymentTagKey), Value: aws.String(m.deployment)},
		},
	})
	if err != nil {
		if isNotFound(err) {
			return nil, rmerror.NewRMError(err, "from-node destination "+m.fromNodeDestination+", location destination "+m.locationDestination+" or device profile "+m.profileID+" not found").WithClientStatus(http.StatusServiceUnavailable, msgNotConfigured)
		}
		return nil, wirelessError(err, "failed to create wireless device")
	}
	minted := aws.ToString(created.Id)

	recorded, err := node.RecordAlias(m.rctx, m.nodeID, alias, previous, minted)
	if err != nil {
		m.discardUnnamed(minted)
		return nil, rmerror.NewRMError(err, "failed to record wireless device "+minted)
	}
	if recorded != minted {
		// Another claim recorded its device first, and the node keeps one device.
		m.discardSurplus(minted)
		return m.reuseWinner(recorded)
	}

	device, err := m.getDevice(minted)
	if errors.Is(err, errDeviceGone) {
		return nil, rmerror.NewRMError(err, "IoT Wireless does not list the device it just created").WithClientStatus(http.StatusBadGateway, msgMintFailed)
	}
	if err != nil {
		return nil, err
	}
	return m.respond(device)
}

// positioning sends the positions AWS resolves to the location destination, apart from the frames.
func (m *minter) positioning() *types.SidewalkPositioning {
	return &types.SidewalkPositioning{DestinationName: aws.String(m.locationDestination)}
}

// enablePositioning turns on AWS positioning for a reused device minted without it, or points it at the location destination; a failure fails the claim, so a retry finishes it.
func (m *minter) enablePositioning(device *iotwireless.GetWirelessDeviceOutput) error {
	if device.Positioning == types.PositioningConfigStatusEnabled && device.Sidewalk != nil && device.Sidewalk.Positioning != nil &&
		aws.ToString(device.Sidewalk.Positioning.DestinationName) == m.locationDestination {
		return nil
	}
	_, err := m.wireless.UpdateWirelessDevice(m.rctx.Context, &iotwireless.UpdateWirelessDeviceInput{
		Id:          device.Id,
		Positioning: types.PositioningConfigStatusEnabled,
		Sidewalk:    &types.SidewalkUpdateWirelessDevice{Positioning: m.positioning()},
	})
	if isNotFound(err) {
		return rmerror.NewRMError(err, "location destination "+m.locationDestination+" not found").WithClientStatus(http.StatusServiceUnavailable, msgNotConfigured)
	}
	if err != nil {
		return wirelessError(err, "failed to turn on positioning")
	}
	return nil
}

// reuseWinner answers with the device another claim named first; one AWS no longer has is a retry.
func (m *minter) reuseWinner(recorded string) (*ClaimResponse, error) {
	resp, err := m.reuse(recorded)
	if errors.Is(err, errDeviceGone) {
		return nil, rmerror.NewRMError(err, "the device another claim recorded is unusable").WithClientStatus(http.StatusServiceUnavailable, msgRetry)
	}
	return resp, err
}

// discardUnnamed deletes minted after a failed record write unless the record names it, since a write can land before its error comes back; an unreadable record keeps the device, as deleting a named device would cost a re-mint.
func (m *minter) discardUnnamed(minted string) {
	details, err := node.GetRecord(m.rctx, m.nodeID)
	if err != nil {
		rlog.Warn(m.rctx).Err(err).Str("wireless_device_id", minted).Msg("Record unreadable after a failed write; the minted Sidewalk device is kept")
		return
	}
	if details.Alias(alias) == minted {
		return
	}
	m.discardSurplus(minted)
}

// discardSurplus deletes minted, which no record names, so its device-profile signature was spent for nothing. It logs at Error, the level deployments keep, as these lines are the alarm signals (docs/en/specs/sidewalk.md section 14).
func (m *minter) discardSurplus(minted string) {
	if err := m.discard(minted); err != nil {
		rlog.Error(m.rctx).Err(err).Str("wireless_device_id", minted).Msg("A minted Sidewalk device names no node and is leaked")
		return
	}
	rlog.Error(m.rctx).Str("wireless_device_id", minted).Msg("Deleted a minted Sidewalk device no record names")
}

// discard deletes a device this claim minted; one already gone counts as deleted.
func (m *minter) discard(wirelessDeviceID string) error {
	_, err := m.wireless.DeleteWirelessDevice(m.rctx.Context, &iotwireless.DeleteWirelessDeviceInput{
		Id: aws.String(wirelessDeviceID),
	})
	if err != nil && !isNotFound(err) {
		return rmerror.NewRMError(err, "failed to delete wireless device "+wirelessDeviceID)
	}
	return nil
}

// respond packs device against the profile it was minted against, whose key and APID it joins with, and certifies its key.
func (m *minter) respond(device *iotwireless.GetWirelessDeviceOutput) (*ClaimResponse, error) {
	// Every answer repeats it, so a claim retried after a failed row write still leaves the row naming the device.
	if err := group.SetNodeAlias(m.rctx, m.nodeID, sidewalktransport.Name, aws.ToString(device.Id)); err != nil {
		return nil, rmerror.NewRMError(err, "failed to copy the wireless device to the node's group row")
	}
	profileID := m.profileID
	if device.Sidewalk != nil && aws.ToString(device.Sidewalk.DeviceProfileId) != "" {
		profileID = aws.ToString(device.Sidewalk.DeviceProfileId)
	}
	profile, err := m.profileByID(profileID)
	if err != nil {
		return nil, err
	}
	resp, err := m.pack(device, profile)
	if err != nil {
		return nil, err
	}
	pub, err := mfg.DevicePublicKey(device)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to read the device's P-256 key").WithClientStatus(http.StatusBadGateway, msgMintFailed)
	}
	if err := m.certify(pub, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func (m *minter) pack(device *iotwireless.GetWirelessDeviceOutput, profile *iotwireless.GetDeviceProfileOutput) (*ClaimResponse, error) {
	binary, err := mfg.Pack(device, profile)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to pack the MFG binary").WithClientStatus(http.StatusBadGateway, msgMintFailed)
	}
	return &ClaimResponse{
		NodeID:       m.nodeID,
		MfgBinaryB64: base64.StdEncoding.EncodeToString(binary),
	}, nil
}

// registerNode creates the node's thing, which may survive from an earlier attempt.
func (m *minter) registerNode() error {
	if err := iotutil.CreateThing(m.rctx.Context, m.nodeID); err != nil && !iotutil.IsAlreadyExists(err) {
		return rmerror.NewRMError(err, "failed to create the node's thing")
	}
	return nil
}

// deviceProfile is the deployment's profile, read and checked before anything changes, so a profile mfg.Pack cannot use fails before a signature is spent.
func (m *minter) deviceProfile() (*iotwireless.GetDeviceProfileOutput, error) {
	profile, err := m.profileByID(m.profileID)
	if errors.Is(err, errDeviceGone) {
		return nil, rmerror.NewRMError(nil, "sidewalk device profile "+m.profileID+" not found").WithClientStatus(http.StatusServiceUnavailable, msgNotConfigured)
	}
	return profile, err
}

// profileByID reads and checks a device profile once per claim. A profile AWS no longer has is errDeviceGone: a device minted against it cannot be packed, so it is minted again; a failed read is never a reason to mint.
func (m *minter) profileByID(id string) (*iotwireless.GetDeviceProfileOutput, error) {
	if profile, ok := m.profiles[id]; ok {
		return profile, nil
	}
	profile, err := m.wireless.GetDeviceProfile(m.rctx.Context, &iotwireless.GetDeviceProfileInput{Id: aws.String(id)})
	if isNotFound(err) {
		return nil, errDeviceGone
	}
	if err != nil {
		return nil, wirelessError(err, "failed to read sidewalk device profile "+id)
	}
	if err := mfg.CheckProfile(profile); err != nil {
		return nil, rmerror.NewRMError(err, "invalid sidewalk device profile "+id).WithClientStatus(http.StatusServiceUnavailable, msgNotConfigured)
	}
	if m.profiles == nil {
		m.profiles = map[string]*iotwireless.GetDeviceProfileOutput{}
	}
	m.profiles[id] = profile
	return profile, nil
}

// getDevice reads a wireless device; one AWS no longer has is errDeviceGone.
func (m *minter) getDevice(wirelessDeviceID string) (*iotwireless.GetWirelessDeviceOutput, error) {
	device, err := m.wireless.GetWirelessDevice(m.rctx.Context, &iotwireless.GetWirelessDeviceInput{
		Identifier:     aws.String(wirelessDeviceID),
		IdentifierType: types.WirelessDeviceIdTypeWirelessDeviceId,
	})
	if isNotFound(err) {
		return nil, errDeviceGone
	}
	if err != nil {
		return nil, wirelessError(err, "failed to read wireless device "+wirelessDeviceID)
	}
	return device, nil
}

func isNotFound(err error) bool {
	var notFound *types.ResourceNotFoundException
	return errors.As(err, &notFound)
}

// wirelessError answers 429 when IoT Wireless throttles, so the caller backs off, and 502 for any other failure of it.
func wirelessError(err error, message string) error {
	var throttled *types.ThrottlingException
	if errors.As(err, &throttled) {
		return rmerror.NewRMError(err, message).WithClientStatus(http.StatusTooManyRequests, msgThrottled)
	}
	return rmerror.NewRMError(err, message).WithClientStatus(http.StatusBadGateway, msgMintFailed)
}

func main() {
	lambda.Start(handleRequest)
}
