// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

/*
Claim handler lambda: POST /v1/claim/initiate and POST /v1/claim/verify.

A single Lambda backs both claim routes and dispatches on the API Gateway
resource path — the one-handler-per-subsystem shape the rest of the codebase
uses (e.g. the admin-files handler serving several routes from one function).
Keeping initiate and verify in one Lambda avoids a second function, role, log
group and set of permissions in CloudFormation for what is one small subsystem.

initiate mints the node ID before any certificate exists, so certificate
identity is server-determined: verify reads the node ID from the reservation and
never from anything the caller submits.

See docs/en/specs/assisted-claiming.md.
*/
package main

import (
	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"

	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

	"github.com/espressif/esp-rainmaker-neo/src/claim"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_id_reservation_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/certissuer"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngrequest"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
)

const (
	claimInitiateResource = "/v1/claim/initiate"
	claimVerifyResource   = "/v1/claim/verify"
)

// handleRequest fails closed until a claiming variant is configured, then routes on the resource template and method.
func handleRequest(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	// The routes exist once the claim group is deployed, but claiming stays off until an admin sets a variant.
	variant := claim.LoadActiveClaimVariant(ctx)
	if !variant.IsValid() {
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Not found")), nil
	}

	switch request.Resource {
	case claimInitiateResource:
		if request.HTTPMethod == http.MethodPost {
			return handleClaimInitiate(ctx, request, variant)
		}
	case claimVerifyResource:
		if request.HTTPMethod == http.MethodPost {
			return handleClaimVerify(ctx, request, variant)
		}
	default:
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Not found")), nil
	}

	return utils.APIGwRespJSON(http.StatusMethodNotAllowed, utils.NewAPIStatus("Method not allowed")), nil
}

// ----------------------------------------------------------------------------
// initiate — assign a node ID to a device MAC address.
// ----------------------------------------------------------------------------

// ClaimInitiateRequest is the request body.
type ClaimInitiateRequest struct {
	MacAddr string `json:"mac_addr" validate:"required"`
}

// ClaimInitiateResponse carries only the server-generated node ID. The
// request's mac_addr is deliberately not echoed (Req 2.8).
type ClaimInitiateResponse struct {
	NodeID string `json:"node_id"`
}

// handleClaimInitiate assigns a node ID to the caller's device. Internal errors are logged here and never reach the client.
func handleClaimInitiate(ctx context.Context, request events.APIGatewayProxyRequest, variant claim.Variant) (events.APIGatewayProxyResponse, error) {
	rctx, callerID, status := claim.ResolveCaller(ctx, request, variant)
	if status != 0 {
		return utils.APIGwRespJSON(status, utils.NewAPIStatus("Unauthorized")), nil
	}

	var req ClaimInitiateRequest
	if err := rmngrequest.ExtractRequestStruct(request, &req); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("mac_addr is required")), nil
	}

	claimKey, err := claim.NewClaimKey(variant, req.MacAddr, callerID)
	if err != nil {
		if errors.Is(err, claim.ErrUnknownVariant) {
			// A variant the binary does not understand is a misconfigured
			// deployment, not a bad request.
			rlog.Error(ctx).Err(err).Send()
			return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Claiming is misconfigured")), nil
		}
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus(rmerror.TopMessage(err))), nil
	}

	nodeID, created, err := claim.Reserve(rctx, variant, claimKey)
	if err != nil {
		if errors.Is(err, claim.ErrQuotaExceeded) {
			max, _ := claim.Quota(ctx, variant)
			return utils.APIGwRespJSON(http.StatusForbidden, utils.NewAPIStatus(fmt.Sprintf("node quota reached (max %d)", max))), nil
		}
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to initiate claim")), nil
	}

	if created {
		return utils.APIGwRespJSON(http.StatusCreated, ClaimInitiateResponse{NodeID: nodeID}), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, ClaimInitiateResponse{NodeID: nodeID}), nil
}

// ----------------------------------------------------------------------------
// verify — exchange a device CSR for a signed certificate and bind it.
// ----------------------------------------------------------------------------

// maxCSRPEMBytes is far above a P-256 CSR's few hundred bytes; it rejects oversized input before parsing (Req 3.1).
const maxCSRPEMBytes = 8 * 1024

// errNotClaimed means the caller holds no reservation for the device; mapped to 403.
var errNotClaimed = errors.New("node not claimed")

// errInvalidCSR marks a malformed or unusable CSR; mapped to 400.
var errInvalidCSR = errors.New("invalid csr")

type ClaimVerifyRequest struct {
	MacAddr string `json:"mac_addr" validate:"required"`
	CSR     string `json:"csr" validate:"required,startswith=-----BEGIN"`

	// Unrestricted on purpose: under user_authenticated the claiming user declares services and roles, as an admin does on POST /v1/admin/nodes; a device_attested variant must derive them from the attestation.
	Services []string `json:"services,omitempty" validate:"omitempty,dive,required"`
	Roles    []string `json:"roles,omitempty" validate:"omitempty,dive,required"`
	// Capabilities is accepted permanently: shipped firmware sends its services and roles under this one name.
	Capabilities []string `json:"capabilities,omitempty" validate:"omitempty,dive,required"`
}

type ClaimVerifyResponse struct {
	NodeID        string `json:"node_id"`
	Certificate   string `json:"certificate"`
	CACertificate string `json:"ca_certificate"`
}

