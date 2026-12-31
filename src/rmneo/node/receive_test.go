// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/timeseries_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

var _ = Describe("what a plugin receives for its node", func() {
	var (
		lambdaMock *mock.LambdaMock
		shadows    *mock.IoTDataPlaneMock
		target     *node.Node
		rctx       *rmngctx.RmngContext
		seen       []transport.PresenceEvent
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		lambdaMock = awscommon.GetLambdaClient().(*mock.LambdaMock)
		lambdaMock.InvokeError = nil
		shadows = awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
		seen = nil
		mock.LambdaHandlerMap[node.ConnectionFunctionName] = func(_ context.Context, payload []byte) ([]byte, error) {
			var event transport.PresenceEvent
			Expect(json.Unmarshal(payload, &event)).To(Succeed())
			seen = append(seen, event)
			return nil, nil
		}
		DeferCleanup(func() { delete(mock.LambdaHandlerMap, node.ConnectionFunctionName) })
		target = node.NewNode("plugin-1")
		target.SetNodesGroups(group_node_db.NodesGroups{Group: "g1", CloudTransport: "fake"})
		rctx = rmngctx.NewRmngContextWithNode(context.Background(), target, "plugin-1")
	})

	Describe("ReceivePresence", func() {
		It("online: marks both shadows online and records the session", func() {
			Expect(target.ReceivePresence(rctx, node.Presence{Online: true})).To(Succeed())
			Expect(seen).To(HaveLen(1))
			Expect(seen[0].EventType).To(Equal("connected"))
			Expect(seen[0].ThingName).To(Equal("plugin-1"))
			Expect(string(shadows.Shadows["plugin-1"]["params-g1"])).To(ContainSubstring(`"online":true`))
			Expect(string(shadows.Shadows["plugin-1"]["iparams"])).To(ContainSubstring(`"online":true`))
		})

		It("online: writes the indexed data beside the flag in the one iparams update", func() {
			tags := &node.Data{Device: &node.TagsObj{Tags: map[string]interface{}{"type": "Light"}}}
			Expect(target.ReceivePresence(rctx, node.Presence{Online: true, Data: tags})).To(Succeed())
			Expect(string(shadows.Shadows["plugin-1"]["iparams"])).To(And(ContainSubstring(`"online":true`), ContainSubstring(`"Light"`)))
			Expect(string(shadows.Shadows["plugin-1"]["params-g1"])).NotTo(ContainSubstring(`"Light"`))
		})

		It("offline: hands the connection handler a disconnect with its reason and writes no shadow", func() {
			Expect(target.ReceivePresence(rctx, node.Presence{DisconnectReason: "silent"})).To(Succeed())
			Expect(seen).To(HaveLen(1))
			Expect(seen[0].EventType).To(Equal("disconnected"))
			Expect(seen[0].DisconnectReason).To(Equal("silent"))
			Expect(shadows.Shadows).NotTo(HaveKey("plugin-1"))
		})

		It("fails when the connection handler cannot be reached", func() {
			lambdaMock.InvokeError = errors.New("throttled")
			Expect(target.ReceivePresence(rctx, node.Presence{Online: true})).NotTo(Succeed())
			Expect(target.ReceivePresence(rctx, node.Presence{})).NotTo(Succeed())
		})
	})

	Describe("ReceiveParams", func() {
		It("writes the params shadow and, for indexed params, iparams with the reported online flag", func() {
			reported := node.ReportedOrDesiredShadow{Params: map[string]interface{}{"Light": map[string]interface{}{"Power": true}}, Online: utils.Ptr(true)}
			Expect(target.ReceiveParams(rctx, reported, map[string]interface{}{"Light": map[string]interface{}{"Power": true}}, reported.Online)).To(Succeed())
			Expect(string(shadows.Shadows["plugin-1"]["params-g1"])).To(ContainSubstring(`"Power":true`))
			Expect(string(shadows.Shadows["plugin-1"]["iparams"])).To(And(ContainSubstring(`"online":true`), ContainSubstring(`"Power":true`)))
		})

		It("leaves iparams' online alone when the reported state says nothing of it", func() {
			reported := node.ReportedOrDesiredShadow{Params: map[string]interface{}{"Light": map[string]interface{}{"Power": true}}}
			Expect(target.ReceiveParams(rctx, reported, map[string]interface{}{"Light": map[string]interface{}{"Power": true}}, nil)).To(Succeed())
			Expect(string(shadows.Shadows["plugin-1"]["iparams"])).To(And(Not(ContainSubstring(`"online"`)), ContainSubstring(`"Power":true`)))
		})

		It("leaves iparams alone when nothing is indexed", func() {
			Expect(target.ReceiveParams(rctx, node.ReportedOrDesiredShadow{Params: map[string]interface{}{"k": 1}}, nil, nil)).To(Succeed())
			Expect(shadows.Shadows["plugin-1"]).To(HaveKey("params-g1"))
			Expect(shadows.Shadows["plugin-1"]).NotTo(HaveKey("iparams"))
		})
	})

	Describe("ReceiveTimeseries", func() {
		sentAt := time.UnixMilli(1765280000123)
		timeSeries := []string{"read", "time_series"}
		sensorConfig := config.NodeCfg{
			Devices: []config.NodeCfgDevice{{ID: "Sensor", Params: []config.NodeCfgDeviceParam{
				{ID: "Alarm", DataType: "bool", Properties: timeSeries},
				{ID: "Count", DataType: "int", Properties: timeSeries},
				{ID: "Temperature", DataType: "float", Properties: timeSeries},
				{ID: "State", DataType: "string", Properties: timeSeries},
				{ID: "Samples", DataType: "array", Properties: timeSeries},
				{ID: "Extra", DataType: "object", Properties: timeSeries},
				{ID: "Humidity", DataType: "float", Properties: []string{"read"}},
				{ID: "Pressure", DataType: "float", Properties: []string{"read", "simple_ts"}},
			}}},
			Services: []config.NodeCfgService{{ID: "Meter", Params: []config.NodeCfgDeviceParam{
				{ID: "Energy", DataType: "float", Properties: timeSeries},
			}}},
		}
		withTimeService := sensorConfig
		withTimeService.Services = append([]config.NodeCfgService{{ID: "Time", Type: "esp.service.time", Params: []config.NodeCfgDeviceParam{{ID: "TZ", Type: config.TimezoneParamType, DataType: "string"}}}}, sensorConfig.Services...)
		sensor := func(values map[string]interface{}) map[string]interface{} {
			return map[string]interface{}{"Sensor": values}
		}
		temperature := sensor(map[string]interface{}{"Temperature": 23.5})
		topic := "$aws/rules/node_ts_batch_rule/rainmaker/nodes/plugin-1/ts/g1-s1-s2/batch"
		withTimezone := func(tz string) {
			reported, err := json.Marshal(map[string]interface{}{"state": map[string]interface{}{"reported": map[string]interface{}{"params": map[string]interface{}{"Time": map[string]interface{}{"TZ": tz}}}}})
			Expect(err).NotTo(HaveOccurred())
			shadows.AddDirect("plugin-1", "params-g1-s1-s2", reported)
		}
		point := func(key, dataType, value string) timeseries_db.NodeTimeseriesPayload {
			return timeseries_db.NodeTimeseriesPayload{Key: key, DataType: dataType, Timestamp: sentAt.UnixMilli(), Value: json.RawMessage(value)}
		}
		published := func() []timeseries_db.NodeTimeseriesPayload {
			var points []timeseries_db.NodeTimeseriesPayload
			for _, call := range shadows.PublishCalls {
				Expect(*call.Topic).To(Equal(topic))
				var batch timeseries_db.NodeTimeseriesBatch
				Expect(json.Unmarshal(call.Payload, &batch)).To(Succeed())
				points = append(points, batch.Data...)
			}
			return points
		}

		BeforeEach(func() {
			target.SetNodesGroups(group_node_db.NodesGroups{Group: "g1", SubGroups: []string{"s2", "s1"}, CloudTransport: "fake"})
		})

		It("publishes the time_series params as one batch on the node's ts topic through Basic Ingest, stamped with the send time and the shadow's timezone", func() {
			withTimezone("Asia/Kolkata")
			Expect(target.ReceiveTimeseries(rctx, withTimeService, temperature, sentAt)).To(Succeed())
			Expect(shadows.GetThingShadowCalls).To(HaveLen(1))
			Expect(shadows.PublishCalls).To(HaveLen(1))
			Expect(*shadows.PublishCalls[0].Topic).To(Equal(topic))
			Expect(string(shadows.PublishCalls[0].Payload)).To(MatchJSON(`{"data":[{"k":"Sensor.Temperature","dt":"float","t":1765280000123,"v":23.5,"tz":"Asia/Kolkata"}]}`))
		})

		It("keeps a timezone of exactly 64 bytes", func() {
			tz := strings.Repeat("K", 64)
			withTimezone(tz)
			Expect(target.ReceiveTimeseries(rctx, withTimeService, temperature, sentAt)).To(Succeed())
			Expect(published()).To(Equal([]timeseries_db.NodeTimeseriesPayload{{Key: "Sensor.Temperature", DataType: "float", Timestamp: sentAt.UnixMilli(), Value: json.RawMessage("23.5"), Timezone: tz}}))
		})

		DescribeTable("sends no tz, so the aggregation buckets the point in UTC",
			func(prepare func()) {
				prepare()
				Expect(target.ReceiveTimeseries(rctx, withTimeService, temperature, sentAt)).To(Succeed())
				Expect(published()).To(Equal([]timeseries_db.NodeTimeseriesPayload{point("Sensor.Temperature", "float", "23.5")}))
			},
			Entry("when the shadow holds none", func() {}),
			Entry("for a timezone of 65 bytes", func() { withTimezone(strings.Repeat("K", 65)) }),
		)

		It("reads no shadow when the config declares no timezone param", func() {
			Expect(target.ReceiveTimeseries(rctx, sensorConfig, temperature, sentAt)).To(Succeed())
			Expect(shadows.GetThingShadowCalls).To(BeEmpty())
			Expect(published()).To(Equal([]timeseries_db.NodeTimeseriesPayload{point("Sensor.Temperature", "float", "23.5")}))
		})

		DescribeTable("records each time_series param, keyed Device.Param and stamped with the send time in ms",
			func(params map[string]interface{}, want []timeseries_db.NodeTimeseriesPayload) {
				Expect(target.ReceiveTimeseries(rctx, sensorConfig, params, sentAt)).To(Succeed())
				Expect(published()).To(ConsistOf(want))
			},
			Entry("a bool", sensor(map[string]interface{}{"Alarm": true}), []timeseries_db.NodeTimeseriesPayload{point("Sensor.Alarm", "bool", "true")}),
			Entry("an int", sensor(map[string]interface{}{"Count": int64(7)}), []timeseries_db.NodeTimeseriesPayload{point("Sensor.Count", "int", "7")}),
			Entry("an int decoded from JSON as a whole float", sensor(map[string]interface{}{"Count": float64(40)}), []timeseries_db.NodeTimeseriesPayload{point("Sensor.Count", "int", "40")}),
			Entry("a float", temperature, []timeseries_db.NodeTimeseriesPayload{point("Sensor.Temperature", "float", "23.5")}),
			Entry("a float reported as an int", sensor(map[string]interface{}{"Temperature": 23}), []timeseries_db.NodeTimeseriesPayload{point("Sensor.Temperature", "float", "23")}),
			Entry("a service's param", map[string]interface{}{"Meter": map[string]interface{}{"Energy": 1.5}}, []timeseries_db.NodeTimeseriesPayload{point("Meter.Energy", "float", "1.5")}),
			Entry("several, beside one without time_series", sensor(map[string]interface{}{"Temperature": 23.5, "Humidity": 40.0, "Alarm": false}),
				[]timeseries_db.NodeTimeseriesPayload{point("Sensor.Alarm", "bool", "false"), point("Sensor.Temperature", "float", "23.5")}),
		)

		DescribeTable("reads no shadow and publishes nothing, needing no send time, for",
			func(params map[string]interface{}) {
				Expect(target.ReceiveTimeseries(rctx, withTimeService, params, time.Time{})).To(Succeed())
				Expect(shadows.GetThingShadowCalls).To(BeEmpty())
				Expect(shadows.PublishCalls).To(BeEmpty())
			},
			Entry("a param without time_series", sensor(map[string]interface{}{"Humidity": 40.0})),
			Entry("a simple_ts param, which Neo does not record", sensor(map[string]interface{}{"Pressure": 1013.0})),
			Entry("a string param, which the aggregates cannot fold", sensor(map[string]interface{}{"State": "heat"})),
			Entry("an array param", sensor(map[string]interface{}{"Samples": []interface{}{1.0, 2.0}})),
			Entry("an object param", sensor(map[string]interface{}{"Extra": map[string]interface{}{"a": 1.0}})),
			Entry("a param the config lacks", sensor(map[string]interface{}{"Dew": 3.0})),
			Entry("a device that is not an object", map[string]interface{}{"Sensor": 5.0}),
			Entry("a null, which deletes the param", sensor(map[string]interface{}{"Temperature": nil})),
		)

		DescribeTable("skips a value the ingest would refuse, keeping the rest of the message",
			func(values map[string]interface{}) {
				Expect(target.ReceiveTimeseries(rctx, sensorConfig, map[string]interface{}{"Sensor": values, "Meter": map[string]interface{}{"Energy": 1.5}}, sentAt)).To(Succeed())
				Expect(published()).To(Equal([]timeseries_db.NodeTimeseriesPayload{point("Meter.Energy", "float", "1.5")}))
			},
			Entry("an int that is a fraction", map[string]interface{}{"Count": 40.5}),
			Entry("a bool sent as a number", map[string]interface{}{"Alarm": 1.0}),
		)

		It("splits more points than one message carries into messages of at most 100, as the batch topic allows", func() {
			var params []config.NodeCfgDeviceParam
			values := map[string]interface{}{}
			for paramIndex := range 101 {
				id := fmt.Sprintf("P%03d", paramIndex)
				params = append(params, config.NodeCfgDeviceParam{ID: id, DataType: "int", Properties: []string{"time_series"}})
				values[id] = paramIndex
			}
			meter := config.NodeCfg{Devices: []config.NodeCfgDevice{{ID: "Meter", Params: params}}}

			Expect(target.ReceiveTimeseries(rctx, meter, map[string]interface{}{"Meter": values}, sentAt)).To(Succeed())

			var sizes []int
			for _, call := range shadows.PublishCalls {
				var batch timeseries_db.NodeTimeseriesBatch
				Expect(json.Unmarshal(call.Payload, &batch)).To(Succeed())
				sizes = append(sizes, len(batch.Data))
			}
			Expect(sizes).To(ConsistOf(100, 1))
		})

		It("refuses time_series params with no send time and publishes nothing, since the ingest refuses a point without one", func() {
			Expect(target.ReceiveTimeseries(rctx, withTimeService, temperature, time.Time{})).To(MatchError(ContainSubstring("sentAt is required")))
			Expect(shadows.PublishCalls).To(BeEmpty())
		})

		It("returns a failed timezone read with no point published, so the retry records them", func() {
			awscommon.SetIoTDataPlaneClient(mock.ShadowReadFailure{IoTDataPlaneClientInterface: shadows, Err: errors.New("ThrottlingException")})
			Expect(target.ReceiveTimeseries(rctx, withTimeService, temperature, sentAt)).To(MatchError(ContainSubstring("ThrottlingException")))
			Expect(shadows.PublishCalls).To(BeEmpty())
		})
	})
})

