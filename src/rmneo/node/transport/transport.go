// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package transport imports nothing from core, so core can import it (docs/en/specs/node_params_messaging.md#transports).
package transport

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

const (
	TransportMQTT         = "mqtt"
	TransportMatterBridge = "matter_bridge"
	TransportMatter       = "matter"
)

type Hook string

const (
	HookNodeConfigUploaded Hook = "node-config-uploaded"
	HookNodeAssociated     Hook = "node-associated"
	HookNodeLeftGroup      Hook = "node-left-group"
	HookNodeRolesChanged   Hook = "node-roles-changed"
	HookNodeDisconnected   Hook = "node-disconnected"
)

var AllHooks = []Hook{HookNodeConfigUploaded, HookNodeAssociated, HookNodeLeftGroup, HookNodeRolesChanged, HookNodeDisconnected}

// UserDirectWrite is what a user writes on behalf of a node that cannot publish it, such as a Sidewalk radio.
type UserDirectWrite struct {
	Config bool
	Params bool
}

// Alias is where a plugin's own id for a node lives: Attribute on the record and on the node's group row, Index the plugin's sparse index of group rows on it.
type Alias struct {
	Attribute string
	Index     string
}

// AliasFor derives every plugin's alias, so core can name an unlinked plugin's, as transport_plugin.Alias.of does in Python: "custom" -> {alias_custom, rmng-group-node-assoc-by-alias-custom}.
func AliasFor(name string) Alias {
	return Alias{Attribute: "alias_" + name, Index: "rmng-group-node-assoc-by-alias-" + name}
}

type ToNodeKind string

const (
	ToNodeParams       ToNodeKind = "params"
	ToNodeGroupControl ToNodeKind = "group_control"
	ToNodeFromCloud    ToNodeKind = "from_cloud"
)

// ToNodeMessage carries a group control message as published, addressed by device type, so the plugin derives the node's own write.
type ToNodeMessage struct {
	Kind   ToNodeKind
	NodeID string
	Shadow string
	// Alias is the node's alias on this transport from its group row, so a plugin needs no row read of its own.
	Alias   string
	Payload map[string]interface{}
	// SentAt is the idempotency key, since delivery is at least once; zero when the rule stamped no time.
	SentAt time.Time
}

type Transport interface {
	Name() string
	UserDirectWrite() UserDirectWrite
	Hooks() []Hook
	// Zero keeps every to-node message.
	ToNodeMaxAge() time.Duration

	// A user's own MQTT publishes never pass through SendParams.
	SendParams(ctx context.Context, nodeID, shadow string, params map[string]interface{}) error
	// SendGroupControl is for a node that cannot hear the group topic; the plugin derives its own params with config.NodeCfg.ParamsForControl.
	SendGroupControl(ctx context.Context, nodeID, shadow string, member json.RawMessage, control map[string]interface{}, sentAt time.Time) error
	SendFromCloud(ctx context.Context, nodeID string, payload map[string]interface{}) error

	// ToNode returns an error only for a failure a retry could fix, as Lambda retries every returned error.
	ToNode(rctx *rmngctx.RmngContext, msg ToNodeMessage) error
	// FromNode returns an error only for a failure a retry could fix, as Lambda retries every returned error.
	FromNode(ctx context.Context, raw json.RawMessage) error
}

var (
	ErrUnknownTransport = errors.New("unknown transport")
	ErrNoToNode         = errors.New("the node's transport takes no to-node message")
	ErrNoFromNode       = errors.New("the transport has no from-node Lambda")
)

var registeredTransports = map[string]Transport{}

// Register runs from each transport package's init(), so linking a transport registers it.
func Register(transport Transport) { registeredTransports[transport.Name()] = transport }

// Unregister returns what it removed, so a test that swapped a transport in can put the previous one back.
func Unregister(name string) (prev Transport, had bool) {
	prev, had = registeredTransports[name]
	delete(registeredTransports, name)
	return prev, had
}

// Get gives an unlinked plugin name the defaults, so an add-on's plugin works without core naming it: Get("custom") in a core Lambda -> defaultPlugin{"custom"}.
func Get(name string) (Transport, error) {
	if transport, ok := registeredTransports[name]; ok {
		return transport, nil
	}

	if IsPluginName(name) {
		return defaultPlugin{name: name}, nil
	}
	return nil, ErrUnknownTransport
}

// IsRegistered reports whether this binary links the transport, so a word that only looks like a plugin name is told apart: "sidewalk" -> true, "light" -> false.
func IsRegistered(name string) bool {
	_, ok := registeredTransports[name]
	return ok
}

func IsBuiltIn(name string) bool {
	switch name {
	case TransportMQTT, TransportMatterBridge:
		return true
	}
	return false
}

// A name becomes a topic level and a Lambda name segment.
var pluginNameRE = regexp.MustCompile(`^[a-z][a-z0-9]{1,15}$`)

func ValidPluginName(name string) bool { return pluginNameRE.MatchString(name) }

// IsPluginName is a name a plugin can have and core does not reserve for a built-in transport.
func IsPluginName(name string) bool { return ValidPluginName(name) && !IsBuiltIn(name) }
