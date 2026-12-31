// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/iotutil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/lambdautil"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/timeseries_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/parallel"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// Python twin: FUNCTION_NAMES['NODE_CONN'].
const ConnectionFunctionName = "rmng-node-conn"

// Python twin: IOT_RULE_NAMES['NODE_TS_BATCH'].
const TimeseriesBatchRuleName = "node_ts_batch_rule"

// Python twin: IOT_RULE_NAMES['NODE_NOTIFY'].
const notifyRuleName = "node_notify_rule"

// MQTT_Node.yaml timeseriesBatchMessage.
const maxPointsPerMessage = 100

// The stream processor fails its whole batch on a value it cannot read as a number.
var aggregatedDataTypes = map[string]bool{config.DataTypeBool: true, config.DataTypeInt: true, config.DataTypeFloat: true}

// Presence is a node's connectivity as a plugin learns it, for a node that holds no MQTT session of its own.
type Presence struct {
	Online           bool
	DisconnectReason string
	// Data goes to iparams' reported "data" when online; nil leaves it alone.
	Data *Data
}

type triggerResult struct {
	ID    string `json:"id"`
	Value bool   `json:"value"`
}

// operator is a trigger's comparison, as firmware names it (automation.c).
type operator string

const (
	opEq operator = "eq"
	opNe operator = "ne"
	opGt operator = "gt"
	opLt operator = "lt"
	opGe operator = "ge"
	opLe operator = "le"
)

// matches reads a three-way comparison of reported against the trigger's value.
func (op operator) matches(comparison int) bool {
	switch op {
	case opEq:
		return comparison == 0
	case opNe:
		return comparison != 0
	case opGt:
		return comparison > 0
	case opLt:
		return comparison < 0
	case opGe:
		return comparison >= 0
	case opLe:
		return comparison <= 0
	}
	return false
}

// nodeTrigger is one entry of a node's trigger details: {"id": "<node>~<automation>~<rand>", "path": "Light.Power", "operator": "eq", "value": true, "retrigger": false}; an absent enabled means enabled, as firmware reads it.
type nodeTrigger struct {
	ID                string      `json:"id"`
	Enabled           *bool       `json:"enabled"`
	Path              string      `json:"path"`
	Operator          operator    `json:"operator"`
	TriggerParamValue interface{} `json:"value"`
	Retrigger         bool        `json:"retrigger"`
}

// ReceiveTriggers publishes the trigger results firmware would report for params, for a node whose device cannot receive its trigger details, from those in its node details, which the caller already read; call it before the shadow write, which changes the shadow a flip is told from.
func (n *Node) ReceiveTriggers(rmngCtx *rmngctx.RmngContext, nodeCfg config.NodeCfg, params map[string]interface{}, nodeDetails *node_details_db.NodeDetails) error {
	triggers := enabledTriggers(rmngCtx, nodeDetails)
	if len(triggers) == 0 {
		return nil
	}
	results := evaluateTriggers(triggers, nodeCfg, params)
	if len(results) == 0 {
		return nil
	}
	shadow, err := n.ReadFromReportedShadow(rmngCtx)
	if err != nil {
		return rmerror.NewRMError(err, "failed to read the node's reported params")
	}
	results = resultsToPublish(triggers, nodeCfg, shadow.Params, results)
	if len(results) == 0 {
		return nil
	}
	groups, err := n.GetNodesGroups(rmngCtx)
	if err != nil {
		return rmerror.NewRMError(err, "failed to read the node's groups")
	}
	topic := iotutil.BasicIngestTopic(notifyRuleName, fmt.Sprintf("rainmaker/nodes/%s/notify/%s", n.ThingName, GroupInfoStr(groups)))
	var payload struct {
		Notify struct {
			Automation struct {
				Trigger []triggerResult `json:"trigger"`
			} `json:"automation"`
		} `json:"notify"`
	}
	payload.Notify.Automation.Trigger = results
	if err := transport.Publish(rmngCtx.Context, topic, payload); err != nil {
		return rmerror.NewRMError(err, "failed to publish trigger results")
	}
	return nil
}

// enabledTriggers reads the enabled triggers in the node's details; none when it holds no trigger details or ones that do not decode, as firmware ignores details it cannot read.
func enabledTriggers(rmngCtx *rmngctx.RmngContext, nodeDetails *node_details_db.NodeDetails) []nodeTrigger {
	stored, err := nodeDetails.GetServiceData("trigger")
	if err != nil || stored == nil {
		return nil
	}
	var triggerDetails struct {
		Triggers []nodeTrigger `json:"triggers"`
	}
	if err := utils.ConvertAnyToAny(stored, &triggerDetails); err != nil {
		rlog.Warn(rmngCtx).Err(err).Msg("Skipped trigger evaluation: the stored trigger details do not decode")
		return nil
	}
	enabled := make([]nodeTrigger, 0, len(triggerDetails.Triggers))
	for _, trigger := range triggerDetails.Triggers {
		if trigger.Enabled == nil || *trigger.Enabled {
			enabled = append(enabled, trigger)
		}
	}
	return enabled
}

