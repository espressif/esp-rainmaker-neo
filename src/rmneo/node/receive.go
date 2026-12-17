// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/lambdautil"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/parallel"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// Python twin: FUNCTION_NAMES['NODE_CONN'].
const ConnectionFunctionName = "rmng-node-conn"

// Presence is a node's connectivity as a plugin learns it, for a node that holds no MQTT session of its own.
type Presence struct {
	Online           bool
	DisconnectReason string
	// Data goes to iparams' reported "data" when online; nil leaves it alone.
	Data *Data
}

// ReceiveParams writes what a node sent: reported embeds ReportedOrDesiredShadow, so a plugin can add its own fields beside "params"; indexed goes to iparams with online=true. Set the node's groups first, or naming the shadow costs a read.
func (n *Node) ReceiveParams(rmngCtx *rmngctx.RmngContext, reported any, indexed map[string]interface{}) error {
	writes := []func() error{func() error { return n.WriteReportedState(rmngCtx, reported) }}
	if len(indexed) > 0 {
		writes = append(writes, func() error {
			return n.WriteToIndexedReportedShadow(rmngCtx, ReportedOrDesiredShadow{Params: indexed, Online: utils.Ptr(true)})
		})
	}
	_, _, _, err := parallel.ProcessParallel(rmngCtx.Context, writes, func(_ context.Context, write func() error) (struct{}, error) { return struct{}{}, write() })
	return err
}

// ReceivePresence marks the shadows online itself and tells rmng-node-conn of either change, which records the session and writes the shadows of a node gone offline.
func (n *Node) ReceivePresence(rmngCtx *rmngctx.RmngContext, presence Presence) error {
	// Milliseconds, as AWS IoT lifecycle events carry (https://docs.aws.amazon.com/iot/latest/developerguide/life-cycle-events.html).
	event := transport.PresenceEvent{ClientID: n.ThingName, ThingName: n.ThingName, Timestamp: time.Now().UnixMilli()}
	if !presence.Online {
		event.EventType = "disconnected"
		event.DisconnectReason = presence.DisconnectReason
		if err := lambdautil.InvokeAsync(rmngCtx.Context, ConnectionFunctionName, event); err != nil {
			return rmerror.NewRMError(err, "failed to mark the node offline")
		}
		return nil
	}
	event.EventType = "connected"
	online := ReportedOrDesiredShadow{Online: utils.Ptr(true)}
	writes := []func() error{
		func() error { return n.WriteToReportedShadow(rmngCtx, online) },
		func() error {
			return n.WriteToIndexedReportedShadow(rmngCtx, ReportedOrDesiredShadow{Online: online.Online, Data: presence.Data})
		},
		func() error { return lambdautil.InvokeAsync(rmngCtx.Context, ConnectionFunctionName, event) },
	}
	if _, _, _, err := parallel.ProcessParallel(rmngCtx.Context, writes, func(_ context.Context, write func() error) (struct{}, error) { return struct{}{}, write() }); err != nil {
		return rmerror.NewRMError(err, "failed to mark the node online")
	}
	return nil
}
