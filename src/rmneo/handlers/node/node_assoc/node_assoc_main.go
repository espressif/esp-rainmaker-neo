// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	crand "crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/hooks"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"

	"github.com/espressif/esp-rainmaker-neo/src/utils/ids"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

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

func handleRequest(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	if request.HTTPMethod != "POST" {
		return utils.APIGwRespJSON(http.StatusMethodNotAllowed, utils.NewAPIStatus("Method not allowed")), nil
	}

	switch request.Resource {
	case "/v1/groups/{groupId}/node-assoc-requests":
		return handleInitiate(ctx, request)

	case "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify":
		return handleVerify(ctx, request)

	case "/v1/groups/{groupId}/node-assoc-requests/{requestId}/confirm":
		return handleConfirm(ctx, request)

	default:
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Not found")), nil
	}
}

func handleInitiate(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	rmngCtx := principal.FromAPIRequest(ctx, request)

	requestID := ids.GenerateRequestId()
	userID := rmngCtx.GetAccessor().(*user.User).UserID
	groupID := request.PathParameters["groupId"]
	if groupID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing groupId")), nil
	}

	// Load the group to check its transports
	loadedGroup, err := group.GetGroupByID(rmngCtx, groupID)
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Group not found")), nil
	}

	// Check if this is a Matter-capable group
	isMatterGroup := group.ContainsMatterCapability(loadedGroup.Capabilities)

	// For Matter groups, challenge must be 32 bytes (64 hex chars) to serve as CSR nonce
	// For non-Matter groups, use standard alphanumeric challenge
	var challenge string
	if isMatterGroup {
		challenge, err = group.GenerateMatterChallenge()
		if err != nil {
			rlog.Error(rmngCtx).Err(err).Send()
			return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to generate challenge")), nil
		}
	} else {
		challenge = ids.GenerateChallenge()
	}

	err = node.CreateAssocRequest(rmngCtx, requestID, challenge, userID, groupID, isMatterGroup)
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to store data")), nil
	}

	responseBody := struct {
		RequestID string `json:"request_id"`
		Challenge string `json:"challenge"`
	}{
		RequestID: requestID,
		Challenge: challenge,
	}

	return utils.APIGwRespJSON(http.StatusCreated, responseBody), nil
}

