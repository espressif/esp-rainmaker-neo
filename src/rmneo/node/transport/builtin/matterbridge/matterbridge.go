// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package matterbridge is a pure Matter node: it has no cloud session, so the cloud sends it nothing yet.
package matterbridge

import (
	"context"
	"encoding/json"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func init() { transport.Register(Transport{}) }

type Transport struct{}

var _ transport.Transport = Transport{}

func (Transport) Name() string                { return transport.TransportMatterBridge }
func (Transport) Hooks() []transport.Hook     { return nil }
func (Transport) ToNodeMaxAge() time.Duration { return 0 }

func (Transport) UserDirectWrite() transport.UserDirectWrite {
	return transport.UserDirectWrite{Config: true}
}

// TODO: publish on rainmaker_matter_bridge/groups/<group>/nodes/<node>/user/<shadow>/params once devices with the matter_bridge role subscribe to it.
func (Transport) SendParams(context.Context, string, string, map[string]interface{}) error {
	return transport.ErrNoToNode
}

// TODO: a device with the matter_bridge role hears the group control topic itself, so this stays ErrNoToNode.
func (Transport) SendGroupControl(context.Context, string, string, json.RawMessage, map[string]interface{}, time.Time) error {
	return transport.ErrNoToNode
}

func (Transport) SendFromCloud(context.Context, string, map[string]interface{}) error {
	return transport.ErrNoToNode
}

// A built-in transport has no plugin Lambdas.
func (Transport) ToNode(*rmngctx.RmngContext, transport.ToNodeMessage) error {
	return transport.ErrNoToNode
}
func (Transport) FromNode(context.Context, json.RawMessage) error { return transport.ErrNoFromNode }
