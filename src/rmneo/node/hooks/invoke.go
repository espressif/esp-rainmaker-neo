// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package hooks invokes the lifecycle hooks of a node's roles and plugin transport by Lambda name, and builds the Lambdas that receive them (docs/en/specs/node_params_messaging.md#lifecycle-hooks).
package hooks

import (
	"slices"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/lambdautil"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// Association is what the node-associated hook is told beside the node.
type Association struct {
	GroupID      string `json:"group_id"`
	UserID       string `json:"user_id"`
	Challenge    string `json:"challenge,omitempty"`
	MatterNodeID string `json:"matter_node_id,omitempty"`
}

// NodeAssociatedDeployed checks by a DryRun, so the hook can stay async while a plugin pairs for longer than an API request may wait.
func NodeAssociatedDeployed(ctx *rmngctx.RmngContext, name string) (bool, error) {
	fnName, err := FunctionName(name, transport.HookNodeAssociated)
	if err != nil {
		return false, rmerror.NewRMError(err, name+" names no lifecycle hook")
	}
	deployed, err := lambdautil.IsDeployed(ctx.Context, fnName)
	if err != nil {
		return false, rmerror.NewRMError(err, "failed to check "+fnName)
	}
	return deployed, nil
}

// OnNodeAssociated returns a failed invoke so the caller's request is repeated, which places the node and invokes the hook again, both idempotently.
func OnNodeAssociated(ctx *rmngctx.RmngContext, node Node, assoc Association) error {
	return invoke(ctx, node, transport.HookNodeAssociated, NodeAssociatedEvent{Node: node, Association: assoc})
}

// OnNodeConfigUploaded returns a failed invoke so the upload is repeated, which is safe as both writes are idempotent.
func OnNodeConfigUploaded(ctx *rmngctx.RmngContext, node Node) error {
	if err := invoke(ctx, node, transport.HookNodeConfigUploaded, NodeConfigUploadedEvent{Node: node}); err != nil {
		return rmerror.NewRMError(err, "failed to invoke the node-config-uploaded hook; upload the config again")
	}
	return nil
}

// OnNodeLeftGroup invokes the node-left-group hook of the roles and plugin the removed row named, best effort, since the removal has already happened.
func OnNodeLeftGroup(ctx *rmngctx.RmngContext, nodeID string, old group_node_db.NodesGroups) {
	if old.Group == "" {
		return
	}
	node := Node{NodeID: nodeID, CloudTransport: old.CloudTransport, Roles: old.Roles}
	invokeBestEffort(ctx, node, transport.HookNodeLeftGroup, NodeLeftGroupEvent{Node: node, OldGroupID: old.Group, Alias: old.Alias})
}

// OnNodeRolesChanged invokes the node-roles-changed hook of the node's previous roles and plugin, best effort, since the claim that changed them has already happened.
func OnNodeRolesChanged(ctx *rmngctx.RmngContext, old Node) {
	invokeBestEffort(ctx, old, transport.HookNodeRolesChanged, NodeRolesChangedEvent{Node: old})
}

// OnNodeDisconnected invokes the node-disconnected hook of the node's roles and plugin, best effort, since the session has already ended.
func OnNodeDisconnected(ctx *rmngctx.RmngContext, node Node, presence transport.PresenceEvent) {
	invokeBestEffort(ctx, node, transport.HookNodeDisconnected, NodeDisconnectedEvent{Node: node, PresenceEvent: presence})
}

// invokeBestEffort logs a failed invoke instead of returning it, as the change it reports cannot be undone.
func invokeBestEffort(ctx *rmngctx.RmngContext, node Node, hook transport.Hook, payload any) {
	if err := invoke(ctx, node, hook, payload); err != nil {
		rlog.Warn(ctx.Context).Err(err).Str("hook", string(hook)).Str("node_id", node.NodeID).Str("transport", node.CloudTransport).Strs("roles", node.Roles).Msg("failed to invoke a lifecycle hook")
	}
}

// invoke tries every hook before returning the first failure, so one role's failure does not hide the event from the others.
func invoke(ctx *rmngctx.RmngContext, node Node, hook transport.Hook, payload any) error {
	var firstErr error
	call := func(name string) {
		if err := invokeHook(ctx, name, hook, payload); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	roles := node.roles()
	for _, role := range roles {
		call(role)
	}
	if node.isPlugin() && !slices.Contains(roles, node.CloudTransport) && pluginListsHook(node.CloudTransport, hook) {
		call(node.CloudTransport)
	}
	return firstErr
}

// pluginListsHook saves an invoke for a plugin whose Hooks() does not list hook.
func pluginListsHook(name string, hook transport.Hook) bool {
	pluginTransport, err := transport.Get(name)
	return err == nil && slices.Contains(pluginTransport.Hooks(), hook)
}

func invokeHook(ctx *rmngctx.RmngContext, name string, hook transport.Hook, payload any) error {
	fnName, err := FunctionName(name, hook)
	if err != nil {
		return rmerror.NewRMError(err, "node "+name+" names no lifecycle hook")
	}
	err = lambdautil.InvokeAsync(ctx.Context, fnName, payload)
	if lambdautil.IsNotDeployed(err) {
		// No level, so a plugin deployed under the wrong name shows in the log under the Error-only log level.
		rlog.Log(ctx.Context).Str("hook", fnName).Msg("lifecycle hook not deployed; event dropped")
		return nil
	}
	if err != nil {
		return rmerror.NewRMError(err, "failed to invoke "+fnName)
	}
	return nil
}
