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
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/timeseries_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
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
		It("writes the params shadow and, for indexed params, iparams with online=true", func() {
			reported := node.ReportedOrDesiredShadow{Params: map[string]interface{}{"Light": map[string]interface{}{"Power": true}}}
			Expect(target.ReceiveParams(rctx, reported, map[string]interface{}{"Light": map[string]interface{}{"Power": true}})).To(Succeed())
			Expect(string(shadows.Shadows["plugin-1"]["params-g1"])).To(ContainSubstring(`"Power":true`))
			Expect(string(shadows.Shadows["plugin-1"]["iparams"])).To(And(ContainSubstring(`"online":true`), ContainSubstring(`"Power":true`)))
		})

		It("leaves iparams alone when nothing is indexed", func() {
			Expect(target.ReceiveParams(rctx, node.ReportedOrDesiredShadow{Params: map[string]interface{}{"k": 1}}, nil)).To(Succeed())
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
		)

		DescribeTable("skips a value the ingest would refuse, keeping the rest of the message",
			func(values map[string]interface{}) {
				Expect(target.ReceiveTimeseries(rctx, sensorConfig, map[string]interface{}{"Sensor": values, "Meter": map[string]interface{}{"Energy": 1.5}}, sentAt)).To(Succeed())
				Expect(published()).To(Equal([]timeseries_db.NodeTimeseriesPayload{point("Meter.Energy", "float", "1.5")}))
			},
			Entry("an int that is a fraction", map[string]interface{}{"Count": 40.5}),
			Entry("a bool sent as a number", map[string]interface{}{"Alarm": 1.0}),
			Entry("a null", map[string]interface{}{"Temperature": nil}),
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
