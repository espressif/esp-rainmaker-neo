// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	iotdatatypes "github.com/aws/aws-sdk-go-v2/service/iotdataplane/types"
	"github.com/aws/aws-sdk-go-v2/service/iotwireless"
	"github.com/aws/aws-sdk-go-v2/service/iotwireless/types"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	paramsservice "github.com/espressif/esp-rainmaker-neo/src/rmneo/service/params"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/codec"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/parallel"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

var (
	errUnsendable = errors.New("parameter cannot be sent over this radio")
	// errNotForShadow: the shadow half is more than a shadow can take, by its size or its depth.
	errNotForShadow = errors.New("value cannot be written to the shadow")
	errNotParamMap  = errors.New("write is not a map of device to parameter map")
)

var errNotNode = errors.New("the to-node context does not act as a node")

// ToNode turns a write for a Sidewalk node into a message on the radio, and its in-cloud params into a shadow write (docs/en/specs/sidewalk.md section 9).
func (Transport) ToNode(rctx *rmngctx.RmngContext, msg transport.ToNodeMessage) error {
	if msg.Kind == transport.ToNodeFromCloud {
		rlog.Warn(rctx).Msg("Dropped a from_cloud: a Sidewalk node takes none")
		return nil
	}
	return send(rctx, msg)
}

// send applies a write; a group control message is the message as published, from which the node's own write is derived.
func send(rctx *rmngctx.RmngContext, msg transport.ToNodeMessage) error {
	nodeID := msg.NodeID
	sidewalkNode, ok := rctx.Accessor.(*node.Node)
	if !ok {
		return rmerror.NewRMError(errNotNode, "failed to read the node to write its shadow")
	}
	isControl := msg.Kind == transport.ToNodeGroupControl
	params := msg.Payload

	details, nodeCfg, keys, err := sidewalk.LoadNodeConfig(rctx, nodeID)
	if err != nil && !errors.Is(err, sidewalk.ErrNoUsableConfig) {
		return err
	}
	// The group row named Sidewalk; a Wi-Fi re-claim since moves the record first.
	if details == nil || details.CloudTransport() != Name {
		rlog.Warn(rctx).Msg("Dropped a to-node message for a node whose record names another transport")
		return nil
	}
	wirelessDeviceID := details.Alias(Alias)
	if wirelessDeviceID == "" {
		rlog.Warn(rctx).Msg("Refused a to-node message for a node with no wireless device yet")
		return nil
	}
	rctx.EnrichLogger("wireless_device_id", wirelessDeviceID)
	if err != nil {
		// Every group command repeats this for a member between association and its config upload, so it is not an error there.
		if isControl && errors.Is(err, sidewalk.ErrNoConfig) {
			rlog.Warn(rctx).Err(err).Msg("Skipped a group control message for a node with no stored config")
			return nil
		}
		rlog.Error(rctx).Err(err).Msg("Refused a to-node message for a node with no usable stored config")
		return nil
	}
	if isControl {
		params = nodeCfg.ParamsForControl(msg.Payload)
		if params == nil {
			rlog.Debug(rctx).Msg("Skipped a group control message that addresses none of the node's devices")
			return nil
		}
	}
	// Repair rewrites values only, never keys, so an undeclared param still refuses the whole write.
	payload, repaired := paramsservice.Repair(*nodeCfg, params)
	if len(repaired) > 0 {
		rctx.EnrichLogger("params_repaired", strings.Join(repaired, ","))
	}
	if violations := nodeCfg.ValidateParams(payload); len(violations) > 0 {
		rlog.Error(rctx).Str("violations", config.ViolationsMessage(nodeID, violations)).Msg("Refused a to-node message the node's config does not allow")
		return nil
	}

	// What reaches the shadow or the radio is judged as a reported state is: declared, not null, of its declared type, and not the notify key.
	writes, err := paramMaps(payload)
	if err == nil {
		err = nodeCfg.CheckReported(writes)
	}
	if err != nil {
		rlog.Error(rctx).Err(err).Msg("Refused a to-node message the node's config does not allow")
		return nil
	}
	inCloud, entries, err := split(keys, writes)
	if err != nil {
		// A write the encoding cannot carry is refused rather than partly applied: sending half of it would leave the device in a state the caller did not ask for and would never learn about.
		rlog.Error(rctx).Err(err).Msg("Refused a to-node message that cannot be applied whole")
		return nil
	}
	if len(inCloud) == 0 && len(entries) == 0 {
		rlog.Warn(rctx).Msg("Discarded a to-node message carrying no parameters")
		return nil
	}
	// Checked before the send, so a shadow half no shadow can hold never leaves the radio half applied alone.
	if err := fitsShadow(inCloud); err != nil {
		rlog.Error(rctx).Err(err).Msg("Refused a to-node message whose shadow half a shadow cannot hold")
		return nil
	}

	// Encode before touching the shadow, so a write that is refused here applies nothing -- not even its shadow half.
	var frame []byte
	if len(entries) > 0 {
		if frame, err = codec.EncodeFrame(entries); err != nil {
			rlog.Error(rctx).Err(err).Msg("Refused a to-node message that could not be encoded")
			return nil
		}
		if len(frame) > longRangeMTU {
			// Multi-frame messages are not supported, so the write is refused rather than truncated.
			rlog.Error(rctx).Int("bytes", len(frame)).
				Msg("Refused a to-node message larger than one long-range message")
			return nil
		}
	}

	// The radio half first, so a send IoT Wireless refuses applies nothing, not even the shadow half.
	sent := false
	if len(entries) > 0 {
		if sent, err = sendFrame(rctx, wirelessDeviceID, frame, len(entries), seqFor(msg.SentAt, frame)); err != nil || !sent {
			return err
		}
	}
	if len(inCloud) > 0 {
		if err := writeShadowHalf(rctx, sidewalkNode, nodeCfg, inCloud); err != nil {
			if sent {
				// Not retried, since a retry would send the frame again.
				rlog.Error(rctx).Err(err).Msg("Sent a Sidewalk to-node message but could not write its shadow half")
				return nil
			}
			if refusedForContent(err) {
				// The shadow as a whole outgrew AWS's limits; the same write fails every time, so it is not retried.
				rlog.Error(rctx).Err(err).Msg("Refused a to-node message whose shadow half the shadow does not take")
				return nil
			}
			return err
		}
	}
	return nil
}

