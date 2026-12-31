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
	"net/http"
	"os"
	"time"

	iotdatatypes "github.com/aws/aws-sdk-go-v2/service/iotdataplane/types"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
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

// ruleEvent carries the rule's topic() beside the message, which is under the name the rule selects it as, so a message cannot supply its own topic.
type ruleEvent struct {
	Topic    string        `json:"topic"`
	FromNode fromNodeEvent `json:"from_node"`
	Location locationEvent `json:"location"`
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
	event, ok := readRuleEvent(ctx, raw, sidewalk.FromNodeTopicEnv)
	if !ok {
		return nil
	}
	msg := event.FromNode
	rctx := deviceContext(ctx, msg.WirelessDeviceID)
	frame, err := decodePayload(msg.PayloadData)
	if err != nil {
		rlog.Error(rctx).Err(err).Msg("Discarded a Sidewalk from-node message whose payload is not base64")
		return nil
	}
	sentAt, ok := sendTime(rctx, msg.WirelessMetadata.Sidewalk.Timestamp, "from-node message")
	if !ok {
		return nil
	}
	sender, err := findSender(rctx, msg.WirelessDeviceID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to find the node of the wireless device")
	}
	if sender == nil {
		return nil
	}
	decoded, err := decode(sender.nodeDetails, frame)
	if errors.Is(err, sidewalk.ErrInvalidConfig) {
		rlog.Error(rctx).Err(err).Msg("Discarded a Sidewalk from-node message for a node whose config builds no key table")
		return nil
	}
	if err != nil {
		// Firmware that has moved beyond its stored config lands here too.
		rlog.Error(rctx).Err(err).Msg("Discarded a Sidewalk from-node message that could not be decoded")
		return nil
	}

	params := clearPosition(&decoded.nodeCfg, decoded.params)
	// A Sidewalk node raises no presence event, so each from-node message marks it online; this also covers a node the config hook never marked.
	fullParamsState := fromNode{
		ReportedOrDesiredShadow: node.ReportedOrDesiredShadow{Params: params, Online: utils.Ptr(true)},
		Sidewalk:                linkFromNode{SentAt: sentAt.UnixMilli(), Link: msg.WirelessMetadata.Sidewalk.LinkType},
	}
	written, err := sender.receive(received{nodeCfg: decoded.nodeCfg, params: params, sentAt: sentAt, online: fullParamsState.Online, fullParamsState: fullParamsState})
	if err != nil {
		return rmerror.NewRMError(err, "failed to receive the from-node message")
	}
	if !written {
		return nil
	}
	if len(decoded.skipped) > 0 {
		rlog.Debug(rctx).Uints8("skipped_ids", decoded.skipped).Int("params", len(decoded.params)).Msg("Wrote a Sidewalk from-node message, skipping ids the stored config does not give")
		return nil
	}
	rlog.Debug(rctx).Str("link_type", fullParamsState.Sidewalk.Link).Int("params", len(decoded.params)).Msg("Wrote a Sidewalk from-node message to the node shadow")
	return nil
}

// readRuleEvent discards an event not published on the destination topic, as the rule is also reachable through Basic Ingest and only IoT Wireless publishes on that topic; ok is false for one discarded, already logged.
func readRuleEvent(ctx context.Context, raw json.RawMessage, topicEnv string) (event ruleEvent, ok bool) {
	if err := json.Unmarshal(raw, &event); err != nil {
		rlog.Warn(ctx).Err(err).Msg("Discarded a malformed Sidewalk rule event")
		return event, false
	}
	if event.Topic == "" || event.Topic != os.Getenv(topicEnv) {
		rlog.Warn(ctx).Str("topic", event.Topic).Msg("Discarded a Sidewalk rule event not published on the destination topic")
		return event, false
	}
	return event, true
}

func deviceContext(ctx context.Context, wirelessDeviceID string) *rmngctx.RmngContext {
	rctx := rmngctx.NewRmngContextWithCtx(ctx, utils.NewSystemActor())
	rctx.EnrichLogger("external_id", wirelessDeviceID)
	return rctx
}

// sendTime takes now for an unreadable stamp; ok is false, logged, for one beyond maxClockSkew, a bad clock that would read as the newest message for as long as it lasts.
func sendTime(rctx *rmngctx.RmngContext, stamp, what string) (sentAt time.Time, ok bool) {
	sentAt, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		rlog.Warn(rctx).Err(err).Msgf("Sidewalk %s carried no usable send time; treating it as current", what)
		return time.Now(), true
	}
	if sentAt.After(time.Now().Add(maxClockSkew)) {
		rlog.Warn(rctx).Str("sent_at", sentAt.Format(time.RFC3339)).Msgf("Discarded a Sidewalk %s stamped implausibly far in the future", what)
		return time.Time{}, false
	}
	return sentAt, true
}

