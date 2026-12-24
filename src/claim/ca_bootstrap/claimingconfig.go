// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package ca_bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/ssmutil"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/claimant_quota_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils/certissuer"

	ssm_types "github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

// Default certificate lifetimes in years, mirroring certissuer's DeviceCertValidity and DefaultCAValidity; used only to validate operator input, since the issuer applies its own defaults.
const (
	defaultLeafValidityYears = 100
	defaultCAValidityYears   = defaultLeafValidityYears + 20
)

// ClaimingConfig is the operator-set claiming configuration, one JSON document in SSM (ParamConfig) and the single source of truth for every part of claiming. Every field is optional and falls back to its default. The subject applies to the CA and every leaf; a leaf's Common Name is always its node ID.
//
// It replaces the deploy-time rmng-inputs.json block, so the claim stack group does not depend on that file: deploying the group stands up the infrastructure, and this document plus a minted CA turns claiming on.
type ClaimingConfig struct {
	// Mode is the claiming variant; empty means claiming is off. The admin API validates it through the claim package, since checking it here would be an import cycle.
	Mode string `json:"mode"`
	// MaxNodesPerClaimant is the per-caller reservation quota for the user_authenticated variant; 0 blocks new claims. The admin API stores the default when it is omitted.
	MaxNodesPerClaimant int                `json:"max_nodes_per_claimant"`
	Subject             certissuer.Subject `json:"subject"`
	CACommonName        string             `json:"ca_common_name"`
	CAValidityYears     int                `json:"ca_validity_years"`
	LeafValidityYears   int                `json:"leaf_validity_years"`
}

// Validate rejects a configuration that would yield an unusable certificate or a negative quota, so it fails at the config API rather than at issuance. The leaf-within-CA check uses effective values; the issuer clamps a leaf to its CA anyway, so this only surfaces the mistake earlier. Mode is not checked here (see Mode).
func (c ClaimingConfig) Validate() error {
	if c.Subject.Country != "" && len(c.Subject.Country) != 2 {
		return rmerror.NewRMError(nil, "subject country must be a two-letter ISO 3166 code")
	}
	if c.CAValidityYears < 0 || c.LeafValidityYears < 0 {
		return rmerror.NewRMError(nil, "certificate validity years must not be negative")
	}
	if c.MaxNodesPerClaimant < 0 || c.MaxNodesPerClaimant > claimant_quota_db.MaxNodesLimit {
		return rmerror.NewRMError(nil, fmt.Sprintf("max_nodes_per_claimant must be between 0 and %d", claimant_quota_db.MaxNodesLimit))
	}

	effectiveLeaf := c.LeafValidityYears
	if effectiveLeaf == 0 {
		effectiveLeaf = defaultLeafValidityYears
	}
	effectiveCA := c.CAValidityYears
	if effectiveCA == 0 {
		effectiveCA = defaultCAValidityYears
	}
	if effectiveLeaf > effectiveCA {
		return rmerror.NewRMError(nil, "leaf validity cannot exceed CA validity")
	}
	return nil
}

// claimingConfigCacheTTL is how long a warm Lambda serves a cached claiming config read: a change through the config API reaches every claim within this time.
const claimingConfigCacheTTL = 60 * time.Second

// LoadClaimingConfig reads the claiming configuration from SSM. A parameter never set returns the zero config, so consumers fall back to defaults and claiming reads as off. cached serves the read from a claimingConfigCacheTTL cache for hot paths.
func LoadClaimingConfig(ctx context.Context, paramName string, cached bool) (ClaimingConfig, error) {
	var configJSON string
	var err error
	if cached {
		configJSON, err = ssmutil.GetParameterTTLCached(ctx, paramName, claimingConfigCacheTTL)
	} else {
		configJSON, err = ssmutil.GetParameterEnvCached(ctx, paramName, false, false)
	}
	if err != nil {
		var paramNotFound *ssm_types.ParameterNotFound
		if errors.As(err, &paramNotFound) {
			return ClaimingConfig{}, nil
		}
		return ClaimingConfig{}, rmerror.NewRMError(err, "could not read the claiming configuration")
	}
	if configJSON == "" {
		return ClaimingConfig{}, nil
	}

	var claimingConfig ClaimingConfig
	if err := json.Unmarshal([]byte(configJSON), &claimingConfig); err != nil {
		return ClaimingConfig{}, rmerror.NewRMError(err, "the stored claiming configuration is not valid JSON")
	}
	return claimingConfig, nil
}

// StoreClaimingConfig writes the claiming configuration to SSM as a String, not a SecureString: it holds no secret, since the CA key is a non-exportable KMS key.
func StoreClaimingConfig(ctx context.Context, paramName string, claimingConfig ClaimingConfig) error {
	configJSON, err := json.Marshal(claimingConfig)
	if err != nil {
		return rmerror.NewRMError(err, "could not encode the claiming configuration")
	}
	return ssmutil.StoreParameterWithType(ctx, paramName, string(configJSON), ssm_types.ParameterTypeString)
}
