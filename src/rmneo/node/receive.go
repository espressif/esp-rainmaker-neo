// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/iotutil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/lambdautil"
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

// ReceiveParams writes what a node sent: reported embeds ReportedOrDesiredShadow, so a plugin can add its own fields beside "params"; indexed goes to iparams with online=true. Set the node's groups first, or naming the shadow costs a read.
func (n *Node) ReceiveParams(rmngCtx *rmngctx.RmngContext, reported any, indexed map[string]interface{}) error {
	writes := []func() error{func() error { return n.WriteReportedState(rmngCtx, reported) }}
	if len(indexed) > 0 {
		writes = append(writes, func() error {
			return n.WriteToIndexedReportedShadow(rmngCtx, ReportedOrDesiredShadow{Params: indexed, Online: utils.Ptr(true)})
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