// writeShadowHalf writes the parameters the cloud holds to the params shadow and, for the ones the config declares indexed, to iparams too: the device never sends these back, so this is the only writer either shadow has for them.
func writeShadowHalf(rctx *rmngctx.RmngContext, sidewalkNode *node.Node, cfg *config.NodeCfg, inCloud map[string]interface{}) error {
	writes := []func() error{func() error {
		return sidewalkNode.WriteToReportedShadow(rctx, node.ReportedOrDesiredShadow{Params: inCloud})
	}}
	if indexed := indexedOf(cfg, inCloud); len(indexed) > 0 {
		writes = append(writes, func() error {
			return sidewalkNode.WriteToIndexedReportedShadow(rctx, node.ReportedOrDesiredShadow{Params: indexed})
		})
	}
	_, _, _, err := parallel.ProcessParallel(rctx.Context, writes, func(_ context.Context, write func() error) (struct{}, error) { return struct{}{}, write() })
	return err
}

// indexedOf is the subset of params the config declares indexed.
func indexedOf(cfg *config.NodeCfg, params map[string]interface{}) map[string]interface{} {
	indexed := map[string]interface{}{}
	for device, raw := range params {
		for param, value := range raw.(map[string]interface{}) {
			if declared, ok := cfg.FindParam(device, param); !ok || !declared.IsIndexed() {
				continue
			}
			mirror, ok := indexed[device].(map[string]interface{})
			if !ok {
				mirror = map[string]interface{}{}
				indexed[device] = mirror
			}
			mirror[param] = value
		}
	}
	return indexed
}

// AWS caps one shadow document at 8 KB and its reported section at 8 levels.
const (
	shadowDocLimit   = 8 * 1024
	shadowDepthLimit = 8
)

// fitsShadow checks the update alone, as the rest of the shadow's size is known only to the write itself (refusedForContent).
func fitsShadow(inCloud map[string]interface{}) error {
	if len(inCloud) == 0 {
		return nil
	}
	reported := map[string]interface{}{"params": inCloud}
	doc, err := json.Marshal(map[string]interface{}{"state": map[string]interface{}{"reported": reported}})
	if err != nil {
		return rmerror.NewRMError(errors.Join(errNotForShadow, err), "the shadow half does not encode")
	}
	if len(doc) > shadowDocLimit {
		return rmerror.NewRMError(errNotForShadow, fmt.Sprintf("the shadow half is %d bytes, over the %d a shadow document holds", len(doc), shadowDocLimit))
	}
	if levels := depth(reported); levels > shadowDepthLimit {
		return rmerror.NewRMError(errNotForShadow, fmt.Sprintf("the shadow half is %d levels deep, over the %d a shadow allows", levels, shadowDepthLimit))
	}
	return nil
}

// depth counts nested objects and arrays, as AWS counts levels in a shadow's reported section; an array counts too, which can only refuse early.
func depth(value interface{}) int {
	var children []interface{}
	switch container := value.(type) {
	case map[string]interface{}:
		for _, child := range container {
			children = append(children, child)
		}
	case []interface{}:
		children = container
	default:
		return 0
	}
	deepest := 0
	for _, child := range children {
		deepest = max(deepest, depth(child))
	}
	return 1 + deepest
}

