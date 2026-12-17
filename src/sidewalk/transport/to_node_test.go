// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package transport_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	iotdatatypes "github.com/aws/aws-sdk-go-v2/service/iotdataplane/types"
	"github.com/aws/aws-sdk-go-v2/service/iotwireless/types"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/plugin"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/codec"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/sidewalktest"
	sidewalktransport "github.com/espressif/esp-rainmaker-neo/src/sidewalk/transport"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// applied is what a to-node message left behind: the frames IoT Wireless accepted and whether the shadow holds any of its Light params.
type applied struct {
	frames int
	shadow bool
}

var handleToNode = plugin.ToNodeLambdaHandler(sidewalktransport.Transport{})

var _ = Describe("Sidewalk to-node", func() {
	var (
		ctx      context.Context
		wireless *mock.IoTWirelessMock
	)

	const (
		nodeID           = "a1b2c3d4-e5f6-4a1b-8c2d-3e4f5a6b7c8d"
		wirelessDeviceID = "11111111-2222-3333-4444-555555555555"
		topic            = "rainmaker_sidewalk/nodes/" + nodeID + "/user/params-group1/params"
	)

	nodeConfig := config.NodeCfg{
		Devices: []config.NodeCfgDevice{{
			ID:   "Light",
			Type: "esp.device.lightbulb",
			Params: []config.NodeCfgDeviceParam{
				{ID: "Power", Type: "esp.param.power", DataType: "bool", Properties: []string{"read", "write"}},
				{ID: "Brightness", Type: "esp.param.brightness", DataType: "int", Properties: []string{"read", "write"}},
				{ID: "Name", Type: "esp.param.name", DataType: "string", Properties: []string{"read", "write", "indexed"}},
				{ID: "Schedule", Type: "esp.param.schedules", DataType: "array", Properties: []string{"read", "write"}},
				{ID: "Effect", Type: "esp.param.effect", DataType: "string", Properties: []string{"read", "write"}},
				{ID: "Scene", Type: "esp.param.scenes", DataType: "object", Properties: []string{"read", "write"}},
				{ID: "Hue", Type: "esp.param.hue", DataType: "int", Properties: []string{"read", "write"},
					Bounds: &config.NodeCfgParamBounds{Min: utils.Ptr(0), Max: utils.Ptr(360)}},
			},
		}, {
			ID: "Thermostat",
			Params: []config.NodeCfgDeviceParam{
				{ID: "Setpoint", Type: "esp.param.setpoint-temperature", DataType: "float", Properties: []string{"read", "write"}},
				{ID: "Mode", Type: "esp.param.mode", DataType: "string", Properties: []string{"read", "write"}},
				{ID: "Temperature", Type: "esp.param.temperature", DataType: "float", Properties: []string{"read"}},
			},
		}, {
			// Enough wide ints to overflow one long-range message.
			ID: "Fan",
			Params: []config.NodeCfgDeviceParam{
				{ID: "Speed", Type: "esp.param.speed", DataType: "int", Properties: []string{"read", "write"}},
				{ID: "Level", Type: "esp.param.level", DataType: "int", Properties: []string{"read", "write"}},
			},
		}},
		Info: config.NodeCfgInfo{FWVersion: "1.0"},
	}
	// Name, Schedule, Effect (a free-form string) and Scene carry codes, as firmware gives every param one, but never travel. Fan's codes are above 23, so each takes a two-byte key.
	nodeDoc := sidewalktest.Doc(nodeConfig, map[string]any{
		"Light.Power": 5, "Light.Brightness": 6, "Light.Name": 13, "Light.Schedule": 14, "Light.Effect": 15, "Light.Scene": 16,
		"Thermostat.Setpoint": 10, "Thermostat.Mode": 12, "Thermostat.Temperature": 11, "Light.Hue": 7, "Fan.Speed": 0x30, "Fan.Level": 0x31,
	})
	// Mode is an enum with "heat" at index 1.
	sidewalktest.SetValidStrs(nodeDoc, "Thermostat.Mode", "off", "heat")

	eventAt := func(sent time.Time, params map[string]interface{}) json.RawMessage {
		raw, err := json.Marshal(transport.ToNodeEvent{Topic: topic, SentAt: sent.UnixMilli(), Payload: params})
		Expect(err).To(BeNil())
		return raw
	}
	event := func(params map[string]interface{}) json.RawMessage { return eventAt(time.Now(), params) }

	// seedDevice claims and groups the node with no config uploaded yet.
	seedDevice := func() {
		Expect(sidewalktest.ClaimNode(nodeID, wirelessDeviceID)).To(Succeed())
		Expect(wireless.SeedDevice(wirelessDeviceID)).To(Succeed())
		Expect(sidewalktest.GroupNode("group1", nodeID, sidewalktransport.Name)).To(Succeed())
	}

	seed := func() {
		seedDevice()
		Expect(sidewalktest.StoreConfig(nodeID, nodeDoc)).To(Succeed())
	}

	reportedLight := func() map[string]interface{} {
		testNode := node.NewNode(nodeID)
		readCtx := rmngctx.NewRmngContextWithNode(context.Background(), testNode, nodeID)
		shadow, err := testNode.ReadFromReportedShadow(readCtx)
		if err != nil || shadow.Params == nil {
			return nil
		}
		light, _ := shadow.Params["Light"].(map[string]interface{})
		return light
	}

	BeforeEach(func() {
		ctx = context.Background()
		test_utils.TestSetup()
		wireless = mock.NewIoTWirelessMock()
		awscommon.SetIoTWirelessClient(wireless)
	})

	It("should send each to-node message with its own Seq, from the rule's timestamp, and repeat it on a retry", func() {
		seed()
		write := map[string]interface{}{"Light": map[string]interface{}{"Power": true}}
		sentAt := time.Now()
		Expect(handleToNode(ctx, eventAt(sentAt, write))).To(Succeed())
		Expect(handleToNode(ctx, eventAt(sentAt, write))).To(Succeed())
		Expect(handleToNode(ctx, eventAt(sentAt.Add(10*time.Millisecond), write))).To(Succeed())

		Expect(wireless.Sent).To(HaveLen(3))
		first := wireless.Sent[0].Seq
		Expect(wireless.Sent[1].Seq).To(Equal(first), "a retry of the same to-node message")
		Expect(wireless.Sent[2].Seq).NotTo(Equal(first), "a later to-node message")
		for _, sent := range wireless.Sent {
			Expect(sent.Seq).To(And(BeNumerically(">=", 0), BeNumerically("<", 16384)))
		}
	})

	It("should give two writes of the same 10 ms different Seqs, or the device drops the second", func() {
		seed()
		at := time.UnixMilli(time.Now().UnixMilli() / 10 * 10)
		Expect(handleToNode(ctx, eventAt(at, map[string]interface{}{"Light": map[string]interface{}{"Power": true}}))).To(Succeed())
		Expect(handleToNode(ctx, eventAt(at.Add(4*time.Millisecond), map[string]interface{}{"Light": map[string]interface{}{"Power": false}}))).To(Succeed())

		Expect(wireless.Sent).To(HaveLen(2))
		Expect(wireless.Sent[0].Seq).NotTo(Equal(wireless.Sent[1].Seq))
	})

	DescribeTable("should repair a string sent to a bool however the config spells the type", func(declared string) {
		seedDevice()
		doc := sidewalktest.Doc(nodeConfig, map[string]any{"Light.Power": 5})
		doc["devices"].([]interface{})[0].(map[string]interface{})["params"].([]interface{})[0].(map[string]interface{})["data_type"] = declared
		Expect(sidewalktest.StoreConfig(nodeID, doc)).To(Succeed())

		Expect(handleToNode(ctx, event(map[string]interface{}{"Light": map[string]interface{}{"Power": "true"}}))).To(Succeed())
		Expect(wireless.Sent).To(HaveLen(1))
	}, Entry("as core spells it", "bool"), Entry("as firmware may", "Bool"))

	It("should encode a boolean write and send it", func() {
		seed()
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Power": true},
		}))).To(Succeed())

		Expect(wireless.Sent).To(HaveLen(1))
		Expect(wireless.Sent[0].WirelessDeviceID).To(Equal(wirelessDeviceID))

		frame, err := base64.StdEncoding.DecodeString(wireless.Sent[0].PayloadData)
		Expect(err).To(BeNil())
		// A bare map: map head, one-byte id, one value -- inside the nineteen bytes a long-range message carries.
		Expect(frame).To(Equal([]byte{0xA1, 0x05, 0xF5}))

		keys, err := codec.BuildKeyTable(nodeDoc)
		Expect(err).To(BeNil())
		decoded, err := codec.DecodeFromNode(frame, keys)
		Expect(err).To(BeNil())
		Expect(decoded.Entries).To(HaveLen(1))
		Expect(decoded.Entries[0].Device).To(Equal("Light"))
		Expect(decoded.Entries[0].Param).To(Equal("Power"))
		Expect(decoded.Entries[0].Value).To(Equal(true))
	})

	It("should derive its own write from a group control message and read only the record", func() {
		seed()
		db := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		db.ProfileReset()
		raw, err := json.Marshal(transport.ToNodeEvent{Topic: topic, SentAt: time.Now().UnixMilli(),
			Payload: map[string]interface{}{"esp.device.lightbulb": map[string]interface{}{"params": map[string]interface{}{"esp.param.power": true}}},
			Member:  json.RawMessage(`{"group":"group1","cloud_transport":"` + sidewalktransport.Name + `"}`)})
		Expect(err).To(BeNil())

		Expect(handleToNode(ctx, raw)).To(Succeed())

		profile := db.ProfileGet()
		reads, _ := profile.TotalCounts()
		Expect(reads).To(Equal(1))
		Expect(wireless.Sent).To(HaveLen(1))
		frame, err := base64.StdEncoding.DecodeString(wireless.Sent[0].PayloadData)
		Expect(err).To(BeNil())
		Expect(frame).To(Equal([]byte{0xA1, 0x05, 0xF5}))
	})

	It("should drop a group control message that addresses none of its devices, sending nothing", func() {
		seed()
		raw, err := json.Marshal(transport.ToNodeEvent{Topic: topic, SentAt: time.Now().UnixMilli(),
			Payload: map[string]interface{}{"esp.device.fan": map[string]interface{}{"params": map[string]interface{}{"esp.param.power": true}}},
			Member:  json.RawMessage(`{"group":"group1","cloud_transport":"` + sidewalktransport.Name + `"}`)})
		Expect(err).To(BeNil())

		Expect(handleToNode(ctx, raw)).To(Succeed())
		Expect(wireless.Sent).To(BeEmpty())
	})

	It("should read the group row and the record once each, the name write included", func() {
		seed()
		db := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		db.ProfileReset()

		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Power": true, "Name": "Lamp"},
		}))).To(Succeed())

		profile := db.ProfileGet()
		reads, writes := profile.TotalCounts()
		Expect(reads).To(Equal(2))
		Expect(writes).To(BeZero())
		Expect(wireless.Sent).To(HaveLen(1))
		Expect(reportedLight()).To(HaveKeyWithValue("Name", "Lamp"))
	})

	It("should refuse a write for a claimed node whose record names no wireless device yet", func() {
		seed()
		_, err := awscommon.GetDynamoDBClient().UpdateItem(ctx, &dynamodb.UpdateItemInput{
			TableName:                aws.String(node_details_db.NodeDetailsTable),
			Key:                      map[string]dynamodbtypes.AttributeValue{"node_id": &dynamodbtypes.AttributeValueMemberS{Value: nodeID}},
			UpdateExpression:         aws.String("REMOVE #a"),
			ExpressionAttributeNames: map[string]string{"#a": sidewalktransport.Alias.Attribute},
		})
		Expect(err).To(BeNil())

		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Power": true},
		}))).To(Succeed())
		Expect(wireless.Sent).To(BeEmpty())
	})

	It("should drop a write for a node a Wi-Fi claim moved, though its record still names the device", func() {
		seed()
		Expect(node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor())).
			ClaimDirectNode(nodeID, sidewalktransport.Name, nil, nil)).To(Succeed())

		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Power": true, "Name": "Lamp"},
		}))).To(Succeed())
		Expect(wireless.Sent).To(BeEmpty())
		Expect(reportedLight()).NotTo(HaveKey("Name"))
	})

	It("should encode a float write as a half and send it", func() {
		seed()
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Thermostat": map[string]interface{}{"Setpoint": 22.5},
		}))).To(Succeed())

		Expect(wireless.Sent).To(HaveLen(1))
		frame, err := base64.StdEncoding.DecodeString(wireless.Sent[0].PayloadData)
		Expect(err).To(BeNil())
		// One-byte id, then a CBOR half.
		Expect(frame).To(Equal([]byte{0xA1, 0x0A, 0xF9, 0x4D, 0xA0}))
	})

	DescribeTable("should send an enum as its index in valid_strs",
		func(value string, want []byte) {
			seed()
			Expect(handleToNode(ctx, event(map[string]interface{}{
				"Thermostat": map[string]interface{}{"Mode": value},
			}))).To(Succeed())

			Expect(wireless.Sent).To(HaveLen(1))
			frame, err := base64.StdEncoding.DecodeString(wireless.Sent[0].PayloadData)
			Expect(err).To(BeNil())
			Expect(frame).To(Equal(want))
		},
		Entry("the firmware spec's example", "heat", []byte{0xA1, 0x0C, 0x01}),
		Entry("the first string", "off", []byte{0xA1, 0x0C, 0x00}),
	)

	DescribeTable("should refuse an enum value valid_strs does not hold, applying nothing",
		func(value interface{}) {
			seed()
			// The name rides along, so a partly applied write would show in the shadow.
			Expect(handleToNode(ctx, event(map[string]interface{}{
				"Light":      map[string]interface{}{"Name": "Lamp"},
				"Thermostat": map[string]interface{}{"Mode": value},
			}))).To(Succeed())
			Expect(wireless.Sent).To(BeEmpty())
			Expect(reportedLight()).NotTo(HaveKey("Name"))
		},
		Entry("a string not in the list", "dry"),
		Entry("the index in place of the string", 1),
	)

	DescribeTable("should coerce a value to its parameter's declared data type and send it",
		func(device, param string, value interface{}, want []byte) {
			seed()
			Expect(handleToNode(ctx, event(map[string]interface{}{
				device: map[string]interface{}{param: value},
			}))).To(Succeed())

			Expect(wireless.Sent).To(HaveLen(1))
			frame, err := base64.StdEncoding.DecodeString(wireless.Sent[0].PayloadData)
			Expect(err).To(BeNil())
			Expect(frame).To(Equal(want))
		},
		Entry(`"true" for a bool`, "Light", "Power", "true", []byte{0xA1, 0x05, 0xF5}),
		Entry("1 for a bool", "Light", "Power", 1, []byte{0xA1, 0x05, 0xF5}),
		Entry("0 for a bool", "Light", "Power", 0, []byte{0xA1, 0x05, 0xF4}),
		Entry(`"60" for an int`, "Light", "Brightness", "60", []byte{0xA1, 0x06, 0x18, 0x3C}),
		Entry(`"22.5" for a float`, "Thermostat", "Setpoint", "22.5", []byte{0xA1, 0x0A, 0xF9, 0x4D, 0xA0}),
	)

	It("should send a coerced value and still write the name to the shadow", func() {
		seed()
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Power": "true", "Name": "Lamp"},
		}))).To(Succeed())

		Expect(wireless.Sent).To(HaveLen(1))
		frame, err := base64.StdEncoding.DecodeString(wireless.Sent[0].PayloadData)
		Expect(err).To(BeNil())
		Expect(frame).To(Equal([]byte{0xA1, 0x05, 0xF5}))
		Expect(reportedLight()).To(HaveKeyWithValue("Name", "Lamp"))
	})

	DescribeTable("should refuse a value no coercion makes valid, applying nothing",
		func(device, param string, value interface{}) {
			seed()
			// The name rides along, so a partly applied write would show in the shadow.
			write := map[string]interface{}{"Light": map[string]interface{}{"Name": "Lamp"}}
			if device == "Light" {
				write["Light"].(map[string]interface{})[param] = value
			} else {
				write[device] = map[string]interface{}{param: value}
			}
			Expect(handleToNode(ctx, event(write))).To(Succeed())
			Expect(wireless.Sent).To(BeEmpty())
			Expect(reportedLight()).NotTo(HaveKey("Name"))
		},
		Entry(`"abc" for an int`, "Light", "Brightness", "abc"),
		Entry("a fractional string for an int", "Light", "Brightness", "60.5"),
		Entry("a word that is not a boolean", "Light", "Power", "maybe"),
		Entry("a number other than 1 or 0 for a bool", "Light", "Power", 2),
		Entry("a quoted int outside its bounds", "Light", "Hue", "400"),
		Entry("a quoted float for a read-only param", "Thermostat", "Temperature", "21.5"),
	)

	DescribeTable("should refuse the whole write when it names an undeclared parameter, even beside one it coerces",
		func(write map[string]interface{}) {
			seed()
			Expect(handleToNode(ctx, event(write))).To(Succeed())
			Expect(wireless.Sent).To(BeEmpty())
			Expect(reportedLight()).NotTo(HaveKey("Name"))
		},
		Entry("an undeclared param on a declared device", map[string]interface{}{
			"Light": map[string]interface{}{"Name": "Lamp", "Power": "true", "Renamed": "1"},
		}),
		Entry("an undeclared device", map[string]interface{}{
			"Light":  map[string]interface{}{"Name": "Lamp", "Power": "true"},
			"Garage": map[string]interface{}{"Door": "true"},
		}),
	)

	DescribeTable("should refuse a write the node's config does not allow, applying nothing",
		func(write map[string]interface{}) {
			seed()
			Expect(handleToNode(ctx, event(write))).To(Succeed())
			Expect(wireless.Sent).To(BeEmpty())
			Expect(reportedLight()).NotTo(HaveKey("Name"))
		},
		Entry("a read-only parameter", map[string]interface{}{
			"Light":      map[string]interface{}{"Name": "Lamp"},
			"Thermostat": map[string]interface{}{"Temperature": 21.5},
		}),
		Entry("a value outside the parameter's bounds", map[string]interface{}{
			"Light": map[string]interface{}{"Name": "Lamp", "Hue": 400},
		}),
	)

	It("should refuse a float no half can hold", func() {
		seed()
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Thermostat": map[string]interface{}{"Setpoint": 70000},
		}))).To(Succeed())
		Expect(wireless.Sent).To(BeEmpty())
	})

	It("should send two parameters in one message", func() {
		seed()
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Power": true, "Brightness": 80},
		}))).To(Succeed())

		Expect(wireless.Sent).To(HaveLen(1))
		frame, err := base64.StdEncoding.DecodeString(wireless.Sent[0].PayloadData)
		Expect(err).To(BeNil())
		Expect(len(frame)).To(BeNumerically("<=", 19))
	})

	It("should write the friendly name to the shadow instead of the radio", func() {
		seed()
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Name": "Kitchen lamp"},
		}))).To(Succeed())

		// A name string does not fit the long-range link, and every voice integration reads it from the reported shadow.
		Expect(wireless.Sent).To(BeEmpty())
		Expect(reportedLight()).To(HaveKeyWithValue("Name", "Kitchen lamp"))

		// The config declares Name indexed, and the device never sends it, so this write is the only one that can reach iparams.
		testNode := node.NewNode(nodeID)
		indexed, err := testNode.ReadFromIndexedReportedShadow(rmngctx.NewRmngContextWithNode(context.Background(), testNode, nodeID))
		Expect(err).NotTo(HaveOccurred())
		Expect(indexed.Params).To(Equal(map[string]interface{}{"Light": map[string]interface{}{"Name": "Kitchen lamp"}}))
	})

	It("should apply nothing, not even the name, when the radio half is refused", func() {
		seed()
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Name": "Kitchen lamp", "Brightness": 1e10},
		}))).To(Succeed())

		// The brightness cannot be encoded, so the whole write is refused -- writing the name first would leave half of it applied.
		Expect(wireless.Sent).To(BeEmpty())
		Expect(reportedLight()).NotTo(HaveKey("Name"))
	})

	DescribeTable("should write a parameter that never travels to the shadow and send nothing",
		func(param string, value interface{}) {
			seed()
			Expect(handleToNode(ctx, event(map[string]interface{}{
				"Light": map[string]interface{}{param: value},
			}))).To(Succeed())
			Expect(wireless.Sent).To(BeEmpty())
			Expect(reportedLight()).To(HaveKeyWithValue(param, value))
		},
		Entry("an array (schedules)", "Schedule", []interface{}{"a"}),
		Entry("an object (scenes)", "Scene", map[string]interface{}{"id": "1"}),
		Entry("a free-form string", "Effect", "rainbow"),
	)

	It("should send the parameters that travel and write the rest of the to-node message to the shadow", func() {
		seed()
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Power": true, "Schedule": []interface{}{"a"}, "Effect": "rainbow"},
		}))).To(Succeed())

		Expect(wireless.Sent).To(HaveLen(1))
		frame, err := base64.StdEncoding.DecodeString(wireless.Sent[0].PayloadData)
		Expect(err).To(BeNil())
		Expect(frame).To(Equal([]byte{0xA1, 0x05, 0xF5}))
		Expect(reportedLight()).To(And(HaveKeyWithValue("Schedule", []interface{}{"a"}), HaveKeyWithValue("Effect", "rainbow")))
	})

	DescribeTable("should refuse a to-node message whose shadow half the shadow cannot take, sending nothing",
		func(params map[string]interface{}) {
			seed()
			Expect(handleToNode(ctx, event(map[string]interface{}{"Light": params}))).To(Succeed())
			Expect(wireless.Sent).To(BeEmpty())
			Expect(reportedLight()).NotTo(HaveKey("Effect"))
			Expect(reportedLight()).NotTo(HaveKey("Scene"))
		},
		Entry("null, which would delete a value the device never sends back", map[string]interface{}{"Power": true, "Effect": nil}),
		Entry("a number for an object", map[string]interface{}{"Power": true, "Scene": 7}),
		Entry("a string for an array", map[string]interface{}{"Power": true, "Schedule": "daily"}),
		Entry("a value over the 8 KB a shadow document holds", map[string]interface{}{"Power": true, "Effect": strings.Repeat("x", 9000)}),
		// params, Light and Scene take three of the eight levels under reported, so a to f make nine.
		Entry("an object more levels deep than a shadow allows", map[string]interface{}{"Power": true,
			"Scene": map[string]interface{}{"a": map[string]interface{}{"b": map[string]interface{}{"c": map[string]interface{}{
				"d": map[string]interface{}{"e": map[string]interface{}{"f": 1}}}}}}}),
	)

	It("should refuse, not retry, a shadow-only write AWS rejects as too large", func() {
		seed()
		awscommon.SetIoTDataPlaneClient(mock.ShadowWriteFailure{
			IoTDataPlaneClientInterface: awscommon.GetIoTDataPlaneClient(),
			Err:                         &iotdatatypes.RequestEntityTooLargeException{Message: aws.String("The payload exceeds the maximum size allowed")}})
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Effect": "rainbow"},
		}))).To(Succeed())
		Expect(wireless.Sent).To(BeEmpty())
	})

	It("should write nothing to the shadow when the radio half of the to-node message is refused", func() {
		seed()
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Schedule": []interface{}{"a"}, "Brightness": 1e10},
		}))).To(Succeed())
		Expect(wireless.Sent).To(BeEmpty())
		Expect(reportedLight()).NotTo(HaveKey("Schedule"))
	})

	It("should refuse a parameter that has no id, applying nothing", func() {
		seedDevice()
		Expect(sidewalktest.StoreConfig(nodeID, sidewalktest.Doc(nodeConfig, map[string]any{"Light.Power": 1}))).To(Succeed())
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Name": "Lamp", "Power": true, "Brightness": 10},
		}))).To(Succeed())
		Expect(wireless.Sent).To(BeEmpty())
		Expect(reportedLight()).NotTo(HaveKey("Name"))
	})

	It("should refuse a parameter the configuration does not declare", func() {
		seed()
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Renamed": true},
		}))).To(Succeed())
		Expect(wireless.Sent).To(BeEmpty())
	})

	It("should not retry a send whose wireless device no longer exists", func() {
		seed()
		delete(wireless.Devices, wirelessDeviceID)

		// The record outlived the device. A returned error would be retried and then parked in the on-failure queue, for something that can only fail again.
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Power": true},
		}))).To(Succeed())
	})

	It("should refuse, not retry, a to-node message for a node whose config is not uploaded yet", func() {
		seedDevice()

		// Between association and the app's upload. No retry can fix it, so it must not end in the on-failure queue.
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Power": true},
		}))).To(Succeed())
		Expect(wireless.Sent).To(BeEmpty())
	})

	It("should retry a to-node message whose config read fails", func() {
		seed()
		awscommon.GetDynamoDBClient().(*mock.DynamoDBMock).NextGetItemError = errors.New("ProvisionedThroughputExceededException")

		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Power": true},
		}))).NotTo(Succeed())
		Expect(wireless.Sent).To(BeEmpty())
	})

	It("should not retry a send the service rejects as invalid", func() {
		seed()
		wireless.Errors["SendDataToWirelessDevice"] = &types.ValidationException{
			Message: aws.String("Please input Wireless Metadata"),
		}

		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Power": true},
		}))).To(Succeed())
	})

	DescribeTable("should apply nothing, not even the name, when IoT Wireless refuses the send",
		func(refuse func()) {
			seed()
			refuse()

			// Whether it is retried is the other specs' concern.
			_ = handleToNode(ctx, event(map[string]interface{}{
				"Light": map[string]interface{}{"Name": "Kitchen lamp", "Power": true},
			}))
			Expect(reportedLight()).NotTo(HaveKey("Name"))
		},
		Entry("its device is gone", func() { delete(wireless.Devices, wirelessDeviceID) }),
		Entry("the request is invalid", func() {
			wireless.Errors["SendDataToWirelessDevice"] = &types.ValidationException{Message: aws.String("invalid")}
		}),
		Entry("the send is throttled", func() { wireless.Errors["SendDataToWirelessDevice"] = errors.New("throttled") }),
	)

	It("should retry a send that failed for a reason a retry could fix", func() {
		seed()
		wireless.Errors["SendDataToWirelessDevice"] = errors.New("throttled")

		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Power": true},
		}))).NotTo(Succeed())
	})

	DescribeTable("should return an error only for a failure a retry could fix",
		func(setup func() json.RawMessage, wantErr bool, want applied) {
			err := handleToNode(ctx, setup())
			if wantErr {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(applied{frames: len(wireless.Sent), shadow: len(reportedLight()) > 0}).To(Equal(want))
		},
		Entry("a write sent to the radio", func() json.RawMessage {
			seed()
			return event(map[string]interface{}{"Light": map[string]interface{}{"Power": true, "Name": "Lamp"}})
		}, false, applied{frames: 1, shadow: true}),
		Entry("a name alone, written to the shadow", func() json.RawMessage {
			seed()
			return event(map[string]interface{}{"Light": map[string]interface{}{"Name": "Lamp"}})
		}, false, applied{shadow: true}),
		Entry("a schedule alone, written to the shadow", func() json.RawMessage {
			seed()
			return event(map[string]interface{}{"Light": map[string]interface{}{"Schedule": []interface{}{"a"}}})
		}, false, applied{shadow: true}),
		Entry("a parameter of a travelling type with no code", func() json.RawMessage {
			seedDevice()
			Expect(sidewalktest.StoreConfig(nodeID, sidewalktest.Doc(nodeConfig, map[string]any{"Light.Power": 1}))).To(Succeed())
			return event(map[string]interface{}{"Light": map[string]interface{}{"Brightness": 10}})
		}, false, applied{}),
		Entry("a write larger than one long-range message", func() json.RawMessage {
			seed()
			return event(map[string]interface{}{
				"Light": map[string]interface{}{"Brightness": 2000000000},
				"Fan":   map[string]interface{}{"Speed": 2000000000, "Level": 2000000000},
			})
		}, false, applied{}),
		Entry("a write carrying no parameters", func() json.RawMessage {
			seed()
			return event(map[string]interface{}{})
		}, false, applied{}),
		Entry("a wireless device AWS no longer has", func() json.RawMessage {
			seed()
			delete(wireless.Devices, wirelessDeviceID)
			return event(map[string]interface{}{"Light": map[string]interface{}{"Power": true}})
		}, false, applied{}),
		Entry("a node whose config is not uploaded yet", func() json.RawMessage {
			seedDevice()
			return event(map[string]interface{}{"Light": map[string]interface{}{"Power": true}})
		}, false, applied{}),
		Entry("a node whose stored config has invalid ids", func() json.RawMessage {
			seedDevice()
			Expect(sidewalktest.StoreConfig(nodeID, sidewalktest.Doc(nodeConfig,
				map[string]any{"Light.Power": 1, "Light.Brightness": 1}))).To(Succeed())
			return event(map[string]interface{}{"Light": map[string]interface{}{"Power": true, "Name": "Lamp"}})
		}, false, applied{}),
		Entry("a config read that fails, which is retried", func() json.RawMessage {
			seed()
			awscommon.GetDynamoDBClient().(*mock.DynamoDBMock).NextGetItemError = errors.New("ProvisionedThroughputExceededException")
			return event(map[string]interface{}{"Light": map[string]interface{}{"Power": true}})
		}, true, applied{}),
		Entry("a name write that fails after the frame was sent, which is not retried", func() json.RawMessage {
			seed()
			awscommon.SetIoTDataPlaneClient(mock.ShadowWriteFailure{
				IoTDataPlaneClientInterface: awscommon.GetIoTDataPlaneClient(), Err: errors.New("ThrottlingException")})
			return event(map[string]interface{}{"Light": map[string]interface{}{"Power": true, "Name": "Lamp"}})
		}, false, applied{frames: 1}),
		Entry("a name-only write that fails, which is retried", func() json.RawMessage {
			seed()
			awscommon.SetIoTDataPlaneClient(mock.ShadowWriteFailure{
				IoTDataPlaneClientInterface: awscommon.GetIoTDataPlaneClient(), Err: errors.New("ThrottlingException")})
			return event(map[string]interface{}{"Light": map[string]interface{}{"Name": "Lamp"}})
		}, true, applied{}),
		Entry("a send the service rejects as invalid, which is not retried", func() json.RawMessage {
			seed()
			wireless.Errors["SendDataToWirelessDevice"] = &types.ValidationException{Message: aws.String("invalid")}
			return event(map[string]interface{}{"Light": map[string]interface{}{"Power": true}})
		}, false, applied{}),
		Entry("a throttled send, which is retried", func() json.RawMessage {
			seed()
			wireless.Errors["SendDataToWirelessDevice"] = errors.New("throttled")
			return event(map[string]interface{}{"Light": map[string]interface{}{"Power": true}})
		}, true, applied{}),
	)

	It("should send nothing for a to-node message older than the to-node function sends", func() {
		seed()
		Expect(handleToNode(ctx, eventAt(time.Now().Add(-sidewalktransport.ToNodeMaxAge-time.Second),
			map[string]interface{}{"Light": map[string]interface{}{"Name": "Lamp", "Power": true}}))).To(Succeed())
		Expect(wireless.Sent).To(BeEmpty())
		Expect(reportedLight()).NotTo(HaveKey("Name"))
	})

	It("should drop a from_cloud, which a Sidewalk node takes none of", func() {
		seed()
		db := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		db.ProfileReset()
		raw, err := json.Marshal(transport.ToNodeEvent{Topic: transport.PluginFromCloudTopic(sidewalktransport.Name, nodeID), SentAt: time.Now().UnixMilli(), Payload: map[string]interface{}{"k": "v"}})
		Expect(err).To(BeNil())
		Expect(handleToNode(ctx, raw)).To(Succeed())
		Expect(wireless.Sent).To(BeEmpty())
		// The group row alone: a write on the params topic would read the record for its config too.
		profile := db.ProfileGet()
		reads, _ := profile.TotalCounts()
		Expect(reads).To(Equal(1))
	})

	It("should send once and not retry when the name write fails after the frame went out", func() {
		seed()
		awscommon.SetIoTDataPlaneClient(mock.ShadowWriteFailure{
			IoTDataPlaneClientInterface: awscommon.GetIoTDataPlaneClient(), Err: errors.New("ThrottlingException")})

		// A returned error would make Lambda run the write again and put the frame on the radio a second time.
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": map[string]interface{}{"Name": "Lamp", "Power": true},
		}))).To(Succeed())
		Expect(wireless.Sent).To(HaveLen(1))
	})

	It("should refuse a payload that is not a parameter map", func() {
		seed()
		Expect(handleToNode(ctx, event(map[string]interface{}{
			"Light": "not a map",
		}))).To(Succeed())
		Expect(wireless.Sent).To(BeEmpty())
	})

	Context("with a config that declares notify as a device", func() {
		withNotify := nodeConfig
		withNotify.Devices = append(append([]config.NodeCfgDevice{}, nodeConfig.Devices...), config.NodeCfgDevice{
			ID: config.NotifyParamsKey,
			Params: []config.NodeCfgDeviceParam{
				{ID: "version", Type: "esp.param.name", DataType: "int", Properties: []string{"read", "write"}},
				{ID: "push", Type: "esp.param.name", DataType: "string", Properties: []string{"read", "write"}},
			},
		})
		notifyWrite := map[string]interface{}{
			config.NotifyParamsKey: map[string]interface{}{"version": 2, "push": "x"},
			"Light":                map[string]interface{}{"Name": "Lamp"},
		}
		reportedParams := func() map[string]interface{} {
			testNode := node.NewNode(nodeID)
			shadow, err := testNode.ReadFromReportedShadow(rmngctx.NewRmngContextWithNode(context.Background(), testNode, nodeID))
			if err != nil {
				return nil
			}
			return shadow.Params
		}

		It("should refuse a node whose config declares notify as a device, writing nothing to its reported params", func() {
			seedDevice()
			Expect(sidewalktest.StoreConfig(nodeID, sidewalktest.Doc(withNotify, map[string]any{"Light.Power": 1}))).To(Succeed())

			Expect(handleToNode(ctx, event(notifyWrite))).To(Succeed())
			Expect(wireless.Sent).To(BeEmpty())
			Expect(reportedParams()).NotTo(HaveKey(config.NotifyParamsKey))
			Expect(reportedLight()).NotTo(HaveKey("Name"))
		})
	})
})