func handleVerify(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	rmngCtx := principal.FromAPIRequest(ctx, request)
	requestID := request.PathParameters["requestId"]
	pathGroupID := request.PathParameters["groupId"]
	if requestID == "" || pathGroupID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing requestId or groupId")), nil
	}

	// Parse request body
	// Either challenge_response OR nocsr_elements must be provided (mutually exclusive)
	var requestBody struct {
		ChallengeResponse    string `json:"challenge_response,omitempty"`
		NodeID               string `json:"node_id,omitempty"`
		NOCSRElements        string `json:"nocsr_elements,omitempty"`
		AttestationChallenge string `json:"attestation_challenge,omitempty"`
		AttestationSignature string `json:"attestation_signature,omitempty"`
	}
	err := rmngrequest.ExtractRequestStruct(request, &requestBody)
	if err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}

	// Mutual exclusivity check: exactly one of challenge_response or nocsr_elements must be provided
	if requestBody.ChallengeResponse != "" && requestBody.NOCSRElements != "" {
		return utils.APIGwRespJSON(http.StatusBadRequest,
			utils.NewAPIStatus("challenge_response and nocsr_elements are mutually exclusive")), nil
	}
	if requestBody.ChallengeResponse == "" && requestBody.NOCSRElements == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest,
			utils.NewAPIStatus("Either challenge_response or nocsr_elements is required")), nil
	}

	storedEntry, errResp := loadAssocRequest(rmngCtx, requestID, pathGroupID)
	if errResp != nil {
		return *errResp, nil
	}

	// Verify must consume a pending request exactly once: the Matter branch below leaves the row in place for confirm, so without this a single initiate would mint NOCs for unlimited CSRs.
	if err := node.CheckAssocRequestForVerify(storedEntry); err != nil {
		rlog.Warn(rmngCtx).Err(err).Str("request_id", requestID).Msg("rejecting association request")
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Association request is expired or already used")), nil
	}

	challenge := storedEntry.Challenge
	isMatterGroup := storedEntry.IsMatterGroup

	// Branch based on authentication method
	if requestBody.NOCSRElements != "" {
		// NOCSRElements flow: Matter attestation verification
		// This flow is only valid for Matter groups
		if !isMatterGroup {
			return utils.APIGwRespJSON(http.StatusBadRequest,
				utils.NewAPIStatus("nocsr_elements is only valid for Matter-capable groups")), nil
		}

		// Validate that attestation fields are provided
		if requestBody.AttestationChallenge == "" || requestBody.AttestationSignature == "" {
			return utils.APIGwRespJSON(http.StatusBadRequest,
				utils.NewAPIStatus("When nocsr_elements is provided, attestation_challenge and attestation_signature are required")), nil
		}

		// Decode hex inputs
		nocsrElements, err := hex.DecodeString(requestBody.NOCSRElements)
		if err != nil {
			return utils.APIGwRespJSON(http.StatusBadRequest,
				utils.NewAPIStatus("Invalid nocsr_elements hex encoding")), nil
		}

		// Parse NOCSRElements to validate CSRNonce matches the stored challenge
		nocsrFields, err := group.ParseNOCSRElements(nocsrElements)
		if err != nil {
			return utils.APIGwRespJSON(http.StatusBadRequest,
				utils.NewAPIStatus("Invalid nocsr_elements TLV structure")), nil
		}

		// Convert stored challenge (hex string) to bytes and compare with CSRNonce
		expectedNonce, err := hex.DecodeString(challenge)
		if err != nil {
			rlog.Error(rmngCtx).Err(err).Msg("Failed to decode stored challenge")
			return utils.APIGwRespJSON(http.StatusInternalServerError,
				utils.NewAPIStatus("Internal error validating challenge")), nil
		}

		if !bytes.Equal(nocsrFields.CSRNonce, expectedNonce) {
			rlog.Debug(rmngCtx).
				Str("expectedNonce", hex.EncodeToString(expectedNonce)).
				Str("receivedNonce", hex.EncodeToString(nocsrFields.CSRNonce)).
				Msg("CSRNonce mismatch")
			return utils.APIGwRespJSON(http.StatusBadRequest,
				utils.NewAPIStatus("CSRNonce does not match the challenge from initiate")), nil
		}

		attestationChallenge, err := hex.DecodeString(requestBody.AttestationChallenge)
		if err != nil {
			return utils.APIGwRespJSON(http.StatusBadRequest,
				utils.NewAPIStatus("Invalid attestation_challenge hex encoding")), nil
		}

		attestationSignature, err := hex.DecodeString(requestBody.AttestationSignature)
		if err != nil {
			return utils.APIGwRespJSON(http.StatusBadRequest,
				utils.NewAPIStatus("Invalid attestation_signature hex encoding")), nil
		}

		// Verify attestation signature
		attestationInput := &MatterAttestationInput{
			NOCSRElements:        nocsrElements,
			AttestationChallenge: attestationChallenge,
			AttestationSignature: attestationSignature,
		}

		attestationResult, err := verifyMatterAttestation(ctx, attestationInput)
		if err != nil {
			rlog.Error(rmngCtx).Err(err).Msg("Attestation verification failed")
			return utils.APIGwRespJSON(http.StatusUnauthorized,
				utils.NewAPIStatus("Attestation signature verification failed")), nil
		}

		// Determine node_id: use extracted from vendor_reserved1, or generate random for pure Matter nodes
		nodeID := attestationResult.NodeID
		if attestationResult.UseGeneratedID {
			// Generate a random 8-byte (64-bit) hex string that can be directly used as a Matter Node ID
			randBytes := make([]byte, 8)
			if _, err := crand.Read(randBytes); err != nil {
				rlog.Error(rmngCtx).Err(err).Msg("Failed to generate random node ID")
				return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to generate node ID")), nil
			}
			nodeID = strings.ToUpper(hex.EncodeToString(randBytes))
			rlog.Debug(rmngCtx).Str("generatedNodeID", nodeID).Msg("Generated random node_id for pure Matter node")
		}

		// Convert extracted DER CSR to PEM format
		csrPEM := "-----BEGIN CERTIFICATE REQUEST-----\n" +
			base64Encode(attestationResult.CSR) +
			"\n-----END CERTIFICATE REQUEST-----"

		rlog.Debug(rmngCtx).Msg("Successfully extracted CSR from NOCSRElements and verified attestation")

		// Process Matter verification with the CSR
		return handleMatterVerifyWithCSR(ctx, rmngCtx, requestID, nodeID, csrPEM, storedEntry.GroupID)
	}

	// challenge_response flow: traditional signature verification
	// Require node_id when using challenge_response
	if requestBody.NodeID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest,
			utils.NewAPIStatus("node_id is required when using challenge_response")), nil
	}

	// Create a new Node object
	n := node.NewNode(requestBody.NodeID)

	// Fetch certificates for the node
	err = n.LoadCertificates(ctx)
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to fetch certificates for thing")), nil
	}

	// Compute the SHA256 hash of the challenge and verify signature
	challengeHash := sha256.Sum256([]byte(challenge))
	signature, err := hex.DecodeString(requestBody.ChallengeResponse)
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid challenge response format")), nil
	}

	verifying, err := n.VerifySignature(challengeHash[:], signature)
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		burnAssocRequest(rmngCtx, requestID)
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Invalid challenge response")), nil
	}

	// For both Matter and non-Matter groups using challenge_response:
	// The node is verified and added to the group directly (no NOC generation).
	// A challenge_response node is on its own session unless the certificate that verified names its plugin.
	pluginName, err := node.TransportFromCertificate(verifying)
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		if errors.Is(err, node.ErrInvalidTransportAttribute) {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("The node's certificate is invalid")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to look up node")), nil
	}
	nodeTransports := group_node_db.MQTTNode
	if pluginName != "" {
		nodeTransports = group_node_db.PluginNode(pluginName, false)
	}
	err = confirmNodeAssociation(rmngCtx, requestID, requestBody.NodeID, storedEntry.GroupID, nodeTransports,
		hooks.Association{GroupID: storedEntry.GroupID, UserID: storedEntry.UserID, Challenge: storedEntry.Challenge})
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return confirmFailureResponse(err), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, utils.NewAPIStatus("success")), nil
}

