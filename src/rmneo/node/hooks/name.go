// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"fmt"
	"slices"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
)

// FunctionName is the Lambda a role or plugin transport deploys to handle hook: FunctionName("custom", transport.HookNodeLeftGroup) -> "rmng-custom-node-left-group-hook". Python twin: node_lifecycle_hook_name in rmneo/stacks/base_res_constants.py.
func FunctionName(name string, hook transport.Hook) (string, error) {
	if !transport.ValidPluginName(name) {
		return "", rmerror.NewRMError(nil, fmt.Sprintf("%q is not a transport or role name", name))
	}
	if !slices.Contains(transport.AllHooks, hook) {
		return "", rmerror.NewRMError(nil, fmt.Sprintf("unknown lifecycle hook %q", hook))
	}
	return fmt.Sprintf("rmng-%s-%s-hook", name, hook), nil
}
