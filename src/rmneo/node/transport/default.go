// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// defaultPlugin stands in for a plugin core does not link, so core can send to it and invoke its hooks by name.
type defaultPlugin struct{ name string }

var _ Transport = defaultPlugin{}

func (p defaultPlugin) Name() string                   { return p.name }
func (defaultPlugin) UserDirectWrite() UserDirectWrite { return UserDirectWrite{} }
func (defaultPlugin) ToNodeMaxAge() time.Duration      { return 0 }

// Every hook, since core cannot read which ones the plugin deployed; one it did not deploy is skipped at invoke.
func (defaultPlugin) Hooks() []Hook { return AllHooks }

func (p defaultPlugin) SendParams(ctx context.Context, nodeID, shadow string, params map[string]interface{}) error {
	return SendPluginParams(ctx, p.name, nodeID, shadow, params)
}

func (p defaultPlugin) SendGroupControl(ctx context.Context, nodeID, shadow string, member json.RawMessage, control map[string]interface{}, sentAt time.Time) error {
	return SendPluginGroupControl(ctx, p.name, nodeID, shadow, member, control, sentAt)
}

func (p defaultPlugin) SendFromCloud(ctx context.Context, nodeID string, payload map[string]interface{}) error {
	return SendPluginFromCloud(ctx, p.name, nodeID, payload)
}

// An unlinked plugin's own Lambdas link its real transport, so these never run.
func (defaultPlugin) ToNode(*rmngctx.RmngContext, ToNodeMessage) error { return ErrNoToNode }
func (defaultPlugin) FromNode(context.Context, json.RawMessage) error  { return ErrNoFromNode }