// loadAssocRequest fetches the request and rejects one owned by another user or group. A non-nil response is the rejection to return.
func loadAssocRequest(rmngCtx *rmngctx.RmngContext, requestID, pathGroupID string) (*node.AssocRequest, *events.APIGatewayProxyResponse) {
	reject := func(status int, msg string) (*node.AssocRequest, *events.APIGatewayProxyResponse) {
		resp := utils.APIGwRespJSON(status, utils.NewAPIStatus(msg))
		return nil, &resp
	}

	storedEntry, err := node.GetAssocRequest(rmngCtx, requestID)
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return reject(http.StatusInternalServerError, "Failed to fetch association request")
	}
	if storedEntry == nil {
		return reject(http.StatusBadRequest, "Invalid request ID")
	}
	if rmngCtx.GetAccessor().(*user.User).UserID != storedEntry.UserID {
		return reject(http.StatusUnauthorized, "User ID mismatch")
	}
	if pathGroupID != storedEntry.GroupID {
		return reject(http.StatusBadRequest, "Group ID mismatch")
	}
	return storedEntry, nil
}

// errHookNotTold keeps the request, so repeating it places the node and invokes the node-associated hook again.
var errHookNotTold = errors.New("the node's node-associated hook was not invoked")

// confirmFailureResponse maps a caller who may not add nodes to the group (non-member or secondary access) to 403, a plugin that could not be told to 503 with the request kept, a failure that set its own client status, such as a refused plugin claim, to that status, and anything else to 500.
func confirmFailureResponse(err error) events.APIGatewayProxyResponse {
	switch {
	case errors.Is(err, group.ErrGroupAccessDenied) || errors.Is(err, group.ErrNodeAddForbidden):
		return utils.APIGwRespJSON(http.StatusForbidden, utils.NewAPIStatus("Insufficient permissions for this group"))
	case errors.Is(err, errHookNotTold):
		return utils.APIGwRespJSON(http.StatusServiceUnavailable, utils.NewAPIStatus("The node is in the group but its plugin transport could not be told; repeat the request"))
	}
	var rmErr *rmerror.RMError
	if errors.As(err, &rmErr) {
		if status, _ := rmErr.ClientError(); status != http.StatusInternalServerError {
			return utils.APIErrorRespJSON(err)
		}
	}
	return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to confirm node association"))
}

