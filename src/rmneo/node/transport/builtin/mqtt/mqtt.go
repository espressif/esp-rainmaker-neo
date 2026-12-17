// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package mqtt is a node on its own MQTT session.
package mqtt

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func init() { transport.Register(Transport{}) }

type Transport struct{}

var _ transport.Transport = Transport{}

func (Transport) Name() string                { return transport.TransportMQTT }
func (Transport) Hooks() []transport.Hook     { return nil }
func (Transport) ToNodeMaxAge() time.Duration { return 0 }

func (Transport) UserDirectWrite() transport.UserDirectWrite { return transport.UserDirectWrite{} }

func (Transport) SendParams(ctx context.Context, nodeID, shadow string, params map[string]interface{}) error {
	return transport.Publish(ctx, fmt.Sprintf("rainmaker/nodes/%s/user/%s/params", nodeID, shadow), params)
}

// A node on its own session hears the group topic itself.
func (Transport) SendGroupControl(context.Context, string, string, json.RawMessage, map[string]interface{}, time.Time) error {
	return transport.ErrNoToNode
}

func (Transport) SendFromCloud(ctx context.Context, nodeID string, payload map[string]interface{}) error {
	return transport.Publish(ctx, fmt.Sprintf("rainmaker/nodes/%s/from_cloud", nodeID), payload)
}

// A built-in transport has no plugin Lambdas.
func (Transport) ToNode(*rmngctx.RmngContext, transport.ToNodeMessage) error {
	return transport.ErrNoToNode
}
func (Transport) FromNode(context.Context, json.RawMessage) error { return transport.ErrNoFromNode }