// handleClaimVerify exchanges a device CSR for a signed certificate bound to the caller's reserved node. Internal errors are logged here and never reach the client.
func handleClaimVerify(ctx context.Context, request events.APIGatewayProxyRequest, variant claim.Variant) (events.APIGatewayProxyResponse, error) {
	rctx, callerID, status := claim.ResolveCaller(ctx, request, variant)
	if status != 0 {
		return utils.APIGwRespJSON(status, utils.NewAPIStatus("Unauthorized")), nil
	}

	var req ClaimVerifyRequest
	if err := rmngrequest.ExtractRequestStruct(request, &req); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("mac_addr and csr are required")), nil
	}

	claimKey, err := claim.NewClaimKey(variant, req.MacAddr, callerID)
	if err != nil {
		if errors.Is(err, claim.ErrUnknownVariant) {
			rlog.Error(ctx).Err(err).Send()
			return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Claiming is misconfigured")), nil
		}
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus(rmerror.TopMessage(err))), nil
	}

	pub, err := parseCSRPublicKey(req.CSR)
	if err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus(rmerror.TopMessage(err))), nil
	}

	// Scoped to the caller's own MAC: GetReservation needs the read grant now, and SetCAID after the bind needs the reserve grant.
	if err := rctx.SetAllowMultiple([]string{utils.NodeAdminGetReservation.String(), utils.NodeAdminReserveID.String()}, claimKey.MacAddr); err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to authorize request")), nil
	}

	reservationDB := node_id_reservation_db.NewNodeIDReservationsDB(rctx)
	reservation, err := reservationDB.GetReservation(claimKey.ClaimantID, claimKey.MacAddr)
	if err != nil {
		// Fail closed: an unreadable reservation is never treated as absent
		// permission to proceed.
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to validate claim")), nil
	}
	if reservation == nil || reservation.NodeID == "" {
		return utils.APIGwRespJSON(http.StatusForbidden, utils.NewAPIStatus(errNotClaimed.Error())), nil
	}

	// Scoped to the reserved node, never "*", so RBAC confines the bind to the caller's own device.
	if err := rctx.SetAllowMultiple([]string{utils.NodeAdminAll.String(), utils.NodeAll.String(), utils.NodeWriteShadow.String()}, reservation.NodeID); err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to authorize request")), nil
	}

	issuer, caID, err := claim.BuildIssuer(ctx)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to issue certificate")), nil
	}

	subject, validity, err := claim.LeafProfileDefaults(ctx)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Claiming is misconfigured")), nil
	}

	result, err := issuer.Issue(ctx, pub, certissuer.Profile{
		CAID:       caID,
		CommonName: reservation.NodeID,
		Subject:    subject,
		Validity:   validity,
	})
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to issue certificate")), nil
	}

	// Provenance is stamped by the server, never taken from the request — see
	// claim.ProvenanceTags.
	tags := claim.ProvenanceTags(variant, callerID)

	if err := bindCertificate(rctx, reservation.NodeID, result.CertPEM, node.RegistrationOf(req.Services, req.Roles, req.Capabilities), tags, callerID); err != nil {
		// A signed but unbound certificate is never returned: the cloud would not recognise it.
		var unavailable *node.RoleUnavailableError
		if errors.As(err, &unavailable) {
			rlog.Warn(rctx).Err(err).Send()
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus(unavailable.Error())), nil
		}
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to register certificate")), nil
	}

	if err := reservationDB.SetCAID(claimKey.ClaimantID, claimKey.MacAddr, caID); err != nil {
		// The node is bound and usable; only the bookkeeping of which CA
		// signed it failed. Log it rather than failing a completed claim.
		rlog.Error(ctx).Err(err).Msg("failed to record issuing CA on reservation")
	}

	return utils.APIGwRespJSON(http.StatusCreated, ClaimVerifyResponse{
		NodeID:        reservation.NodeID,
		Certificate:   result.CertPEM,
		CACertificate: result.ChainPEM,
	}), nil
}

// parseCSRPublicKey validates the CSR and returns only its public key; the subject is discarded so the caller cannot influence the certificate's identity.
func parseCSRPublicKey(csrPEM string) (*ecdsa.PublicKey, error) {
	if len(csrPEM) > maxCSRPEMBytes {
		return nil, errInvalidCSR
	}
	block, _ := pem.Decode([]byte(csrPEM))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return nil, errInvalidCSR
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, errInvalidCSR
	}
	// Proves the requester holds the private key for the public key it is
	// asking us to certify.
	if err := csr.CheckSignature(); err != nil {
		return nil, errInvalidCSR
	}
	pub, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, rmerror.NewRMError(nil, "csr public key must be ECDSA P-256")
	}
	return pub, nil
}

// bindCertificate attaches the certificate to the node's Thing, creating it on a first claim and replacing the old certificate on a re-claim. A re-claim, the usual path after a factory erase, keeps the claim's services, roles and provenance tags rather than reverting to the base policy.
func bindCertificate(rctx *rmngctx.RmngContext, nodeID, certPEM string, reg node.Registration, tags []string, adminID string) error {
	err := node.ReplaceNodeInRmng(rctx, nodeID, certPEM, tags, reg)
	if errors.Is(err, node.ErrNodeNotFound) {
		// First claim only, so registered_at keeps the date the node joined the fleet; a re-issued certificate's notBefore records the re-claim.
		firstTags := append(append([]string{}, tags...), claim.RegisteredAtTag(time.Now()))
		_, err = node.RegisterNodeInRmng(rctx, certPEM, "", nil, firstTags, adminID, reg)
	}
	return err
}

func main() {
	lambda.Start(handleRequest)
}