// burnAssocRequest deletes the request so its challenge cannot be replayed. A failed delete leaves the challenge reusable, so it is surfaced as a warning rather than swallowed.
func burnAssocRequest(rmngCtx *rmngctx.RmngContext, requestID string) {
	if err := node.DeleteAssocRequest(rmngCtx, requestID); err != nil {
		rlog.Warn(rmngCtx).Err(err).Str("request_id", requestID).Msg("failed to burn assoc request")
	}
}

// MatterAttestationInput contains the input parameters for Matter CSR attestation verification
type MatterAttestationInput struct {
	NOCSRElements        []byte
	AttestationChallenge []byte
	AttestationSignature []byte // Raw r||s format (64 bytes)
}

// MatterAttestationResult contains the result of Matter CSR attestation verification
type MatterAttestationResult struct {
	CSR            []byte // Extracted from NOCSRElements for NOC generation
	NodeID         string // Extracted from vendor_reserved1 (if present)
	UseGeneratedID bool   // true if random node_id should be generated (pure Matter node)
}

// verifyMatterAttestation verifies Matter CSR attestation signature.
// If vendor_reserved1 contains a nodeID and that node has registered certificates,
// the signature is verified against those certificates. Otherwise, verification is skipped
// (pure Matter node flow).
func verifyMatterAttestation(ctx context.Context, input *MatterAttestationInput) (*MatterAttestationResult, error) {
	// 1. Parse NOCSRElements to get CSR and vendor_reserved1
	fields, err := group.ParseNOCSRElements(input.NOCSRElements)
	if err != nil {
		return nil, fmt.Errorf("failed to parse NOCSRElements: %w", err)
	}

	result := &MatterAttestationResult{
		CSR: fields.CSR, // Always extract CSR for NOC generation
	}

	// 2. If no vendor_reserved1, treat as pure Matter node (generate random ID)
	if len(fields.VendorReserved1) == 0 {
		rlog.Debug(ctx).Msg("No vendor_reserved1 in NOCSRElements, treating as pure Matter node")
		result.UseGeneratedID = true
		return result, nil
	}

	// 3. Extract nodeID from vendor_reserved1
	result.NodeID = string(fields.VendorReserved1)
	rlog.Debug(ctx).Str("nodeID", result.NodeID).Msg("Extracted nodeID from vendor_reserved1")

	// 4. Load certificates for this nodeID (thingName)
	n := node.NewNode(result.NodeID)
	err = n.LoadCertificates(ctx)
	if err != nil {
		rlog.Debug(ctx).Err(err).Msg("Failed to load certificates, treating as pure Matter node")
		result.UseGeneratedID = true
		return result, nil // Treat as pure Matter node
	}

	if len(n.Certificates) == 0 {
		rlog.Debug(ctx).Msg("No certificates found for node, treating as pure Matter node")
		result.UseGeneratedID = true
		return result, nil // Treat as pure Matter node
	}

	// 5. Build TBS (to-be-signed) and compute hash
	// TBS = NOCSRElements || AttestationChallenge
	tbs := append(input.NOCSRElements, input.AttestationChallenge...)
	hash := sha256.Sum256(tbs)

	// 6. Convert raw signature to DER
	derSig, err := group.ConvertRawSignatureToDER(input.AttestationSignature)
	if err != nil {
		return nil, fmt.Errorf("failed to convert signature to DER: %w", err)
	}

	// 7. Verify with any registered certificate
	verified := false
	for _, cert := range n.Certificates {
		if cert.CertificatePem == nil {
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

		pubKey, ok := parsedCert.PublicKey.(*ecdsa.PublicKey)
		if !ok {
			continue // Skip non-ECDSA certificates
		}

		if ecdsa.VerifyASN1(pubKey, hash[:], derSig) {
			verified = true
			break
		}
	}

	if !verified {
		return nil, fmt.Errorf("attestation signature verification failed: no matching certificate found")
	}

	rlog.Debug(ctx).Str("nodeID", result.NodeID).Msg("Attestation signature verified successfully")
	return result, nil
}

// handleMatterVerifyWithCSR handles the Matter verification flow with a PEM-encoded CSR.
// This is a helper function that generates the NOC and updates the request status.
func handleMatterVerifyWithCSR(ctx context.Context, rmngCtx *rmngctx.RmngContext,
	requestID, nodeID, csrPEM, groupID string) (events.APIGatewayProxyResponse, error) {

	// Load first: this both rejects sub-group-level access and populates the caller's
	// permissions, which is what makes IsAuthorized below meaningful.
	matterGroup, err := group.LoadMatterGroupFromGrpID(rmngCtx, groupID)
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		if errors.Is(err, group.ErrGroupAccessDenied) {
			return utils.APIGwRespJSON(http.StatusForbidden, utils.NewAPIStatus("Insufficient permissions for this group")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to load Matter group")), nil
	}

	// A device NOC puts a new identity into the group's Matter fabric, so it needs the same
	// permission as adding a node. Confirm enforces this via AddNode, but the NOC is issued
	// here, at verify, so it must be gated here too.
	if err := rmngCtx.IsAuthorized(utils.GroupEditNodes, groupID); err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusForbidden, utils.NewAPIStatus("Insufficient permissions for this group")), nil
	}

	// Generate Device NOC
	nocResult, err := matterGroup.GenerateDeviceNOC(csrPEM, nodeID)
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to generate device NOC")), nil
	}

	// Update the assoc request status to "verified" (don't delete yet, wait for confirm)
	err = node.MarkAssocRequestVerified(rmngCtx, requestID, nodeID, nocResult.MatterNodeID)
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to update request status")), nil
	}

	// Return NOC and Matter Node ID in response
	responseBody := struct {
		Message      string `json:"message"`
		NOC          string `json:"noc"`
		MatterNodeID string `json:"matter_node_id"`
		NodeID       string `json:"node_id"`
	}{
		Message:      "success",
		NOC:          nocResult.NOC,
		MatterNodeID: nocResult.MatterNodeID,
		NodeID:       nodeID,
	}

	return utils.APIGwRespJSON(http.StatusOK, responseBody), nil
}

