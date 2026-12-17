// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func handlePresenceEvent(ctx context.Context, event transport.PresenceEvent) error {
	rmngContext := rmngctx.NewRmngContextWithNode(ctx, utils.NewSystemActor(), event.ClientID)
	var err error
	switch event.EventType {
	case "disconnected":
		err = node.RecordDisconnect(rmngContext, event)
	case "connected":
		// AWS IoT never publishes this on $aws/events/presence/connected/+; it arrives only when a plugin's ReceivePresence invokes this Lambda.
		err = node.RecordConnect(rmngContext, event)
	}
	if err != nil {
		rlog.Error(rmngContext).Err(err).Send()
	}
	return nil
}
