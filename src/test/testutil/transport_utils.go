// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package test_utils

import (
	"context"
	"encoding/json"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

const FakeTransportName = "fake"

// AddAliasIndex gives the mock the plugin's by-alias index, which in a deployment the plugin's own stack creates; TestSetup adds FakeTransportName's.
func AddAliasIndex(dynamo *mock.DynamoDBMock, name string) {
	alias := transport.AliasFor(name)
	dynamo.AddSecondaryIndex(alias.Index, group_node_db.GroupDeviceMappingTable, alias.Attribute, "")
}

// FakeTransport is the plugin core's tests use, so core never names a real one.
type FakeTransport struct {
	TransportName string
	UserWrites    transport.UserDirectWrite
	Subscribed    []transport.Hook
	MaxAge        time.Duration
	NoFromCloud   bool
	// OnToNode and OnFromNode stand in for the plugin's own delivery; nil answers as a built-in does.
	OnToNode   func(rctx *rmngctx.RmngContext, msg transport.ToNodeMessage) error
	OnFromNode func(ctx context.Context, raw json.RawMessage) error
}

var _ transport.Transport = FakeTransport{}

func (f FakeTransport) Name() string {
	if f.TransportName == "" {
		return FakeTransportName
	}
	return f.TransportName
}

func (f FakeTransport) UserDirectWrite() transport.UserDirectWrite { return f.UserWrites }
func (f FakeTransport) Hooks() []transport.Hook                    { return f.Subscribed }
func (f FakeTransport) ToNodeMaxAge() time.Duration                { return f.MaxAge }

func (f FakeTransport) SendParams(ctx context.Context, nodeID, shadow string, params map[string]interface{}) error {
	return transport.SendPluginParams(ctx, f.Name(), nodeID, shadow, params)
}

func (f FakeTransport) SendGroupControl(ctx context.Context, nodeID, shadow string, member json.RawMessage, control map[string]interface{}, sentAt time.Time) error {
	return transport.SendPluginGroupControl(ctx, f.Name(), nodeID, shadow, member, control, sentAt)
}

func (f FakeTransport) SendFromCloud(ctx context.Context, nodeID string, payload map[string]interface{}) error {
	if f.NoFromCloud {
		return transport.ErrNoToNode
	}
	return transport.SendPluginFromCloud(ctx, f.Name(), nodeID, payload)
}

func (f FakeTransport) ToNode(rctx *rmngctx.RmngContext, msg transport.ToNodeMessage) error {
	if f.OnToNode == nil {
		return transport.ErrNoToNode
	}
	return f.OnToNode(rctx, msg)
}

func (f FakeTransport) FromNode(ctx context.Context, raw json.RawMessage) error {
	if f.OnFromNode == nil {
		return transport.ErrNoFromNode
	}
	return f.OnFromNode(ctx, raw)
}

// RegisterTransport swaps replacement in for one test; restore puts back whatever was registered under its name before.
func RegisterTransport(replacement transport.Transport) (restore func()) {
	name := replacement.Name()
	prev, had := transport.Unregister(name)
	transport.Register(replacement)
	return func() {
		transport.Unregister(name)
		if had {
			transport.Register(prev)
		}
	}
}

func UseTransports(fakes ...transport.Transport) (restore func()) {
	restores := make([]func(), 0, len(fakes))
	for _, fake := range fakes {
		restores = append(restores, RegisterTransport(fake))
	}
	return func() {
		for i := len(restores) - 1; i >= 0; i-- {
			restores[i]()
		}
	}
}