// base64Encode encodes bytes to base64 string with line breaks every 64 characters
func base64Encode(data []byte) string {
	encoded := make([]byte, base64.StdEncoding.EncodedLen(len(data)))
	base64.StdEncoding.Encode(encoded, data)

	// Insert line breaks every 64 characters for PEM format
	var result strings.Builder
	for i := 0; i < len(encoded); i += 64 {
		end := i + 64
		if end > len(encoded) {
			end = len(encoded)
		}
		result.Write(encoded[i:end])
		if end < len(encoded) {
			result.WriteByte('\n')
		}
	}
	return result.String()
}

func confirmNodeAssociation(rmngCtx *rmngctx.RmngContext, requestID, nodeID, groupID string, nodeTransports group_node_db.NodeTransports, assoc hooks.Association) error {
	// A node typed here, pure Matter or on a plugin transport, is typed on its record before the request is burned, so a failed write is retried with the same request.
	alias, err := node.RecordCloudTransport(rmngCtx, nodeID, nodeTransports)
	if err != nil {
		return err
	}
	nodeTransports.Alias = alias

	// Since the node is verified and confirmed, this user has full access to the node
	err = rmngCtx.SetAllow(utils.NodeAll, nodeID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to set allow")
	}

	// Add node to group with its transports in the same write.
	err = node.ShadowNodeAddToGroup(rmngCtx, nodeID, groupID, nodeTransports)
	if err != nil {
		// A refused add still uses up the request.
		burnAssocRequest(rmngCtx, requestID)
		return rmerror.NewRMError(err, "failed to add node to group")
	}

	// The node's plugin is told so it can pair. The request is burned only after, so a failed invoke fails the confirm and the same request confirms again: both the row write and the hook are idempotent.
	if err := hooks.OnNodeAssociated(rmngCtx, hooks.Node{NodeID: nodeID, CloudTransport: nodeTransports.CloudTransport}, assoc); err != nil {
		return rmerror.NewRMError(errors.Join(errHookNotTold, err), "failed to tell the node's plugin about the association")
	}

	if err := node.DeleteAssocRequest(rmngCtx, requestID); err != nil {
		return rmerror.NewRMError(err, "failed to delete assoc request")
	}
	return nil
}