// params is a from-node message's params as a plugin decoded them.
type params = map[string]interface{}

var _ = Describe("ReceiveTriggers", func() {
	const (
		nodeID  = "n1"
		groupID = "g1"
	)
	var iot *mock.IoTDataPlaneMock

	systemCtx := func() *rmngctx.RmngContext { return rmngctx.NewRmngContext(utils.NewSystemActor()) }
	lightConfig := map[string]interface{}{"devices": []interface{}{
		map[string]interface{}{"id": "Light", "params": []interface{}{
			map[string]interface{}{"id": "Power", "data_type": "bool"},
			map[string]interface{}{"id": "Brightness", "data_type": "int"},
			map[string]interface{}{"id": "Hue", "data_type": "int"},
		}},
	}}
	msg := params{"Light": map[string]interface{}{"Power": true, "Brightness": int32(40)}}
	powerTrigger := map[string]interface{}{"id": "t1", "path": "Light.Power", "operator": "eq", "value": true}
	powerOn := params{"Light": map[string]interface{}{"Power": true}}
	powerOff := params{"Light": map[string]interface{}{"Power": false}}

	store := func(service string, data interface{}) {
		_, err := node_details_db.NewNodeDetailsDB(systemCtx()).UpdateServiceDataWithVersion(nodeID, service, data)
		Expect(err).NotTo(HaveOccurred())
	}
	triggers := func(items ...interface{}) map[string]interface{} {
		return map[string]interface{}{"triggers": items}
	}

	// deliver hands over what a plugin holds after its record read, in subgroups so the topic and shadow show their order; before is the reported shadow, nil for none. Record reads then fail, so a passing spec read nothing more.
	deliver := func(reported, before params) error {
		if before != nil {
			body, err := json.Marshal(map[string]interface{}{"state": map[string]interface{}{"reported": map[string]interface{}{"params": before}}})
			Expect(err).NotTo(HaveOccurred())
			iot.AddDirect(nodeID, "params-"+groupID+"-s1-s2", body)
		}
		details, err := node_details_db.NewNodeDetailsDB(systemCtx()).GetNodeDetails(nodeID)
		Expect(err).NotTo(HaveOccurred())
		table := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		awscommon.SetDynamoDBClient(&mock.FailingGetItem{DynamoDBMock: table, TableName: node_details_db.NodeDetailsTable})
		defer awscommon.SetDynamoDBClient(table)
		target := node.NewNode(nodeID)
		target.SetNodesGroups(group_node_db.NodesGroups{Group: groupID, SubGroups: []string{"s2", "s1"}})
		cfg, err := config.ToNodeCfg(lightConfig)
		Expect(err).NotTo(HaveOccurred())
		return target.ReceiveTriggers(rmngctx.NewRmngContextWithCtx(context.Background(), target), cfg, reported, details)
	}
	lastPayload := func() string {
		return string(iot.PublishCalls[len(iot.PublishCalls)-1].Payload)
	}

	BeforeEach(func() {
		test_utils.TestSetup()
		iot = awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
		Expect(node_details_db.NewNodeDetailsDB(systemCtx()).ClaimForCloudTransportAsRead(nodeID, test_utils.FakeTransportName, nil)).To(Succeed())
		store("config", lightConfig)
	})

	It("publishes every reported trigger's first result, on the node's notify topic through Basic Ingest", func() {
		store("trigger", triggers(
			powerTrigger,
			map[string]interface{}{"id": "t2", "path": "Light.Brightness", "operator": "gt", "value": 50},
			map[string]interface{}{"id": "t3", "path": "Light.Hue", "operator": "eq", "value": 0},
		))

		Expect(deliver(msg, params{})).To(Succeed())

		Expect(iot.PublishCalls).To(HaveLen(1))
		Expect(*iot.PublishCalls[0].Topic).To(Equal("$aws/rules/node_notify_rule/rainmaker/nodes/" + nodeID + "/notify/" + groupID + "-s1-s2"))
		Expect(lastPayload()).To(MatchJSON(`{"notify":{"automation":{"trigger":[{"id":"t1","value":true},{"id":"t2","value":false}]}}}`))
	})

	It("returns a failed publish, so the retry publishes again", func() {
		store("trigger", triggers(powerTrigger))
		awscommon.SetIoTDataPlaneClient(mock.PublishFailure{IoTDataPlaneClientInterface: iot, Err: errors.New("ThrottlingException")})
		Expect(deliver(powerOn, powerOff)).To(MatchError(ContainSubstring("ThrottlingException")))
	})

	It("evaluates the enabled triggers beside a disabled one", func() {
		store("trigger", triggers(map[string]interface{}{"id": "t0", "enabled": false, "path": "Light.Power", "operator": "eq", "value": true}, powerTrigger))
		Expect(deliver(powerOn, nil)).To(Succeed())
		Expect(lastPayload()).To(MatchJSON(`{"notify":{"automation":{"trigger":[{"id":"t1","value":true}]}}}`))
	})

	Describe("what is published, told from the reported params before the message, as firmware reports", func() {
		BeforeEach(func() {
			store("trigger", triggers(powerTrigger))
		})

		It("publishes a flip", func() {
			Expect(deliver(powerOff, powerOn)).To(Succeed())
			Expect(lastPayload()).To(MatchJSON(`{"notify":{"automation":{"trigger":[{"id":"t1","value":false}]}}}`))
		})

		It("publishes nothing for a result that did not flip", func() {
			Expect(deliver(powerOn, powerOn)).To(Succeed())
			Expect(iot.PublishCalls).To(BeEmpty())
		})

		It("publishes a flip without the unchanged result beside it", func() {
			store("trigger", triggers(powerTrigger, map[string]interface{}{"id": "t2", "path": "Light.Brightness", "operator": "gt", "value": 50}))
			before := params{"Light": map[string]interface{}{"Power": false, "Brightness": int32(10)}}
			Expect(deliver(msg, before)).To(Succeed())
			Expect(lastPayload()).To(MatchJSON(`{"notify":{"automation":{"trigger":[{"id":"t1","value":true}]}}}`))
		})

		It("with retrigger, publishes every result that holds true", func() {
			store("trigger", triggers(map[string]interface{}{"id": "t1", "path": "Light.Power", "operator": "eq", "value": true, "retrigger": true}))
			Expect(deliver(powerOn, powerOn)).To(Succeed())
			Expect(lastPayload()).To(MatchJSON(`{"notify":{"automation":{"trigger":[{"id":"t1","value":true}]}}}`))
		})

		It("publishes nothing for a retrigger result that holds false", func() {
			store("trigger", triggers(map[string]interface{}{"id": "t1", "path": "Light.Power", "operator": "eq", "value": true, "retrigger": true}))
			Expect(deliver(powerOff, powerOff)).To(Succeed())
			Expect(iot.PublishCalls).To(BeEmpty())
		})

		It("publishes a param's first value", func() {
			Expect(deliver(powerOn, params{"Light": map[string]interface{}{"Hue": int32(1)}})).To(Succeed())
			Expect(lastPayload()).To(MatchJSON(`{"notify":{"automation":{"trigger":[{"id":"t1","value":true}]}}}`))
		})
	})

	It("publishes nothing for a node with no triggers", func() {
		Expect(deliver(msg, nil)).To(Succeed())
		Expect(iot.PublishCalls).To(BeEmpty())
	})

	It("publishes nothing when the from-node message reports none of the triggers' params", func() {
		store("trigger", triggers(map[string]interface{}{"id": "t3", "path": "Light.Hue", "operator": "eq", "value": 0}))
		Expect(deliver(msg, nil)).To(Succeed())
		Expect(iot.PublishCalls).To(BeEmpty())
	})

	It("publishes nothing when the from-node message reports no trigger's device", func() {
		store("trigger", triggers(map[string]interface{}{"id": "t1", "path": "Fan.Speed", "operator": "eq", "value": 1}))
		Expect(deliver(msg, nil)).To(Succeed())
		Expect(iot.PublishCalls).To(BeEmpty())
	})

	It("reads the shadow once, only when the message gives a trigger a result", func() {
		store("trigger", triggers(map[string]interface{}{"id": "t3", "path": "Light.Hue", "operator": "eq", "value": 0}))
		Expect(deliver(msg, powerOff)).To(Succeed())
		Expect(iot.GetThingShadowCalls).To(BeEmpty())

		store("trigger", triggers(powerTrigger, map[string]interface{}{"id": "t2", "enabled": false, "path": "Light.Brightness", "operator": "eq", "value": 1}))
		Expect(deliver(msg, powerOff)).To(Succeed())
		Expect(iot.GetThingShadowCalls).To(HaveLen(1))
	})

	DescribeTable("skips a stored set that does not decode, since no retry fixes it",
		func(bad map[string]interface{}) {
			store("trigger", triggers(bad, powerTrigger))
			Expect(deliver(powerOn, nil)).To(Succeed())
			Expect(iot.PublishCalls).To(BeEmpty())
		},
		Entry("operator not a string", map[string]interface{}{"id": "t0", "path": "Light.Power", "operator": 1, "value": true}),
		Entry("enabled not a boolean", map[string]interface{}{"id": "t0", "enabled": "false", "path": "Light.Power", "operator": "eq", "value": true}),
		Entry("retrigger not a boolean", map[string]interface{}{"id": "t0", "path": "Light.Power", "operator": "eq", "value": true, "retrigger": "yes"}),
		Entry("a disabled trigger whose path is not a string", map[string]interface{}{"id": "t0", "enabled": false, "path": 5}),
	)
})