// resultsToPublish keeps the results firmware reports against the ones oldParams, the params before the message, give: a flip, a first, or with retrigger one that is true again: oldParams {Power: false} and [{t1 true}] -> [{t1 true}]; oldParams {Power: true} and [{t1 true}] -> [].
func resultsToPublish(triggers []nodeTrigger, nodeCfg config.NodeCfg, oldParams map[string]interface{}, results []triggerResult) []triggerResult {
	oldResults := make(map[string]bool)
	for _, result := range evaluateTriggers(triggers, nodeCfg, oldParams) {
		oldResults[result.ID] = result.Value
	}
	retrigger := make(map[string]bool, len(triggers))
	for _, trigger := range triggers {
		retrigger[trigger.ID] = trigger.Retrigger
	}
	var toPublish []triggerResult
	for _, result := range results {
		oldResult, known := oldResults[result.ID]
		if !known || oldResult != result.Value || (result.Value && retrigger[result.ID]) {
			toPublish = append(toPublish, result)
		}
	}
	return toPublish
}

// evaluateTriggers is firmware's run over one from-node message: every trigger whose param it reports, met or not, skipping one the config or the value does not let it compare: {"Light": {"Power": true}} against Light.Power eq true -> [{t1 true}].
func evaluateTriggers(triggers []nodeTrigger, nodeCfg config.NodeCfg, params map[string]interface{}) []triggerResult {
	var results []triggerResult
	for _, trigger := range triggers {
		device, param, reported, ok := reportedValue(params, trigger.Path)
		if !ok {
			continue
		}
		paramConfig, ok := nodeCfg.FindParam(device, param)
		if !ok {
			continue
		}
		if matched, ok := compare(*paramConfig, trigger.Operator, reported, trigger.TriggerParamValue); ok {
			results = append(results, triggerResult{ID: trigger.ID, Value: matched})
		}
	}
	return results
}

// reportedValue reads path from params, split at the first dot as firmware does: "Light.Power" -> ("Light", "Power", value); "Light.", ".Power", "Light" and a null value are not reported.
func reportedValue(params map[string]interface{}, path string) (device, param string, value interface{}, ok bool) {
	device, param, found := strings.Cut(path, ".")
	if !found || device == "" || param == "" {
		return "", "", nil, false
	}
	values, _ := params[device].(map[string]interface{})
	value = values[param]
	return device, param, value, value != nil
}

// compare applies op to the reported value and the trigger's, both read as the param's data_type; ok is false when either does not read as it or op does not apply to it: eq and ne to bool, int, float and string, the ordered ones to int and float only.
func compare(paramConfig config.NodeCfgDeviceParam, op operator, reported, want interface{}) (matched, ok bool) {
	switch paramConfig.DataType {
	case config.DataTypeInt, config.DataTypeFloat:
		if op != opEq && op != opNe && op != opGt && op != opLt && op != opGe && op != opLe {
			return false, false
		}
	case config.DataTypeBool, config.DataTypeString:
		if op != opEq && op != opNe {
			return false, false
		}
	default:
		return false, false
	}
	reportedOperand, reportedOK := paramConfig.GetParamValue(reported)
	wantOperand, wantOK := paramConfig.GetParamValue(want)
	if !reportedOK || !wantOK {
		return false, false
	}
	switch typed := reportedOperand.(type) {
	case int64:
		return op.matches(cmp.Compare(typed, wantOperand.(int64))), true
	case float32:
		return op.matches(cmp.Compare(typed, wantOperand.(float32))), true
	}
	if reportedOperand == wantOperand {
		return op.matches(0), true
	}
	return op.matches(1), true
}

// ReceiveParams writes what a node sent: fullParamsState embeds ReportedOrDesiredShadow, so a plugin can add its own fields beside "params"; indexed goes to iparams with online, which nil leaves as it is. Set the node's groups first, or naming the shadow costs a read.
func (n *Node) ReceiveParams(rmngCtx *rmngctx.RmngContext, fullParamsState any, indexed map[string]interface{}, online *bool) error {
	writes := []func() error{func() error { return n.WriteReportedState(rmngCtx, fullParamsState) }}
	if len(indexed) > 0 {
		writes = append(writes, func() error {
			return n.WriteToIndexedReportedShadow(rmngCtx, ReportedOrDesiredShadow{Params: indexed, Online: online})
		})
	}
	_, _, _, err := parallel.ProcessParallel(rmngCtx.Context, writes, func(_ context.Context, write func() error) (struct{}, error) { return struct{}{}, write() })
	return err
}

