// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package all registers every transport; blank-import it in each Lambda's main, since a plugin's transport imports node and so no library below main can.
package all

import (
	_ "github.com/espressif/esp-rainmaker-neo/src/bridge/transport"
	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/builtin/matterbridge"
	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/builtin/mqtt"
	_ "github.com/espressif/esp-rainmaker-neo/src/sidewalk/transport"
)
