// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509/pkix"
	"net/http"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/iotutil"
	"github.com/espressif/esp-rainmaker-neo/src/claim"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	sidewalktransport "github.com/espressif/esp-rainmaker-neo/src/sidewalk/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils/certissuer"
	"github.com/espressif/esp-rainmaker-neo/src/utils/parallel"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
)

// issuing is the claiming CA and the operator's leaf profile, loaded once per claim.
type issuing struct {
	issuer   certissuer.Issuer
	caID     string
	subject  certissuer.Subject
	validity time.Duration
}

// loadIssuer builds the claiming CA's issuer. A deployment whose CA was never bootstrapped fails here, before the claim types the node or spends a signature.
func (m *minter) loadIssuer() error {
	issuer, caID, err := claim.BuildIssuer(m.rctx.Context)
	if err != nil {
		return rmerror.NewRMError(err, "failed to load the claiming CA").WithClientStatus(http.StatusInternalServerError, msgIssueFailed)
	}
	subject, validity, err := claim.LeafProfileDefaults(m.rctx.Context)
	if err != nil {
		return rmerror.NewRMError(err, "failed to read the leaf certificate profile").WithClientStatus(http.StatusInternalServerError, msgMisconfigured)
	}
	m.ca = issuing{issuer: issuer, caID: caID, subject: subject, validity: validity}
	return nil
}

// certify issues a certificate over pub with CN = node id and the Sidewalk type, attaches it to the node's thing and retires the thing's others, as every Wi-Fi claim does; resp carries it. No IoT policy: the device never connects.
func (m *minter) certify(pub *ecdsa.PublicKey, resp *ClaimResponse) error {
	// Listed before the attach, and only these are retired, so two overlapping claims never retire each other's certificate.
	var previous []string
	var result *certissuer.Result
	_, _, _, err := parallel.ProcessParallel(m.rctx.Context, []func() error{
		func() (err error) {
			if previous, err = iotutil.GetThingCertificateArns(m.rctx.Context, m.nodeID); err != nil {
				return rmerror.NewRMError(err, "failed to list the thing's certificates").WithClientStatus(http.StatusInternalServerError, msgIssueFailed)
			}
			return nil
		},
		func() (err error) {
			result, err = m.ca.issuer.Issue(m.rctx.Context, pub, certissuer.Profile{
				CAID:       m.ca.caID,
				CommonName: m.nodeID,
				Subject:    m.ca.subject,
				Validity:   m.ca.validity,
				ExtraNames: []pkix.AttributeTypeAndValue{node.TransportAttribute(sidewalktransport.Name)},
			})
			if err != nil {
				return rmerror.NewRMError(err, "failed to sign the certificate").WithClientStatus(http.StatusInternalServerError, msgIssueFailed)
			}
			return nil
		},
	}, func(_ context.Context, step func() error) (struct{}, error) { return struct{}{}, step() })
	if err != nil {
		return err
	}
	certARN, _, err := iotutil.EnsureCertificate(m.rctx.Context, result.CertPEM)
	if err != nil {
		return rmerror.NewRMError(err, "failed to register the certificate").WithClientStatus(http.StatusInternalServerError, msgIssueFailed)
	}
	certID, err := iotutil.ExtractCertIDFromARN(certARN)
	if err != nil {
		return rmerror.NewRMError(err, "failed to parse the certificate ARN").WithClientStatus(http.StatusInternalServerError, msgIssueFailed)
	}
	if err := m.attach(certARN); err != nil {
		// On no thing, so no later claim would retire it.
		if derr := iotutil.DeactivateCertificate(m.rctx.Context, certID); derr != nil {
			rlog.Error(m.rctx).Err(derr).Str("cert_id", certID).Msg("An unattached Sidewalk certificate was left active")
		}
		return err
	}
	// Association reads the node's type from whichever certificate verifies, so only the device's current key may.
	if err := iotutil.DeactivateListedCertsExcept(m.rctx.Context, m.nodeID, previous, certID); err != nil {
		return rmerror.NewRMError(err, "failed to deactivate the thing's other certificates").WithClientStatus(http.StatusInternalServerError, msgIssueFailed)
	}
	if err := claim.RecordIssuingCA(m.rctx, m.key, m.ca.caID); err != nil {
		rlog.Warn(m.rctx).Err(err).Msg("Issuing CA not recorded on the reservation")
	}
	resp.Certificate, resp.CACertificate = result.CertPEM, m.ca.issuer.CACertPEM()
	return nil
}

// attach puts the certificate on the node's thing, unless a Wi-Fi claim moved the node meanwhile.
func (m *minter) attach(certARN string) error {
	if err := m.stillSidewalk(); err != nil {
		return err
	}
	if err := iotutil.AttachCertificateToThing(m.rctx.Context, m.nodeID, certARN); err != nil {
		return rmerror.NewRMError(err, "failed to attach the certificate").WithClientStatus(http.StatusInternalServerError, msgIssueFailed)
	}
	return nil
}

// stillSidewalk refuses a node a Wi-Fi claim moved since this claim recorded it, whose new certificate the retire would otherwise deactivate.
func (m *minter) stillSidewalk() error {
	details, err := node.GetRecord(m.rctx, m.nodeID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to re-read node record")
	}
	if details.CloudTransport() != sidewalktransport.Name {
		return rmerror.NewRMError(nil, "a Wi-Fi claim moved the node while this claim was certifying it").WithClientStatus(http.StatusServiceUnavailable, msgRetry)
	}
	return nil
}