// ReceiveTimeseries publishes the points firmware would, for a node whose device publishes none; sentAt keys each point, so a retry must pass the same one.
func (n *Node) ReceiveTimeseries(rmngCtx *rmngctx.RmngContext, nodeCfg config.NodeCfg, params map[string]interface{}, sentAt time.Time) error {
	points, skipped := timeseriesPoints(nodeCfg, params, sentAt)
	if len(skipped) > 0 {
		rlog.Warn(rmngCtx).Str("node_id", n.ThingName).Strs("skipped_keys", skipped).Msg("Skipped timeseries values the ingest would refuse")
	}
	if len(points) == 0 {
		return nil
	}
	if sentAt.IsZero() {
		return rmerror.NewRMError(nil, "sentAt is required to record timeseries points")
	}
	tz, err := n.ReadTimezone(rmngCtx, nodeCfg)
	if err != nil {
		return rmerror.NewRMError(err, "failed to read the node's timezone")
	}
	for index := range points {
		points[index].Timezone = tz
	}
	groups, err := n.GetNodesGroups(rmngCtx)
	if err != nil {
		return rmerror.NewRMError(err, "failed to read the node's groups")
	}
	topic := iotutil.BasicIngestTopic(TimeseriesBatchRuleName, fmt.Sprintf("rainmaker/nodes/%s/ts/%s/batch", n.ThingName, GroupInfoStr(groups)))
	batches := slices.Collect(slices.Chunk(points, maxPointsPerMessage))
	if _, _, _, err := parallel.ProcessParallel(rmngCtx.Context, batches, func(ctx context.Context, batch []timeseries_db.NodeTimeseriesPayload) (struct{}, error) {
		return struct{}{}, transport.Publish(ctx, topic, timeseries_db.NodeTimeseriesBatch{Data: batch})
	}); err != nil {
		return rmerror.NewRMError(err, "failed to publish timeseries points")
	}
	return nil
}

// timeseriesPoints: {"Sensor": {"Temperature": 23.5}} -> [{k: "Sensor.Temperature", dt: "float", t: sentAt, v: 23.5}]; a value the ingest would refuse is skipped, as one fails the whole batch.
func timeseriesPoints(nodeCfg config.NodeCfg, params map[string]interface{}, sentAt time.Time) (points []timeseries_db.NodeTimeseriesPayload, skipped []string) {
	for device, raw := range params {
		values, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		for param, value := range values {
			if value == nil {
				continue // A null deletes the param, so it is no measurement.
			}
			paramConfig, ok := nodeCfg.FindParam(device, param)
			if !ok || !paramConfig.IsTimeSeries() || !aggregatedDataTypes[paramConfig.DataType] {
				continue
			}
			key := device + "." + param
			encodedValue, err := json.Marshal(value)
			if err != nil {
				skipped = append(skipped, key)
				continue
			}
			if _, err := timeseries_db.ParseValue(paramConfig.DataType, encodedValue); err != nil {
				skipped = append(skipped, key)
				continue
			}
			points = append(points, timeseries_db.NodeTimeseriesPayload{Key: key, DataType: paramConfig.DataType, Timestamp: sentAt.UnixMilli(), Value: encodedValue})
		}
	}
	return points, skipped
}

// ReceivePresence marks the shadows online itself and tells rmng-node-conn of either change, which records the session and writes the shadows of a node gone offline.
func (n *Node) ReceivePresence(rmngCtx *rmngctx.RmngContext, presence Presence) error {
	// Milliseconds, as AWS IoT lifecycle events carry (https://docs.aws.amazon.com/iot/latest/developerguide/life-cycle-events.html).
	event := transport.PresenceEvent{ClientID: n.ThingName, ThingName: n.ThingName, Timestamp: time.Now().UnixMilli()}
	if !presence.Online {
		event.EventType = "disconnected"
		event.DisconnectReason = presence.DisconnectReason
		if err := lambdautil.InvokeAsync(rmngCtx.Context, ConnectionFunctionName, event); err != nil {
			return rmerror.NewRMError(err, "failed to mark the node offline")
		}
		return nil
	}
	event.EventType = "connected"
	online := ReportedOrDesiredShadow{Online: utils.Ptr(true)}
	writes := []func() error{
		func() error { return n.WriteToReportedShadow(rmngCtx, online) },
		func() error {
			return n.WriteToIndexedReportedShadow(rmngCtx, ReportedOrDesiredShadow{Online: online.Online, Data: presence.Data})
		},
		func() error { return lambdautil.InvokeAsync(rmngCtx.Context, ConnectionFunctionName, event) },
	}
	if _, _, _, err := parallel.ProcessParallel(rmngCtx.Context, writes, func(_ context.Context, write func() error) (struct{}, error) { return struct{}{}, write() }); err != nil {
		return rmerror.NewRMError(err, "failed to mark the node online")
	}
	return nil
}