// sender is the node a message came from, its record, and a context acting as it.
type sender struct {
	ctx         *rmngctx.RmngContext
	node        *node.Node
	nodeDetails *node_details_db.NodeDetails
}

// findSender returns nil, already logged, when the message names no device, or no group row or more than one names it.
func findSender(rctx *rmngctx.RmngContext, wirelessDeviceID string) (*sender, error) {
	if wirelessDeviceID == "" {
		rlog.Warn(rctx).Msg("Discarded a Sidewalk message carrying no wireless device id")
		return nil, nil
	}
	sidewalkNode, err := node.GetNodeByAlias(rctx, Name, wirelessDeviceID)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to find the node of the wireless device")
	}
	if sidewalkNode == nil {
		return nil, nil
	}
	nodeCtx := rmngctx.NewRmngContextWithCtx(rctx.Context, sidewalkNode)
	nodeDetails, err := node_details_db.NewNodeDetailsDB(nodeCtx).GetNodeDetails(sidewalkNode.ThingName)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to read the node's record")
	}
	return &sender{ctx: nodeCtx, node: sidewalkNode, nodeDetails: nodeDetails}, nil
}

// received is a message from or about a node, as core takes it.
type received struct {
	nodeCfg config.NodeCfg
	params  map[string]interface{}
	sentAt  time.Time
	// online is the flag iparams take; nil leaves it as it is.
	online *bool
	// fullParamsState is params as the params shadow takes them, with the online flag and any Sidewalk fields.
	fullParamsState any
}

// receive returns written false, already logged, for a message IoT Core refuses or denies, which fails the same way on every retry.
func (s *sender) receive(msg received) (written bool, err error) {
	// A radio cannot receive its trigger set, so core evaluates it, before the write changes the shadow its flips are told from.
	err = s.node.ReceiveTriggers(s.ctx, msg.nodeCfg, msg.params, s.nodeDetails)
	if refusedForContent(err) || denied(err) {
		// No retry changes it, so only the results are dropped and the params are still written.
		rlog.Warn(s.ctx).Err(err).Msg("Dropped trigger results IoT Core refuses")
		err = nil
	}
	if err == nil {
		err = s.node.ReceiveParams(s.ctx, msg.fullParamsState, indexedOf(&msg.nodeCfg, msg.params), msg.online)
	}
	if err == nil {
		// A radio has no ts topic, so core publishes the points its firmware would.
		err = s.node.ReceiveTimeseries(s.ctx, msg.nodeCfg, msg.params, msg.sentAt)
	}
	if refusedForContent(err) || denied(err) {
		rlog.Warn(s.ctx).Err(err).Msg("Discarded a Sidewalk message whose shadow write or publish IoT Core refuses")
		return false, nil
	}
	if err != nil {
		return false, rmerror.NewRMError(err, "failed to receive the node's params")
	}
	return true, nil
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

// decodedFrame is a from-node frame read against the node's stored config, which it keeps for ReceiveTimeseries.
type decodedFrame struct {
	nodeCfg config.NodeCfg
	params  map[string]interface{}
	skipped []uint8
}

// decode skips ids the stored config does not give rather than failing the frame, since real firmware sends more than its stored config declares.
func decode(nodeDetails *node_details_db.NodeDetails, frame []byte) (decodedFrame, error) {
	nodeCfg, keys, err := sidewalk.NodeConfig(nodeDetails)
	if err != nil {
		return decodedFrame{}, rmerror.NewRMError(err, "failed to read the node's stored config")
	}

	decoded, err := codec.DecodeFromNode(frame, keys)
	if err != nil {
		return decodedFrame{}, rmerror.NewRMError(err, "failed to decode the frame")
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
	return decodedFrame{nodeCfg: *nodeCfg, params: params, skipped: decoded.Skipped}, nil
}

// denied says whether IoT Core refused the Lambda's own permissions, which no retry fixes.
func denied(err error) bool {
	var unauthorized *iotdatatypes.UnauthorizedException
	var resp interface{ HTTPStatusCode() int }
	return errors.As(err, &unauthorized) || (errors.As(err, &resp) && resp.HTTPStatusCode() == http.StatusForbidden)
}