type ConfirmRequestBody struct {
	// CloudTransport names the plugin transport that reaches the node; empty for a node on its own session or none.
	CloudTransport string `json:"cloud_transport,omitempty"`
}

var (
	// ErrUnknownCloudTransport: cloud_transport names no plugin transport deployed here.
	ErrUnknownCloudTransport = errors.New("cloud_transport is not available on this deployment")
)

// confirmTransport accepts a plugin name only once its node-associated hook is deployed, as core does not link an add-on's plugin: "custom" -> "custom" once rmng-custom-node-associated-hook exists, "light" -> ErrUnknownCloudTransport.
func confirmTransport(ctx *rmngctx.RmngContext, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	if name == transport.TransportMatter || !transport.IsPluginName(name) {
		return "", ErrUnknownCloudTransport
	}
	deployed, err := hooks.NodeAssociatedDeployed(ctx, name)
	if err != nil {
		return "", err
	}
	if !deployed {
		return "", ErrUnknownCloudTransport
	}
	return name, nil
}

// handleConfirm handles the final confirmation step for Matter groups
// This is called after the device has received and installed the NOC
func handleConfirm(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	rmngCtx := principal.FromAPIRequest(ctx, request)

	requestID := request.PathParameters["requestId"]
	pathGroupID := request.PathParameters["groupId"]
	if requestID == "" || pathGroupID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Missing requestId or groupId")), nil
	}

	storedEntry, errResp := loadAssocRequest(rmngCtx, requestID, pathGroupID)
	if errResp != nil {
		return *errResp, nil
	}

	if err := node.CheckAssocRequestForConfirm(storedEntry); err != nil {
		rlog.Warn(rmngCtx).Err(err).Str("request_id", requestID).Msg("rejecting association request")
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Request not in verified status")), nil
	}

	// Get node ID from stored data
	if storedEntry.NodeID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Node ID not found in request")), nil
	}

	var requestBody ConfirmRequestBody
	if request.Body != "" {
		if err := json.Unmarshal([]byte(request.Body), &requestBody); err != nil {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
		}
	}

	// This path always issued a device NOC, so the node is a Matter (fabric) node. A pure
	// Matter node was stored under its generated Matter node id (node_id == matter_node_id)
	// and has no session of its own; a registered RainMaker device that joined the fabric
	// keeps its thing-name node_id and its own session.
	nodeTransports := group_node_db.PureMatterNode
	if storedEntry.MatterNodeID != "" && storedEntry.NodeID != storedEntry.MatterNodeID {
		nodeTransports = group_node_db.MQTTMatterNode
	}
	// A device with no RainMaker certificate can be typed only here, by its plugin's name.
	transportName, err := confirmTransport(rmngCtx, requestBody.CloudTransport)
	if errors.Is(err, ErrUnknownCloudTransport) {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus(err.Error())), nil
	}
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Msg("Failed to check the node's plugin transport")
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to confirm node association")), nil
	}
	if transportName != "" {
		nodeTransports = group_node_db.PluginNode(transportName, true)
	}

	// Confirm the node association
	err = confirmNodeAssociation(rmngCtx, requestID, storedEntry.NodeID, storedEntry.GroupID, nodeTransports,
		hooks.Association{GroupID: storedEntry.GroupID, UserID: storedEntry.UserID, Challenge: storedEntry.Challenge, MatterNodeID: storedEntry.MatterNodeID})
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Msg("Failed to confirm node association")
		return confirmFailureResponse(err), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, utils.NewAPIStatus("success")), nil
}

func main() {
	lambda.Start(handleRequest)
}
