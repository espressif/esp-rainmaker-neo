// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package ca_bootstrap mints and publishes the assisted-claiming CA and holds
// the operator certificate configuration it mints from. It is the logic behind
// the admin CA bootstrap API (see docs/en/specs/assisted-claiming.md §3.9).
//
// The CA certificate cannot be produced at synth time: it has to be signed by
// the KMS key, which only exists after the base stack is deployed. Mint-once is
// enforced by the write itself (SSM no-overwrite), so a repeated mint cannot
// replace an existing CA; an explicit force (rotation) is the only overwrite.
package ca_bootstrap

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/kmsutil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/ssmutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils/certissuer"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

	ssm_types "github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

// DefaultCAValidity is the CA lifetime when Config.ValidityYears is unset, 20 years past the leaf lifetime: the issuer clamps each leaf to the CA's expiry, so without the headroom leaves would shrink as the CA aged.
const DefaultCAValidity = certissuer.DeviceCertValidity + 20*365*24*time.Hour

// commonNameBase prefixes the derived CA subject. On its own it would be
// identical in every deployment, so deriveCommonName appends account and region.
const commonNameBase = "RMNG Claiming CA"

// SSM parameter paths for the claiming CA and its config, constants rather than Lambda env vars like the GVA and Alexa config APIs. Keep in sync with src/base_res_constants.py, which the CDK uses to create ParamKeyArn and grant access to these names.
const (
	ParamKeyArn  = "/rmng/base/claiming-ca-key-arn"
	ParamCertPem = "/rmng/base/claiming-ca-cert-pem"
	ParamConfig  = "/rmng/base/claiming-config"
)

// Config is the resolved input for a bootstrap run.
type Config struct {
	KeyArnParam  string
	CertPemParam string
	// CommonName overrides the derived CA subject. Empty means derive.
	CommonName string
	// Subject adds operator-configured organizational attributes to the CA
	// subject (country, organization, etc.). Optional.
	Subject certissuer.Subject
	// ValidityYears sets the CA lifetime; 0 means DefaultCAValidity.
	ValidityYears int
	// Force rotates the CA by overwriting an existing one; otherwise an existing CA is kept. Opt-in, because rotation breaks the chain of every certificate the old CA signed.
	Force bool
}

// deriveCommonName names the CA after its deployment, from the signing key's ARN (arn:aws:kms:<region>:<account>:key/<id>), so a trust store holding CAs from several deployments can tell their chains apart.
func deriveCommonName(keyARN string) string {
	parts := strings.Split(keyARN, ":")
	if len(parts) < 6 {
		return commonNameBase
	}
	region, account := parts[3], parts[4]
	if region == "" || account == "" {
		return commonNameBase
	}
	// Well inside the 64-character ub-common-name bound.
	return fmt.Sprintf("%s %s/%s", commonNameBase, account, region)
}

// ErrCAKeyMismatch: typically a reinstall, where the key is destroyed with the stack but the runtime-written certificate stays in SSM. Only a forced mint replaces it.
var ErrCAKeyMismatch = errors.New("the published claiming CA certificate does not match the current signing key")

// ClaimingCA is the claiming CA a bootstrap run minted or found; AlreadyPresent tells the two apart without another SSM read.
type ClaimingCA struct {
	AlreadyPresent bool
	CertPEM        string
	KeyARN         string
	CommonName     string
}

// BootstrapCA mints and publishes the claiming CA, or reports that one is
// already present. It is safe to run repeatedly.
func BootstrapCA(ctx context.Context, cfg Config) (ClaimingCA, error) {
	keyARN, err := loadCAKeyARN(ctx, cfg.KeyArnParam)
	if err != nil {
		return ClaimingCA{}, err
	}
	signer, err := kmsutil.NewSigner(ctx, keyARN)
	if err != nil {
		return ClaimingCA{}, rmerror.NewRMError(err, "could not use the claiming CA key")
	}

	commonName := resolveCommonName(cfg.CommonName, keyARN)
	caPEM, err := certissuer.NewSelfSignedCA(commonName, cfg.Subject, signer, resolveCAValidity(cfg.ValidityYears))
	if err != nil {
		return ClaimingCA{}, rmerror.NewRMError(err, "could not mint the CA certificate")
	}
	mintedCA := ClaimingCA{CertPEM: caPEM, KeyARN: keyARN, CommonName: commonName}

	if cfg.Force {
		return rotateCA(ctx, cfg.CertPemParam, mintedCA)
	}
	return publishCAIfAbsent(ctx, cfg.CertPemParam, mintedCA, signer)
}

