// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"fmt"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/iotutil"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils/collections"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// RoleUnavailableError reports a requested role no deployed stack serves; handlers answer it with 400, not 500.
type RoleUnavailableError struct {
	Role string
	Err  error
}

func (e *RoleUnavailableError) Error() string {
	return fmt.Sprintf("role %q is not available on this deployment", e.Role)
}

func (e *RoleUnavailableError) Unwrap() error {
	return e.Err
}

// Registration is what a registration or claim states the node is: the services its certificate grants and the roles it serves.
type Registration struct {
	Services []string
	Roles    []string
}

// RolePolicyName is the IoT policy the stack serving role creates: "bridge" -> "rmng-bridge-policy". Python twin: BRIDGE_POLICY_NAME, CONTROLLER_POLICY_NAME.
func RolePolicyName(role string) string {
	return "rmng-" + role + "-policy"
}

// AttachRolePolicies attaches each role's policy to the cert before the device connects; a role whose policy does not exist is not deployed, which fails the registration.
func AttachRolePolicies(ctx *rmngctx.RmngContext, reg Registration, certArn string) error {
	for _, role := range reg.Roles {
		// A role names its hooks and its policy, so it must be a valid name segment.
		if !transport.ValidPluginName(role) {
			return &RoleUnavailableError{Role: role, Err: fmt.Errorf("%q is not a valid role name", role)}
		}
	}
	for _, role := range reg.Roles {
		// AttachPolicy is idempotent, which a re-claim against a replacement cert relies on.
		err := iotutil.AttachPolicy(ctx.Context, RolePolicyName(role), certArn)
		if iotutil.IsResourceNotFound(err) {
			return &RoleUnavailableError{Role: role, Err: err}
		}
		if err != nil {
			return rmerror.NewRMError(err, "failed to attach the "+role+" policy")
		}
	}
	return nil
}

// RegistrationOf is what a request states: its services and roles, plus the entries of a capabilities list sent by a client that predates them (docs/en/specs/node_reg.md#39-node-identity). (["s3"], nil, ["kvs","bridge"]) -> {Services: ["s3","kvs"], Roles: ["bridge"]}.
func RegistrationOf(services, roles, legacyCapabilities []string) Registration {
	// Legacy handling: a client that predates services and roles sends one capabilities list.
	legacyServices, legacyRoles := node_details_db.LegacySplitCapabilities(legacyCapabilities)
	return Registration{Services: collections.Union(services, legacyServices), Roles: collections.Union(roles, legacyRoles)}
}