// refusedForContent says whether AWS refused a shadow write or publish for its content, which no retry fixes.
func refusedForContent(err error) bool {
	var tooLarge *iotdatatypes.RequestEntityTooLargeException
	var invalid *iotdatatypes.InvalidRequestException
	return errors.As(err, &tooLarge) || errors.As(err, &invalid)
}

// sendAttempts spreads a burst, such as a group command's, over up to 15 s of SDK backoff, inside the function's 30 s: AWS takes 10 of these calls a second per account.
const sendAttempts = 5

// sendFrame hands one frame to IoT Wireless and says whether it was sent, with an error only for a failure a retry could fix.
func sendFrame(rctx *rmngctx.RmngContext, wirelessDeviceID string, frame []byte, params int, seq int32) (bool, error) {
	_, err := awscommon.GetIoTWirelessClient().SendDataToWirelessDevice(rctx.Context,
		&iotwireless.SendDataToWirelessDeviceInput{
			Id:          aws.String(wirelessDeviceID),
			PayloadData: aws.String(base64.StdEncoding.EncodeToString(frame)),
			// Unacknowledged: the device's from-node message with the value it applied is the confirmation.
			TransmitMode: aws.Int32(0),
			// Required although every field in it is optional: without it the API answers 400 "Please input Wireless Metadata".
			WirelessMetadata: &types.WirelessMetadata{
				Sidewalk: &types.SidewalkSendDataToDevice{
					// TODO: Amazon's type for a to-node message is SET; NOTIFY is what the firmware decodes today.
					MessageType: types.MessageTypeCustomCommandIdNotify,
					Seq:         aws.Int32(seq),
				},
			},
		}, func(o *iotwireless.Options) { o.RetryMaxAttempts = sendAttempts })
	if err != nil {
		// Two failures a retry cannot fix, so they are not returned: Lambda retries any returned error and then parks the event in the on-failure queue.
		var missing *types.ResourceNotFoundException
		var invalid *types.ValidationException
		if errors.As(err, &missing) {
			// The record outlived its wireless device; the node's next claim mints another.
			rlog.Error(rctx).Err(err).Msg("Dropped a to-node message: its wireless device no longer exists")
			return false, nil
		}
		if errors.As(err, &invalid) {
			// Sending a request shape the service refuses again changes nothing, so it is logged loudly and dropped.
			rlog.Error(rctx).Err(err).Msg("Dropped a to-node message the service rejected as invalid")
			return false, nil
		}
		// Throttling, a 5xx, a timeout: exactly what a retry is for.
		return false, rmerror.NewRMError(err, "failed to send to the wireless device")
	}

	// Sent means IoT Wireless accepted the message, not that the device received it.
	rlog.Debug(rctx).Int("bytes", len(frame)).Int("params", params).Int32("seq", seq).
		Msg("Sent a Sidewalk to-node message")
	return true, nil
}

// seqFor derives Seq from the rule's send time and the frame, so a retry repeats it while the device's Sidewalk stack, which drops a recent repeat, still takes every new message. The frame's checksum tells apart two writes of one instant, bar a 1 in 16384 chance.
func seqFor(sentAt time.Time, frame []byte) int32 {
	if sentAt.IsZero() {
		return 0
	}
	// 10 ms steps: 16384 of them wrap every 163.84 s, longer than ToNodeMaxAge, so the same frame sent again is always a new Seq.
	return int32((sentAt.UnixMilli()/10 + int64(crc32.ChecksumIEEE(frame))) % seqRange)
}

// seqRange bounds Seq, which IoT Wireless takes from 0 to 16383.
const seqRange = 16384

// longRangeMTU sizes every message for the narrowest link, as the cloud cannot choose the link.
const longRangeMTU = 19

// paramMaps is payload as {device: {param: value}}, the one shape a write has.
func paramMaps(payload map[string]interface{}) (map[string]map[string]interface{}, error) {
	writes := make(map[string]map[string]interface{}, len(payload))
	for device, raw := range payload {
		params, ok := raw.(map[string]interface{})
		if !ok {
			return nil, rmerror.NewRMError(errNotParamMap, fmt.Sprintf("device %q", device))
		}
		writes[device] = params
	}
	return writes, nil
}

// split fails the whole write for a travelling parameter with no code, so the device is never left half written.
func split(keys codec.KeyTable, writes map[string]map[string]interface{}) (map[string]interface{}, []codec.Entry, error) {
	inCloud := map[string]interface{}{}
	var entries []codec.Entry
	for device, params := range writes {
		for param, value := range params {
			if entry, known := keys.Lookup(device, param); known {
				entry.Value = value
				entries = append(entries, entry)
				continue
			}
			if !keys.StaysInCloud(device, param) {
				return nil, nil, rmerror.NewRMError(errUnsendable, fmt.Sprintf("%s.%s has no code", device, param))
			}
			if inCloud[device] == nil {
				inCloud[device] = map[string]interface{}{}
			}
			inCloud[device].(map[string]interface{})[param] = value
		}
	}
	return inCloud, entries, nil
}