// loadCAKeyARN reads the ARN of the KMS key that signs the CA, uncached: this is a one-shot operation, and a stale value would be worse than a round trip.
func loadCAKeyARN(ctx context.Context, keyArnParam string) (string, error) {
	keyARN, err := ssmutil.GetParameterEnvCached(ctx, keyArnParam, false, false)
	if err != nil {
		return "", rmerror.NewRMError(err, fmt.Sprintf("could not read the claiming CA key ARN from %s (is the base stack deployed with claiming enabled?)", keyArnParam))
	}
	if keyARN == "" {
		return "", rmerror.NewRMError(nil, fmt.Sprintf("%s is empty; claiming does not appear to be enabled on this deployment", keyArnParam))
	}
	return keyARN, nil
}

// resolveCommonName returns the operator's common name, else one derived from the key's deployment.
func resolveCommonName(configuredCommonName string, keyARN string) string {
	if configuredCommonName != "" {
		return configuredCommonName
	}
	return deriveCommonName(keyARN)
}

// resolveCAValidity returns the operator's CA lifetime, else DefaultCAValidity.
func resolveCAValidity(validityYears int) time.Duration {
	if validityYears > 0 {
		return time.Duration(validityYears) * 365 * 24 * time.Hour
	}
	return DefaultCAValidity
}

// rotateCA publishes the minted CA over any existing one; the caller has accepted that the old CA's certificates stop chaining.
func rotateCA(ctx context.Context, certPemParam string, mintedCA ClaimingCA) (ClaimingCA, error) {
	if err := ssmutil.StoreParameterWithType(ctx, certPemParam, mintedCA.CertPEM, ssm_types.ParameterTypeString); err != nil {
		return ClaimingCA{}, rmerror.NewRMError(err, "could not publish the rotated CA certificate")
	}
	return mintedCA, nil
}

// publishCAIfAbsent publishes the minted CA unless one is already there, in which case it keeps the existing one. The conditional write is the only guard: minting has no side effects, so discarding the minted certificate costs nothing.
func publishCAIfAbsent(ctx context.Context, certPemParam string, mintedCA ClaimingCA, signer crypto.Signer) (ClaimingCA, error) {
	err := ssmutil.CreateParameterIfAbsent(ctx, certPemParam, mintedCA.CertPEM, ssm_types.ParameterTypeString)
	if errors.Is(err, ssmutil.ErrParameterExists) {
		return loadExistingCA(ctx, certPemParam, mintedCA, signer)
	}
	if err != nil {
		return ClaimingCA{}, rmerror.NewRMError(err, "could not publish the CA certificate")
	}
	return mintedCA, nil
}

// loadExistingCA reads back the published CA and checks it matches the signing key, the same check issuance makes, so "already present" means claiming can actually issue against it.
func loadExistingCA(ctx context.Context, certPemParam string, mintedCA ClaimingCA, signer crypto.Signer) (ClaimingCA, error) {
	existingPEM, err := ssmutil.GetParameterEnvCached(ctx, certPemParam, false, false)
	if err != nil {
		return ClaimingCA{}, rmerror.NewRMError(err, "a CA is already present but could not be read back")
	}
	if _, err := certissuer.NewSigningIssuer(existingPEM, signer); err != nil {
		return ClaimingCA{}, rmerror.NewRMError(ErrCAKeyMismatch, err.Error())
	}
	return ClaimingCA{AlreadyPresent: true, CertPEM: existingPEM, KeyARN: mintedCA.KeyARN, CommonName: mintedCA.CommonName}, nil
}

// CAMatchesSigningKey reports whether caPEM belongs to the current signing key, the check issuance makes: false for a CA left over from a reinstall.
func CAMatchesSigningKey(ctx context.Context, keyArnParam string, caPEM string) (bool, error) {
	keyARN, err := loadCAKeyARN(ctx, keyArnParam)
	if err != nil {
		return false, err
	}
	signer, err := kmsutil.NewSigner(ctx, keyARN)
	if err != nil {
		return false, rmerror.NewRMError(err, "could not use the claiming CA key")
	}
	_, err = certissuer.NewSigningIssuer(caPEM, signer)
	return err == nil, nil
}
