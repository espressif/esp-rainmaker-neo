// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package transport is the Sidewalk transport: a Sidewalk radio, reached over AWS IoT Wireless by the stack in src/sidewalk.
package transport

import (
	"context"
	"encoding/json"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
)

const Name = "sidewalk"

var Alias = transport.AliasFor(Name)

// ToNodeMaxAge is also the to-node Lambda's MaximumEventAge, so the drop and the retry bound agree.
const ToNodeMaxAge = 120 * time.Second

func init() { transport.Register(Transport{}) }

type Transport struct{}

var _ transport.Transport = Transport{}

func (Transport) Name() string                { return Name }
func (Transport) Hooks() []transport.Hook     { return []transport.Hook{transport.HookNodeConfigUploaded} }
func (Transport) ToNodeMaxAge() time.Duration { return ToNodeMaxAge }

func (Transport) UserDirectWrite() transport.UserDirectWrite {
	return transport.UserDirectWrite{Config: true, Params: true}
}

func (Transport) SendParams(ctx context.Context, nodeID, shadow string, params map[string]interface{}) error {
	return transport.SendPluginParams(ctx, Name, nodeID, shadow, params)
}

func (Transport) SendGroupControl(ctx context.Context, nodeID, shadow string, member json.RawMessage, control map[string]interface{}, sentAt time.Time) error {
	return transport.SendPluginGroupControl(ctx, Name, nodeID, shadow, member, control, sentAt)
}

func (Transport) SendFromCloud(context.Context, string, map[string]interface{}) error {
	return transport.ErrNoToNode
}
