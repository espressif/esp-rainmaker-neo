// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package claim

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/kmsutil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/ssmutil"
	"github.com/espressif/esp-rainmaker-neo/src/claim/ca_bootstrap"
	"github.com/espressif/esp-rainmaker-neo/src/utils/certissuer"
)

// CAIDEnv names the issuing-CA identifier recorded on each reservation. It is a value, not an SSM parameter path; the CA material's paths are ca_bootstrap constants (ParamKeyArn, ParamCertPem, ParamConfig).
const CAIDEnv = "CLAIMING_CA_ID"

// defaultCAID is recorded when CAIDEnv is unset.
const defaultCAID = "claiming-ca"

// The CA material is resolved once per execution environment; a load error is cached too, so a CA bootstrapped later takes effect on new instances.
var (
	caOnce     sync.Once
	caCertPEM  string
	caKeyARN   string
	caLoadErr  error
	caIDCached string
)

// LeafProfileDefaults resolves the operator-configured leaf subject and validity from the claiming configuration; both are optional, and a zero validity falls back to certissuer.DeviceCertValidity.
func LeafProfileDefaults(ctx context.Context) (certissuer.Subject, time.Duration, error) {
	claimingConfig, err := ca_bootstrap.LoadClaimingConfig(ctx, ca_bootstrap.ParamConfig, true)
	if err != nil {
		return certissuer.Subject{}, 0, err
	}
	var validity time.Duration
	if claimingConfig.LeafValidityYears > 0 {
		validity = time.Duration(claimingConfig.LeafValidityYears) * 365 * 24 * time.Hour
	}
	return claimingConfig.Subject, validity, nil
}

// BuildIssuer returns the claiming CA's issuer and the CA id to record. A package var so tests can supply an issuer without SSM or KMS.
var BuildIssuer = buildIssuer

func buildIssuer(ctx context.Context) (certissuer.Issuer, string, error) {
	caOnce.Do(func() {
		if caKeyARN, caLoadErr = ssmutil.GetParameterEnvCached(ctx, ca_bootstrap.ParamKeyArn, false); caLoadErr != nil {
			return
		}
		if caCertPEM, caLoadErr = ssmutil.GetParameterEnvCached(ctx, ca_bootstrap.ParamCertPem, false); caLoadErr != nil {
			return
		}
		caIDCached = os.Getenv(CAIDEnv)
		if caIDCached == "" {
			caIDCached = defaultCAID
		}
	})
	if caLoadErr != nil {
		return nil, "", caLoadErr
	}

	// The signer is built per request so the KMS calls carry this request's context; kmsutil caches the public key, so this costs no round trip.
	signer, err := kmsutil.NewSigner(ctx, caKeyARN)
	if err != nil {
		return nil, "", err
	}
	issuer, err := certissuer.NewSigningIssuer(caCertPEM, signer)
	if err != nil {
		return nil, "", err
	}
	return issuer, caIDCached, nil
}
