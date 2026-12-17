// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/codec"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// maxClockSkew is how far ahead of now a device's own send time may be before it is treated as a bad clock rather than a late arrival.
const maxClockSkew = 5 * time.Minute

// sidewalkMetadata is kept because the link a from-node message names is the only signal there is about a device's available room.
type sidewalkMetadata struct {
	SidewalkID  string `json:"SidewalkId"`
	Seq         int64  `json:"Seq"`
	MessageType string `json:"MessageType"`
	CmdExStatus string `json:"CmdExStatus"`
	// Timestamp is written to the shadow as sidewalk.sent_at so a reader can tell a late from-node message from a fresh one.
	Timestamp string `json:"Timestamp"`
	Rssi      int64  `json:"Rssi"`
	LinkType  string `json:"LinkType"`
}

// fromNodeEvent is read by a function rather than rule SQL because only the network-added WirelessDeviceId says which node sent it.
type fromNodeEvent struct {
	PayloadData      string `json:"PayloadData"`
	WirelessDeviceID string `json:"WirelessDeviceId"`
	WirelessMetadata struct {
		Sidewalk sidewalkMetadata `json:"Sidewalk"`
	} `json:"WirelessMetadata"`
}

// ruleEvent carries the rule's topic() beside the message, so a message cannot supply its own topic.
type ruleEvent struct {
	Topic    string        `json:"topic"`
	FromNode fromNodeEvent `json:"from_node"`
}

// linkFromNode is what the shadow carries about the frame behind a from-node message, beside its params.
type linkFromNode struct {
	// SentAt is the device's send time, Unix milliseconds.
	SentAt int64  `json:"sent_at"`
	Link   string `json:"link"`
}

// fromNode is the reported state a from-node message writes: {"params": {...}, "sidewalk": {"sent_at": ..., "link": ...}}.
type fromNode struct {
	node.ReportedOrDesiredShadow
	Sidewalk linkFromNode `json:"sidewalk"`
}

// FromNode turns a message from the radio into a write on the node's shadow (docs/en/specs/sidewalk.md section 8).
func (Transport) FromNode(ctx context.Context, raw json.RawMessage) error {
	var event ruleEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		rlog.Error(ctx).Err(err).Msg("Discarded a malformed Sidewalk from-node message")
		return nil
	}
	// The rule is also reachable through Basic Ingest, and only IoT Wireless publishes on the destination topic.
	if event.Topic == "" || event.Topic != os.Getenv(sidewalk.FromNodeTopicEnv) {
		rlog.Error(ctx).Str("topic", event.Topic).Msg("Discarded a Sidewalk from-node message not published on the destination topic")
		return nil
	}
	msg := event.FromNode
	externalID := msg.WirelessDeviceID
	if externalID == "" {
		rlog.Error(ctx).Msg("Discarded a Sidewalk from-node message carrying no wireless device id")
		return nil
	}
	rctx := rmngctx.NewRmngContextWithCtx(ctx, utils.NewSystemActor())
	rctx.EnrichLogger("external_id", externalID)

	frame, err := decodePayload(msg.PayloadData)
	if err != nil {
		rlog.Error(rctx).Err(err).Msg("Discarded a Sidewalk from-node message whose payload is not base64")
		return nil
	}
	sentAt, err := time.Parse(time.RFC3339, msg.WirelessMetadata.Sidewalk.Timestamp)
	if err != nil {
		rlog.Warn(rctx).Err(err).Msg("Sidewalk from-node message carried no usable send time; treating it as current")
		sentAt = time.Now()
	}
	// A bad device clock, not a late arrival: its sent_at would read as the newest from-node message for as long as it lasts.
	if sentAt.After(time.Now().Add(maxClockSkew)) {
		rlog.Error(rctx).Str("sent_at", sentAt.Format(time.RFC3339)).Msg("Discarded a Sidewalk from-node message stamped implausibly far in the future")
		return nil
	}

	sidewalkNode, err := node.GetNodeByAlias(rctx, Name, externalID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to find the node of the wireless device")
	}
	if sidewalkNode == nil {
		return nil
	}
	nodeCtx := rmngctx.NewRmngContextWithCtx(rctx.Context, sidewalkNode)
	details, err := node_details_db.NewNodeDetailsDB(nodeCtx).GetNodeDetails(sidewalkNode.ThingName)
	if err != nil {
		return rmerror.NewRMError(err, "failed to read the node's record")
	}
	params, indexed, skipped, err := decode(details, frame)
	if errors.Is(err, sidewalk.ErrInvalidConfig) {
		rlog.Error(rctx).Err(err).Msg("Discarded a Sidewalk from-node message for a node whose config builds no key table")
		return nil
	}
	if err != nil {
		// Firmware that has moved beyond its stored config lands here too.
		rlog.Error(rctx).Err(err).Msg("Discarded a Sidewalk from-node message that could not be decoded")
		return nil
	}

	// A Sidewalk node raises no presence event, so each from-node message marks it online; this also covers a node the config hook never marked.
	reported := fromNode{
		ReportedOrDesiredShadow: node.ReportedOrDesiredShadow{Params: params, Online: utils.Ptr(true)},
		Sidewalk:                linkFromNode{SentAt: sentAt.UnixMilli(), Link: msg.WirelessMetadata.Sidewalk.LinkType},
	}
	if err := sidewalkNode.ReceiveParams(nodeCtx, reported, indexed); err != nil {
		if shadowRefused(err) {
			// The same message fails every time, so it is not retried.
			rlog.Error(rctx).Err(err).Msg("Discarded a Sidewalk from-node message the shadow does not take")
			return nil
		}
		return rmerror.NewRMError(err, "failed to write the node's shadow")
	}
	if len(skipped) > 0 {
		rlog.Debug(rctx).Uints8("skipped_ids", skipped).Int("params", len(params)).Msg("Wrote a Sidewalk from-node message, skipping ids the stored config does not give")
		return nil
	}
	rlog.Debug(rctx).Str("link_type", reported.Sidewalk.Link).Int("params", len(params)).Msg("Wrote a Sidewalk from-node message to the node shadow")
	return nil
}

// decodePayload tries hex inside the base64 first because IoT Wireless has been seen sending base64(hex(bytes)) as well as base64(bytes).
func decodePayload(payload string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return nil, err
	}
	if unwrapped, err := hex.DecodeString(string(raw)); err == nil && len(unwrapped) > 0 {
		return unwrapped, nil
	}
	return raw, nil
}

// decode skips ids the stored config does not give rather than failing the frame, since real firmware sends more than its stored config declares.
func decode(details *node_details_db.NodeDetails, frame []byte) (
	map[string]interface{}, map[string]interface{}, []uint8, error,
) {
	nodeCfg, keys, err := sidewalk.NodeConfig(details)
	if err != nil {
		return nil, nil, nil, err
	}

	decoded, err := codec.DecodeFromNode(frame, keys)
	if err != nil {
		return nil, nil, nil, err
	}
	params := map[string]interface{}{}
	for _, entry := range decoded.Entries {
		device, ok := params[entry.Device].(map[string]interface{})
		if !ok {
			device = map[string]interface{}{}
			params[entry.Device] = device
		}
		device[entry.Param] = entry.Value
	}
	indexed := indexedOf(nodeCfg, params)
	return params, indexed, decoded.Skipped, nil
}
