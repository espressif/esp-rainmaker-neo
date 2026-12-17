// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Lambda rmng-group-control: the action of a broadcasting plugin's group and subgroup control rules. A direct node hears the broadcast itself; a plugin node cannot, so this hands the device-type-addressed control message to each plugin member through its plugin's SendGroupControl, with the member's row and the time the message was published; the plugin derives the member's own params from its config. A plugin therefore implements unicast sending only. Only the members whose hand-off failed are tried again, in this invocation: retrying the event would hand the write again to every member already reached, each a billed send.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/lambda"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/parallel"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// ControlEvent is what a plugin's group control rules pass (cdk/utils/transport_plugin.py):
//
//	SELECT topic() as topic, timestamp() as sent_at, '<name>' as cloud_transport, * as payload FROM 'rainmaker/nodes/groups/+/control'
//	SELECT topic() as topic, timestamp() as sent_at, '<name>' as cloud_transport, * as payload FROM 'rainmaker/nodes/groups/+/subgroups/+/control'
type ControlEvent struct {
	transport.ToNodeEvent
	CloudTransport string `json:"cloud_transport"`
}

// memberAttempts is how often a member's hand-off is tried before it is given up and logged.
const memberAttempts = 3

// memberBackoff grows with each try; a variable so tests need not wait.
var memberBackoff = 200 * time.Millisecond

func handleControl(ctx context.Context, raw json.RawMessage) error {
	var event ControlEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		rlog.Error(ctx).Err(err).Msg("Dropped a malformed group control event")
		return nil
	}
	groupID, subgroupID, err := ParseControlTopic(event.Topic)
	if err != nil {
		rlog.Error(ctx).Err(err).Msg("Dropped a group control event on a topic this function does not own")
		return nil
	}
	// The rule's constant, so only a deployed plugin's name arrives; a built-in's members hear the broadcast themselves.
	if _, err := transport.Get(event.CloudTransport); err != nil || transport.IsBuiltIn(event.CloudTransport) {
		rlog.Error(ctx).Str("transport", event.CloudTransport).Msg("Dropped a group control event for a transport no plugin serves")
		return nil
	}
	if len(event.Payload) == 0 {
		rlog.Warn(ctx).Str("group_id", groupID).Msg("Dropped an empty group control message")
		return nil
	}
	// A rule is a trusted process boundary: the publisher's session policy already bound it to this group.
	rctx := rmngctx.NewRmngContextWithCtx(ctx, utils.NewSystemActor())
	rctx.EnrichLogger("group_id", groupID)
	rctx.EnrichLogger("transport", event.CloudTransport)
	if subgroupID != "" {
		rctx.EnrichLogger("subgroup_id", subgroupID)
	}

	members, err := pluginMembers(rctx, groupID, subgroupID, event.CloudTransport)
	if err != nil {
		return err
	}
	if len(members) == 0 {
		return nil
	}
	rlog.Debug(rctx).Int("members", len(members)).Msg("Handing a group control message to the plugin's members")
	pending := members
	for attempt := 1; ; attempt++ {
		_, failed, _, err := parallel.ProcessParallel(rctx.Context, pending, func(_ context.Context, member *node.Node) (struct{}, error) {
			return struct{}{}, writeTo(rctx, event, member)
		})
		if err == nil {
			return nil
		}
		if attempt == memberAttempts {
			rlog.Error(rctx).Err(err).Int("failed", len(failed)).Int("members", len(members)).Msg("Gave up handing a group control message to some members; the others were reached")
			return nil
		}
		pending = failed
		time.Sleep(memberBackoff * time.Duration(attempt))
	}
}

// pluginMembers are the group's, or the subgroup's, nodes whose row names cloudTransport. One query; no registry read, since the rule already named the plugin.
func pluginMembers(rctx *rmngctx.RmngContext, groupID, subgroupID, cloudTransport string) ([]*node.Node, error) {
	nodes, subgroups, err := group.GetGroupNodes(rctx, groupID)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to list the group's nodes")
	}
	rows := nodes
	if subgroupID != "" {
		rows = subgroups[subgroupID]
	}
	var members []*node.Node
	for nodeID, row := range rows {
		if row.CloudTransport != cloudTransport {
			continue
		}
		member := node.NewNode(nodeID)
		member.SetNodesGroups(row.ToNodesGroups())
		members = append(members, member)
	}
	return members, nil
}

// writeTo hands the member the control message; its to-node Lambda reads the member's record anyway, so it derives the member's own params from its config there.
func writeTo(rctx *rmngctx.RmngContext, event ControlEvent, member *node.Node) error {
	var sentAt time.Time
	if event.SentAt != 0 {
		sentAt = time.UnixMilli(event.SentAt)
	}
	return member.SendGroupControl(rctx, event.Payload, sentAt)
}

// ParseControlTopic pulls the group and subgroup out of a control topic: "rainmaker/nodes/groups/g1/control" -> ("g1", ""); "rainmaker/nodes/groups/g1/subgroups/s1/control" -> ("g1", "s1").
func ParseControlTopic(topic string) (groupID, subgroupID string, err error) {
	parts := strings.Split(topic, "/")
	if len(parts) >= 5 && parts[0] == "rainmaker" && parts[1] == "nodes" && parts[2] == "groups" && parts[3] != "" {
		if len(parts) == 5 && parts[4] == "control" {
			return parts[3], "", nil
		}
		if len(parts) == 7 && parts[4] == "subgroups" && parts[5] != "" && parts[6] == "control" {
			return parts[3], parts[5], nil
		}
	}
	return "", "", fmt.Errorf("not a group control topic: %q", topic)
}

func main() {
	lambda.Start(handleControl)
}