var _ = Describe("EvaluateTriggers", func() {
	// One param of each data type a trigger may compare, plus ones it may not.
	cfg, err := config.ToNodeCfg(map[string]interface{}{
		"devices": []interface{}{
			map[string]interface{}{"id": "Light", "type": "esp.device.lightbulb", "params": []interface{}{
				map[string]interface{}{"id": "Name", "type": "esp.param.name", "data_type": "string"},
				map[string]interface{}{"id": "Power", "type": "esp.param.power", "data_type": "bool", "code": "1"},
				map[string]interface{}{"id": "Brightness", "type": "esp.param.brightness", "data_type": "int", "code": "2"},
				map[string]interface{}{"id": "Temperature", "data_type": "float", "code": "3"},
				map[string]interface{}{"id": "Mode", "data_type": "string", "valid_strs": []interface{}{"off", "heat"}, "code": "4"},
				map[string]interface{}{"id": "Schedules", "data_type": "array", "code": "5"},
			}},
		},
		"services": []interface{}{
			map[string]interface{}{"id": "System", "type": "esp.service.system", "params": []interface{}{
				map[string]interface{}{"id": "Reboot", "type": "esp.param.reboot", "data_type": "bool", "code": "6"},
			}},
		},
	})
	if err != nil {
		panic(err)
	}

	// skipped is an expectation of no result.
	const skipped = "skipped"

	DescribeTable("matches firmware's evaluation of one reported value",
		func(path string, op node.Operator, want, reported interface{}, expected interface{}) {
			device, param, _ := strings.Cut(path, ".")
			params := map[string]interface{}{device: map[string]interface{}{param: reported}}
			results := node.EvaluateTriggers([]node.Trigger{{ID: "t1", Path: path, Operator: op, TriggerParamValue: want}}, cfg, params)
			if expected == skipped {
				Expect(results).To(BeEmpty())
				return
			}
			Expect(results).To(Equal([]node.TriggerResult{{ID: "t1", Value: expected.(bool)}}))
		},
		Entry("bool eq", "Light.Power", node.OpEq, true, true, true),
		Entry("bool eq, not met", "Light.Power", node.OpEq, true, false, false),
		Entry("bool ne", "Light.Power", node.OpNe, true, false, true),
		Entry("bool from 1", "Light.Power", node.OpEq, float64(1), true, true),
		Entry("bool reported as 0", "Light.Power", node.OpEq, false, int32(0), true),
		Entry("bool from 2", "Light.Power", node.OpEq, float64(2), true, skipped),
		Entry("bool from a word", "Light.Power", node.OpEq, "on", true, skipped),
		Entry("bool ordered", "Light.Power", node.OpGt, false, true, skipped),
		Entry("int eq", "Light.Brightness", node.OpEq, float64(5), int32(5), true),
		Entry("int ne", "Light.Brightness", node.OpNe, float64(5), int32(6), true),
		Entry("int gt", "Light.Brightness", node.OpGt, float64(5), int32(6), true),
		Entry("int gt, equal", "Light.Brightness", node.OpGt, float64(5), int32(5), false),
		Entry("int lt", "Light.Brightness", node.OpLt, float64(5), int32(4), true),
		Entry("int ge, equal", "Light.Brightness", node.OpGe, float64(5), int32(5), true),
		Entry("int le", "Light.Brightness", node.OpLe, float64(5), int32(6), false),
		Entry("int negative", "Light.Brightness", node.OpLt, float64(0), int32(-3), true),
		Entry("int32 max", "Light.Brightness", node.OpEq, float64(2147483647), int32(2147483647), true),
		Entry("int from a fraction", "Light.Brightness", node.OpEq, 5.5, int32(5), skipped),
		Entry("int from a string", "Light.Brightness", node.OpEq, "5", int32(5), skipped),
		Entry("float eq at float32", "Light.Temperature", node.OpEq, 0.1, float64(float32(0.1)), true),
		Entry("float past float32 precision", "Light.Temperature", node.OpEq, float64(16777217), float64(16777216), true),
		Entry("float gt", "Light.Temperature", node.OpGt, 25.5, 25.6, true),
		Entry("float le", "Light.Temperature", node.OpLe, 25.5, 25.6, false),
		Entry("float from an int", "Light.Temperature", node.OpGe, float64(25), 25.0, true),
		Entry("string eq", "Light.Mode", node.OpEq, "heat", "heat", true),
		Entry("string ne", "Light.Mode", node.OpNe, "heat", "off", true),
		Entry("string compares case", "Light.Mode", node.OpEq, "Heat", "heat", false),
		Entry("string ordered", "Light.Mode", node.OpGt, "heat", "off", skipped),
		Entry("string from a number", "Light.Mode", node.OpEq, float64(1), "heat", skipped),
		Entry("service param", "System.Reboot", node.OpEq, true, true, true),
		Entry("array param", "Light.Schedules", node.OpEq, "[]", "[]", skipped),
		Entry("device case", "light.Power", node.OpEq, true, true, skipped),
		Entry("param case", "Light.power", node.OpEq, true, true, skipped),
		Entry("path with no param", "Light.", node.OpEq, true, true, skipped),
		Entry("param not in config", "Light.Hue", node.OpEq, float64(5), float64(5), skipped),
		Entry("unknown operator", "Light.Power", node.Operator("=="), true, true, skipped),
	)

	It("takes a null for a param the message does not report", func() {
		results := node.EvaluateTriggers([]node.Trigger{{ID: "t1", Path: "Light.Power", Operator: node.OpEq, TriggerParamValue: true}}, cfg,
			map[string]interface{}{"Light": map[string]interface{}{"Power": nil}})
		Expect(results).To(BeEmpty())
	})

	It("splits the path at the first dot only", func() {
		results := node.EvaluateTriggers([]node.Trigger{{ID: "t1", Path: "Light.Power.x", Operator: node.OpEq, TriggerParamValue: true}}, cfg,
			map[string]interface{}{"Light": map[string]interface{}{"Power.x": true}})
		Expect(results).To(BeEmpty())
	})

	It("evaluates every trigger the from-node message reports, met or not, in set order", func() {
		triggers := []node.Trigger{
			{ID: "t1", Path: "Light.Brightness", Operator: node.OpGt, TriggerParamValue: float64(50)},
			{ID: "t2", Path: "Light.Power", Operator: node.OpEq, TriggerParamValue: true},
			{ID: "t3", Path: "Light.Temperature", Operator: node.OpGt, TriggerParamValue: float64(0)},
		}
		params := map[string]interface{}{"Light": map[string]interface{}{"Power": true, "Brightness": int32(40)}}
		results := node.EvaluateTriggers(triggers, cfg, params)
		Expect(results).To(Equal([]node.TriggerResult{{ID: "t1", Value: false}, {ID: "t2", Value: true}}))
	})
})
