// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package transport_test

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iotdataplane"
	iotdatatypes "github.com/aws/aws-sdk-go-v2/service/iotdataplane/types"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/codec"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/sidewalktest"
	sidewalktransport "github.com/espressif/esp-rainmaker-neo/src/sidewalk/transport"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// The two reads a from-node message can make, as the DynamoDB mock profiles them: the group row off the by-alias index, then the node record for its config.
const (
	indexRead  = group_node_db.GroupDeviceMappingTable + " Query"
	recordRead = node_details_db.NodeDetailsTable + " GetItem"
)

var _ = Describe("Sidewalk from-node", func() {
	var (
		ctx context.Context
		// The mocks TestSetup installs, kept so a spec that wraps a client can still read them.
		dynamo  *mock.DynamoDBMock
		shadows *mock.IoTDataPlaneMock
	)

	const (
		wirelessDeviceID = "11111111-2222-3333-4444-555555555555"
		nodeID           = "node-a1b2c3d4e5f6"
		groupID          = "group1"
		// The shadow the node's group row names; no group read is made to find it.
		shadowName = "params-" + groupID
		// The destination topic the rule selects, which the stack sets on the function.
		fromNodeTopic = "rmng/sidewalk/test-region/from_node"
	)

	nodeConfig := config.NodeCfg{
		Devices: []config.NodeCfgDevice{{
			ID: "Light",
			Params: []config.NodeCfgDeviceParam{
				{ID: "Power", Type: "esp.param.power", DataType: "bool",
					Properties: []string{"read", "write", "indexed"}},
				{ID: "Brightness", Type: "esp.param.brightness", DataType: "int"},
			},
		}, {
			ID:     "Thermostat",
			Params: []config.NodeCfgDeviceParam{{ID: "Mode", Type: "esp.param.mode", DataType: "string"}},
		}},
	}
	nodeDoc := sidewalktest.Doc(nodeConfig, map[string]any{"Light.Power": 5, "Light.Brightness": 6, "Thermostat.Mode": 12})
	// Mode is an enum with "heat" at index 1.
	sidewalktest.SetValidStrs(nodeDoc, "Thermostat.Mode", "off", "heat")
	// unknownID is an id no parameter in nodeDoc has.
	const unknownID = 0x60

	// powerOn is Power=true, encoded the way the device would encode it. Power is indexed.
	powerOn := func() []byte {
		keys, err := codec.BuildKeyTable(nodeDoc)
		Expect(err).To(BeNil())
		entry, ok := keys.Lookup("Light", "Power")
		Expect(ok).To(BeTrue())
		entry.Value = true
		frame, err := codec.EncodeFrame([]codec.Entry{entry})
		Expect(err).To(BeNil())
		return frame
	}
	fromNode := func() string { return base64.StdEncoding.EncodeToString(powerOn()) }

	// brightness is Brightness=level, a parameter the config does not index.
	brightness := func(level int) []byte {
		keys, err := codec.BuildKeyTable(nodeDoc)
		Expect(err).To(BeNil())
		entry, ok := keys.Lookup("Light", "Brightness")
		Expect(ok).To(BeTrue())
		entry.Value = level
		frame, err := codec.EncodeFrame([]codec.Entry{entry})
		Expect(err).To(BeNil())
		return frame
	}
	unindexed := func() string { return base64.StdEncoding.EncodeToString(brightness(40)) }
	dimmed := func() string { return base64.StdEncoding.EncodeToString(brightness(10)) }

	// onTopic is body as the from-node rule passes it, published on topic.
	onTopic := func(topic string, body map[string]any) json.RawMessage {
		raw, err := json.Marshal(map[string]any{"topic": topic, "from_node": body})
		Expect(err).To(BeNil())
		return raw
	}

	fromNodeBody := func(deviceID, sentAt, payload string) map[string]any {
		return map[string]any{
			"PayloadData":      payload,
			"WirelessDeviceId": deviceID,
			"WirelessMetadata": map[string]any{
				"Sidewalk": map[string]any{
					"Seq":       3,
					"Timestamp": sentAt,
					"LinkType":  "LoRa",
					"Rssi":      -22,
				},
			},
		}
	}
	fromNodeWith := func(deviceID, sentAt, payload string) json.RawMessage {
		return onTopic(fromNodeTopic, fromNodeBody(deviceID, sentAt, payload))
	}
	now := func() string { return time.Now().Format(time.RFC3339) }
	future := func() string { return time.Now().Add(72 * time.Hour).Format(time.RFC3339) }
	fromNodeEvent := func(deviceID, sentAt string) json.RawMessage {
		return fromNodeWith(deviceID, sentAt, "ZjRlNjY1ZWNlNw==")
	}

	// seedNode leaves the node claimed, grouped and resolvable by its wireless device id.
	seedNode := func() {
		Expect(sidewalktest.ClaimNode(nodeID, wirelessDeviceID)).To(Succeed())
		Expect(sidewalktest.GroupNode(groupID, nodeID, sidewalktransport.Name)).To(Succeed())
	}

	seedConfig := func() {
		Expect(sidewalktest.StoreConfig(nodeID, nodeDoc)).To(Succeed())
	}
	// seedInvalidConfig stores a config whose two params share an id.
	seedInvalidConfig := func() {
		Expect(sidewalktest.StoreConfig(nodeID,
			sidewalktest.Doc(nodeConfig, map[string]any{"Light.Power": 1, "Light.Brightness": 1}))).To(Succeed())
	}

	// seedRecordedConfig stores a config whose Brightness is a time_series param.
	seedRecordedConfig := func() {
		recorded := config.NodeCfg{Devices: []config.NodeCfgDevice{{ID: "Light", Params: []config.NodeCfgDeviceParam{
			{ID: "Brightness", Type: "esp.param.brightness", DataType: "int", Properties: []string{"read", "time_series"}},
		}}}}
		Expect(sidewalktest.StoreConfig(nodeID, sidewalktest.Doc(recorded, map[string]any{"Light.Brightness": 6}))).To(Succeed())
	}

	// reads is every DynamoDB call since the profile was last reset, as "table Operation"; an index query is profiled under its table.
	reads := func() []string {
		profile := dynamo.ProfileGet()
		var calls []string
		for table, access := range profile.Accesses {
			for _, op := range access.Operations {
				calls = append(calls, table+" "+op.Name)
			}
		}
		return calls
	}

	// handle runs raw through the handler with the read profile cleared, so reads() holds the from-node message's own reads only.
	handle := func(raw json.RawMessage) error {
		dynamo.ProfileReset()
		return sidewalktransport.Transport{}.FromNode(ctx, raw)
	}

	reported := func() map[string]interface{} {
		raw, err := shadows.GetDirect(nodeID, shadowName)
		Expect(err).To(BeNil())
		var shadow struct {
			State struct {
				Reported map[string]interface{} `json:"reported"`
			} `json:"state"`
		}
		Expect(json.Unmarshal(raw, &shadow)).To(Succeed())
		return shadow.State.Reported
	}

	shadowParams := func() map[string]interface{} {
		params, _ := reported()["params"].(map[string]interface{})
		return params
	}

	BeforeEach(func() {
		ctx = context.Background()
		test_utils.TestSetup()
		dynamo = awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		test_utils.AddAliasIndex(dynamo, sidewalktransport.Name)
		shadows = awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
		Expect(os.Setenv(sidewalk.FromNodeTopicEnv, fromNodeTopic)).To(Succeed())
		DeferCleanup(os.Unsetenv, sidewalk.FromNodeTopicEnv)
	})

	It("should drop a message the shadow refuses for its content, which no retry changes", func() {
		seedNode()
		seedConfig()
		awscommon.SetIoTDataPlaneClient(shadowFailure{IoTDataPlaneClientInterface: shadows, shadow: shadowName, err: &iotdatatypes.RequestEntityTooLargeException{}})
		Expect(handle(fromNodeWith(wirelessDeviceID, now(), fromNode()))).To(Succeed())
	})

	DescribeTable("should drop a message IoT Core denies the Lambda, which no retry fixes, and return any other refusal for a retry",
		func(refuse func(awscommon.IoTDataPlaneClientInterface, error) awscommon.IoTDataPlaneClientInterface, err error, dropped bool) {
			seedNode()
			seedRecordedConfig()
			awscommon.SetIoTDataPlaneClient(refuse(shadows, err))

			handled := handle(fromNodeWith(wirelessDeviceID, now(), unindexed()))

			if dropped {
				Expect(handled).To(Succeed())
			} else {
				Expect(handled).To(MatchError(err))
			}
		},
		Entry("the points publish, unauthorized", refusePublish, &iotdatatypes.UnauthorizedException{}, true),
		Entry("the points publish, 403", refusePublish, httpError(http.StatusForbidden), true),
		Entry("the points publish, 503", refusePublish, httpError(http.StatusServiceUnavailable), false),
		Entry("the shadow write, unauthorized", refuseShadow, &iotdatatypes.UnauthorizedException{}, true),
		Entry("the shadow write, 403", refuseShadow, httpError(http.StatusForbidden), true),
		Entry("the shadow write, 503", refuseShadow, httpError(http.StatusServiceUnavailable), false),
	)

	It("should drop a malformed event without failing the invocation", func() {
		Expect(handle(json.RawMessage(`not json`))).To(Succeed())
		Expect(reads()).To(BeEmpty())
	})

	DescribeTable("should drop a from-node message not published on the destination topic, reading and writing nothing",
		func(raw func() json.RawMessage) {
			seedNode()
			seedConfig()
			Expect(handle(raw())).To(Succeed())
			Expect(reads()).To(BeEmpty())
			Expect(shadows.Shadows).NotTo(HaveKey(nodeID))
		},
		Entry("one sent through Basic Ingest, projected without its prefix", func() json.RawMessage {
			return onTopic("rainmaker/nodes/"+nodeID+"/to_cloud", fromNodeBody(wirelessDeviceID, now(), fromNode()))
		}),
		Entry("another deployment's destination topic", func() json.RawMessage {
			return onTopic("rmng/sidewalk/other-region/from_node", fromNodeBody(wirelessDeviceID, now(), fromNode()))
		}),
		Entry("the bare message, as a rule projecting no topic passes it", func() json.RawMessage {
			raw, err := json.Marshal(fromNodeBody(wirelessDeviceID, now(), fromNode()))
			Expect(err).To(BeNil())
			return raw
		}),
	)

	It("should drop every from-node message when the stack set no destination topic", func() {
		seedNode()
		seedConfig()
		Expect(os.Unsetenv(sidewalk.FromNodeTopicEnv)).To(Succeed())
		Expect(handle(fromNodeWith(wirelessDeviceID, now(), fromNode()))).To(Succeed())
	})

	DescribeTable("should drop a from-node message every local check refuses before reading anything",
		func(raw func() json.RawMessage) {
			seedNode()
			seedConfig()
			Expect(handle(raw())).To(Succeed())
			Expect(reads()).To(BeEmpty())
			Expect(shadows.Shadows).NotTo(HaveKey(nodeID))
		},
		Entry("an event carrying no wireless device id", func() json.RawMessage {
			return fromNodeEvent("", now())
		}),
		Entry("a payload that is not base64", func() json.RawMessage {
			return fromNodeWith(wirelessDeviceID, now(), "!!!not base64!!!")
		}),
		Entry("a from-node message stamped implausibly far in the future", func() json.RawMessage {
			return fromNodeWith(wirelessDeviceID, future(), fromNode())
		}),
	)

	It("should drop a from-node message from a device no group row names after the one index read", func() {
		// A device AWS knows about and we do not: never claimed here, or replaced by a re-mint. Retrying cannot help.
		Expect(handle(fromNodeEvent("no-such-device", now()))).To(Succeed())
		Expect(reads()).To(ConsistOf(indexRead))
	})

	It("should refuse a device two group rows name without an error, so no batch is poisoned", func() {
		const twinID = "node-b1b2c3d4e5f6"
		seedNode()
		seedConfig()
		Expect(sidewalktest.ClaimNode(twinID, wirelessDeviceID)).To(Succeed())
		Expect(sidewalktest.GroupNode("group2", twinID, sidewalktransport.Name)).To(Succeed())

		Expect(handle(fromNodeWith(wirelessDeviceID, now(), fromNode()))).To(Succeed())
		Expect(reads()).To(ConsistOf(indexRead))
		Expect(shadows.Shadows).NotTo(HaveKey(nodeID))
	})

	It("should drop a from-node message for a node a Wi-Fi claim moved after the one index read, though its record still names the device", func() {
		seedNode()
		seedConfig()
		// The claim moves the row onto MQTT, dropping its alias, before it changes the record.
		Expect(sidewalktest.GroupNode(groupID, nodeID, "")).To(Succeed())
		Expect(node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor())).
			ClaimDirectNode(nodeID, sidewalktransport.Name, nil, nil)).To(Succeed())

		Expect(handle(fromNodeWith(wirelessDeviceID, now(), fromNode()))).To(Succeed())
		Expect(reads()).To(ConsistOf(indexRead))
		Expect(shadows.Shadows).NotTo(HaveKey(nodeID))
	})

	DescribeTable("should drop a from-node message the stored config cannot decode after the row and the record",
		func(seed func(), payload func() string) {
			seedNode()
			seed()
			Expect(handle(fromNodeWith(wirelessDeviceID, now(), payload()))).To(Succeed())
			Expect(reads()).To(ConsistOf(indexRead, recordRead))
			Expect(shadows.Shadows).NotTo(HaveKey(nodeID))
		},
		Entry("a node with no stored config yet", func() {}, fromNode),
		Entry("a node whose stored config has invalid ids", seedInvalidConfig, fromNode),
		Entry("an enum index past valid_strs", seedConfig, func() string {
			return base64.StdEncoding.EncodeToString([]byte{0xA1, 0x0C, 0x05})
		}),
	)

	Context("with ids the stored config does not give", func() {
		// frame is {0x63: value, 5: true}: an unknown id carrying value, then Light.Power, which is indexed.
		frame := func(value ...byte) string {
			raw := append([]byte{0xA2, 0x18, 0x63}, value...)
			return base64.StdEncoding.EncodeToString(append(raw, 0x05, 0xF5))
		}

		DescribeTable("should write the known params, marking the node online, and count the from-node message partial",
			func(payload func() string) {
				seedNode()
				seedConfig()
				counting := &countingShadows{IoTDataPlaneClientInterface: awscommon.GetIoTDataPlaneClient()}
				awscommon.SetIoTDataPlaneClient(counting)

				Expect(handle(fromNodeWith(wirelessDeviceID, now(), payload()))).To(Succeed())

				Expect(reads()).To(ConsistOf(indexRead, recordRead))
				Expect(counting.names()).To(ConsistOf(shadowName, "iparams"))
				Expect(shadowParams()).To(Equal(map[string]interface{}{"Light": map[string]interface{}{"Power": true}}))
				Expect(reported()).To(HaveKeyWithValue("online", true))
				testNode := node.NewNode(nodeID)
				indexed, err := testNode.ReadFromIndexedReportedShadow(rmngctx.NewRmngContextWithNode(context.Background(), testNode, nodeID))
				Expect(err).To(BeNil())
				Expect(indexed.Params).To(Equal(map[string]interface{}{"Light": map[string]interface{}{"Power": true}}))
				Expect(indexed.Online).To(HaveValue(BeTrue()))
			},
			Entry("an unknown bool", func() string { return frame(0xF5) }),
			Entry("an unknown integer", func() string { return frame(0x39, 0x01, 0x2B) }),
			Entry("an unknown text string", func() string { return frame(0x64, 'h', 'e', 'a', 't') }),
			Entry("an unknown half", func() string { return frame(0xF9, 0x4D, 0xA0) }),
			Entry("an unknown double", func() string { return frame(0xFB, 0x3F, 0xB9, 0x99, 0x99, 0x99, 0x99, 0x99, 0x9A) }),
			Entry("an unknown null", func() string { return frame(0xF6) }),
			Entry("an unknown id beside the sequence key", func() string {
				return base64.StdEncoding.EncodeToString([]byte{0xA3, 0x20, 0x07, 0x18, 0x63, 0xF5, 0x05, 0xF5})
			}),
		)

		It("should drop a frame carrying only unknown ids as undecodable, writing nothing", func() {
			seedNode()
			seedConfig()
			// The renamed-parameter case: firmware moved beyond the stored config. Retrying cannot help.
			frame, err := codec.EncodeFrame([]codec.Entry{
				{ID: unknownID, Device: "Light", Param: "Renamed", Type: codec.TypeBool, Value: true},
			})
			Expect(err).To(BeNil())
			Expect(handle(fromNodeWith(wirelessDeviceID, now(), base64.StdEncoding.EncodeToString(frame)))).To(Succeed())
			Expect(reads()).To(ConsistOf(indexRead, recordRead))
			Expect(shadows.Shadows).NotTo(HaveKey(nodeID))
		})
	})

	It("should mark online a node whose shadow reads offline, as when the config hook never ran", func() {
		seedNode()
		seedConfig()
		target := node.NewNode(nodeID)
		target.SetNodesGroups(group_node_db.NodesGroups{Group: groupID})
		Expect(target.WriteToReportedShadow(rmngctx.NewRmngContextWithNode(context.Background(), target, nodeID),
			node.ReportedOrDesiredShadow{Online: utils.Ptr(false)})).To(Succeed())
		Expect(reported()).To(HaveKeyWithValue("online", false))

		Expect(handle(fromNodeWith(wirelessDeviceID, now(), unindexed()))).To(Succeed())
		Expect(reported()).To(HaveKeyWithValue("online", true))
	})

	It("should drop a from-node message for a node removed from its group after the one index read", func() {
		// A removal keeps the device, which may go on transmitting.
		seedNode()
		seedConfig()
		Expect(group_node_db.NewGroupNodeDB(rmngctx.NewRmngContext(utils.NewSystemActor())).
			RemoveNode(groupID, nodeID)).To(Succeed())

		Expect(handle(fromNodeWith(wirelessDeviceID, now(), fromNode()))).To(Succeed())
		Expect(reads()).To(ConsistOf(indexRead))
		Expect(shadows.Shadows).NotTo(HaveKey(nodeID))
	})

	DescribeTable("should drop a from-node message whose group row naming the device is not a Sidewalk node's after the one index read, writing nothing",
		func(nodeTransports group_node_db.NodeTransports) {
			Expect(sidewalktest.ClaimNode(nodeID, wirelessDeviceID)).To(Succeed())
			nodeTransports.Alias = wirelessDeviceID
			Expect(group_node_db.NewGroupNodeDB(rmngctx.NewRmngContext(utils.NewSystemActor())).
				AddNode(groupID, nodeID, nodeTransports, nil)).To(Succeed())
			seedConfig()

			Expect(handle(fromNodeWith(wirelessDeviceID, now(), fromNode()))).To(Succeed())
			Expect(reads()).To(ConsistOf(indexRead))
			Expect(shadows.Shadows).NotTo(HaveKey(nodeID))
		},
		Entry("a Wi-Fi row", group_node_db.MQTTNode),
		Entry("a Matter row", group_node_db.MQTTMatterNode),
		Entry("a row with no transports", group_node_db.NodeTransports{}),
		Entry("another plugin's row", group_node_db.PluginNode("othertype", false)),
	)

	It("should refuse a node two group rows name without an error, which the next from-node message reads again", func() {
		seedNode()
		seedConfig()
		Expect(sidewalktest.GroupNode("group2", nodeID, sidewalktransport.Name)).To(Succeed())

		Expect(handle(fromNodeWith(wirelessDeviceID, now(), fromNode()))).To(Succeed())
		Expect(reads()).To(ConsistOf(indexRead))
		Expect(shadows.Shadows).NotTo(HaveKey(nodeID))
	})

	It("should decode a from-node message and write it to the shadow its group row names, with the frame's send time and link", func() {
		seedNode()
		seedConfig()
		_, err := group_node_db.NewGroupNodeDB(rmngctx.NewRmngContext(utils.NewSystemActor())).
			UpdateSubGroup(groupID, nodeID, "sub1", group_node_db.SubGroupOperationTypeAdd)
		Expect(err).To(BeNil())

		sentAt := time.Now().Add(-time.Minute).Truncate(time.Second)
		Expect(handle(fromNodeWith(wirelessDeviceID, sentAt.Format(time.RFC3339), fromNode()))).To(Succeed())

		// The same named shadow a Wi-Fi device writes, which is what keeps the app's live updates and every integration working unchanged.
		raw, err := shadows.GetDirect(nodeID, shadowName+"-sub1")
		Expect(err).To(BeNil())
		Expect(raw).To(MatchJSON(fmt.Sprintf(
			`{"state":{"reported":{"online":true,"params":{"Light":{"Power":true}},"sidewalk":{"sent_at":%d,"link":"LoRa"}}}}`,
			sentAt.UnixMilli())))
	})

	It("should cost one index read, one GetItem, and one shadow write", func() {
		seedNode()
		seedConfig()
		counting := &countingShadows{IoTDataPlaneClientInterface: awscommon.GetIoTDataPlaneClient()}
		awscommon.SetIoTDataPlaneClient(counting)

		// Brightness is not indexed, so nothing is mirrored to iparams.
		Expect(handle(fromNodeWith(wirelessDeviceID, now(), unindexed()))).To(Succeed())

		Expect(reads()).To(ConsistOf(indexRead, recordRead))
		profile := dynamo.ProfileGet()
		_, writes := profile.TotalCounts()
		Expect(writes).To(BeZero())
		Expect(counting.names()).To(Equal([]string{shadowName}))
		Expect(reported()).To(HaveKeyWithValue("online", true))
	})

	It("should publish the node's trigger results through Basic Ingest, still after two reads and one shadow read", func() {
		seedNode()
		seedConfig()
		_, err := node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor())).UpdateServiceDataWithVersion(nodeID, "trigger", map[string]any{
			"triggers": []any{map[string]any{"id": "t1", "path": "Light.Brightness", "operator": "gt", "value": 30}},
		})
		Expect(err).To(BeNil())

		Expect(handle(fromNodeWith(wirelessDeviceID, now(), unindexed()))).To(Succeed())

		Expect(reads()).To(ConsistOf(indexRead, recordRead))
		// The one shadow read: the frame gives a trigger a result, so the value before it tells a flip.
		Expect(shadows.GetThingShadowCalls).To(HaveLen(1))
		Expect(shadows.PublishCalls).To(HaveLen(1))
		Expect(*shadows.PublishCalls[0].Topic).To(Equal("$aws/rules/node_notify_rule/rainmaker/nodes/" + nodeID + "/notify/" + groupID))
		Expect(string(shadows.PublishCalls[0].Payload)).To(MatchJSON(`{"notify":{"automation":{"trigger":[{"id":"t1","value":true}]}}}`))
	})

	It("should evaluate a trigger on a float param with a fractional step", func() {
		seedNode()
		doc := sidewalktest.Doc(nodeConfig, map[string]any{"Light.Power": 5, "Light.Brightness": 6, "Thermostat.Mode": 12})
		sidewalktest.SetValidStrs(doc, "Thermostat.Mode", "off", "heat")
		light := doc["devices"].([]interface{})[0].(map[string]interface{})
		light["params"] = append(light["params"].([]interface{}), map[string]interface{}{
			"id": "Temperature", "data_type": "float", "bounds": map[string]interface{}{"min": 0, "max": 50, "step": 0.5}, codec.CodeField: 7,
		})
		Expect(sidewalktest.StoreConfig(nodeID, doc)).To(Succeed())
		_, err := node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor())).UpdateServiceDataWithVersion(nodeID, "trigger", map[string]any{
			"triggers": []any{map[string]any{"id": "t1", "path": "Light.Temperature", "operator": "gt", "value": 20.5}},
		})
		Expect(err).To(BeNil())
		keys, err := codec.BuildKeyTable(doc)
		Expect(err).To(BeNil())
		entry, ok := keys.Lookup("Light", "Temperature")
		Expect(ok).To(BeTrue())
		entry.Value = 21.5
		frame, err := codec.EncodeFrame([]codec.Entry{entry})
		Expect(err).To(BeNil())

		Expect(handle(fromNodeWith(wirelessDeviceID, now(), base64.StdEncoding.EncodeToString(frame)))).To(Succeed())

		Expect(reads()).To(ConsistOf(indexRead, recordRead))
		// The one shadow read: the frame gives a trigger a result, so the value before it tells a flip.
		Expect(shadows.GetThingShadowCalls).To(HaveLen(1))
		Expect(shadows.PublishCalls).To(HaveLen(1))
		Expect(string(shadows.PublishCalls[0].Payload)).To(MatchJSON(`{"notify":{"automation":{"trigger":[{"id":"t1","value":true}]}}}`))
	})

	It("should record a time_series float param with a fractional step, still after two reads", func() {
		seedNode()
		doc := sidewalktest.Doc(nodeConfig, map[string]any{"Light.Power": 5, "Light.Brightness": 6, "Thermostat.Mode": 12})
		sidewalktest.SetValidStrs(doc, "Thermostat.Mode", "off", "heat")
		light := doc["devices"].([]interface{})[0].(map[string]interface{})
		light["params"] = append(light["params"].([]interface{}), map[string]interface{}{
			"id": "Temperature", "data_type": "float", "properties": []interface{}{"read", "time_series"}, "bounds": map[string]interface{}{"min": 0, "max": 50, "step": 0.5}, codec.CodeField: 7,
		})
		Expect(sidewalktest.StoreConfig(nodeID, doc)).To(Succeed())
		keys, err := codec.BuildKeyTable(doc)
		Expect(err).To(BeNil())
		entry, ok := keys.Lookup("Light", "Temperature")
		Expect(ok).To(BeTrue())
		entry.Value = 21.5
		frame, err := codec.EncodeFrame([]codec.Entry{entry})
		Expect(err).To(BeNil())
		sentAt := time.Now().Add(-time.Minute).Truncate(time.Second)

		Expect(handle(fromNodeWith(wirelessDeviceID, sentAt.Format(time.RFC3339), base64.StdEncoding.EncodeToString(frame)))).To(Succeed())

		Expect(reads()).To(ConsistOf(indexRead, recordRead))
		Expect(shadows.PublishCalls).To(HaveLen(1))
		Expect(*shadows.PublishCalls[0].Topic).To(Equal("$aws/rules/node_ts_batch_rule/rainmaker/nodes/" + nodeID + "/ts/" + groupID + "/batch"))
		Expect(string(shadows.PublishCalls[0].Payload)).To(MatchJSON(fmt.Sprintf(`{"data":[{"k":"Light.Temperature","dt":"float","t":%d,"v":21.5}]}`, sentAt.UnixMilli())))
	})

	Context("when IoT Core fails the trigger results publish", func() {
		BeforeEach(func() {
			seedNode()
			seedConfig()
			_, err := node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor())).UpdateServiceDataWithVersion(nodeID, "trigger", map[string]any{
				"triggers": []any{map[string]any{"id": "t1", "path": "Light.Brightness", "operator": "gt", "value": 30}},
			})
			Expect(err).To(BeNil())
		})

		It("should drop the message for an InvalidRequestException, which no retry changes", func() {
			awscommon.SetIoTDataPlaneClient(mock.PublishFailure{IoTDataPlaneClientInterface: shadows, Err: &iotdatatypes.InvalidRequestException{}})
			Expect(handle(fromNodeWith(wirelessDeviceID, now(), unindexed()))).To(Succeed())
			Expect(shadowParams()).NotTo(BeEmpty())
		})

		It("should drop the message for a denial, which no retry changes", func() {
			awscommon.SetIoTDataPlaneClient(mock.PublishFailure{IoTDataPlaneClientInterface: shadows, Err: &iotdatatypes.UnauthorizedException{}})
			Expect(handle(fromNodeWith(wirelessDeviceID, now(), unindexed()))).To(Succeed())
			Expect(shadowParams()).NotTo(BeEmpty())
		})

		It("should return any other failure, such as throttling, for Lambda to retry", func() {
			awscommon.SetIoTDataPlaneClient(mock.PublishFailure{IoTDataPlaneClientInterface: shadows, Err: &iotdatatypes.ThrottlingException{}})
			err := handle(fromNodeWith(wirelessDeviceID, now(), unindexed()))
			var throttled *iotdatatypes.ThrottlingException
			Expect(errors.As(err, &throttled)).To(BeTrue())
		})
	})

	It("should publish the trigger results and record a time_series param from one frame through Basic Ingest, the point stamped with the frame's send time, still after two reads", func() {
		seedNode()
		recorded := config.NodeCfg{Devices: []config.NodeCfgDevice{{ID: "Light", Params: []config.NodeCfgDeviceParam{
			{ID: "Brightness", Type: "esp.param.brightness", DataType: "int", Properties: []string{"read", "time_series"}},
		}}}}
		Expect(sidewalktest.StoreConfig(nodeID, sidewalktest.Doc(recorded, map[string]any{"Light.Brightness": 6}))).To(Succeed())
		_, err := node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor())).UpdateServiceDataWithVersion(nodeID, "trigger", map[string]any{
			"triggers": []any{map[string]any{"id": "t1", "path": "Light.Brightness", "operator": "gt", "value": 30}},
		})
		Expect(err).To(BeNil())
		sentAt := time.Now().Add(-time.Minute).Truncate(time.Second)

		Expect(handle(fromNodeWith(wirelessDeviceID, sentAt.Format(time.RFC3339), unindexed()))).To(Succeed())

		Expect(reads()).To(ConsistOf(indexRead, recordRead))
		// The one shadow read: the frame gives a trigger a result, so the value before it tells a flip.
		Expect(shadows.GetThingShadowCalls).To(HaveLen(1))
		published := map[string]string{}
		for _, call := range shadows.PublishCalls {
			published[*call.Topic] = string(call.Payload)
		}
		Expect(published).To(HaveLen(2))
		Expect(published).To(HaveKeyWithValue("$aws/rules/node_notify_rule/rainmaker/nodes/"+nodeID+"/notify/"+groupID, MatchJSON(`{"notify":{"automation":{"trigger":[{"id":"t1","value":true}]}}}`)))
		Expect(published).To(HaveKeyWithValue("$aws/rules/node_ts_batch_rule/rainmaker/nodes/"+nodeID+"/ts/"+groupID+"/batch", MatchJSON(fmt.Sprintf(`{"data":[{"k":"Light.Brightness","dt":"int","t":%d,"v":40}]}`, sentAt.UnixMilli()))))
	})

	Describe("trigger results before the shadow write", func() {
		notifyTopic := "$aws/rules/node_notify_rule/rainmaker/nodes/" + nodeID + "/notify/" + groupID

		BeforeEach(func() {
			seedNode()
			seedRecordedConfig()
			_, err := node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor())).UpdateServiceDataWithVersion(nodeID, "trigger", map[string]any{
				"triggers": []any{map[string]any{"id": "t1", "path": "Light.Brightness", "operator": "gt", "value": 30}},
			})
			Expect(err).To(BeNil())
		})

		It("should return a throttled results publish, and send the same points and the results when the message is retried", func() {
			throttled := &iotdatatypes.ThrottlingException{}
			message := fromNodeWith(wirelessDeviceID, now(), unindexed())

			awscommon.SetIoTDataPlaneClient(mock.PublishFailure{IoTDataPlaneClientInterface: shadows, Err: throttled, Topic: notifyTopic})
			Expect(handle(message)).To(MatchError(throttled))
			awscommon.SetIoTDataPlaneClient(shadows)
			Expect(handle(message)).To(Succeed())

			topics := []string{}
			for _, call := range shadows.PublishCalls {
				topics = append(topics, *call.Topic)
			}
			// The failed attempt wrote nothing, so the retry reads the same value before and sends the same results.
			Expect(topics).To(Equal([]string{notifyTopic, notifyTopic, topics[2]}))
			Expect(topics[2]).To(HaveSuffix("/batch"))
			Expect(shadows.PublishCalls[1].Payload).To(MatchJSON(shadows.PublishCalls[0].Payload))
		})

		It("should publish a flip, told from the shadow before the frame", func() {
			Expect(handle(fromNodeWith(wirelessDeviceID, now(), unindexed()))).To(Succeed())
			Expect(handle(fromNodeWith(wirelessDeviceID, now(), dimmed()))).To(Succeed())
			var results []string
			for _, call := range shadows.PublishCalls {
				if *call.Topic == notifyTopic {
					results = append(results, string(call.Payload))
				}
			}
			Expect(results).To(HaveExactElements(
				MatchJSON(`{"notify":{"automation":{"trigger":[{"id":"t1","value":true}]}}}`),
				MatchJSON(`{"notify":{"automation":{"trigger":[{"id":"t1","value":false}]}}}`),
			))
		})

		It("should drop only the results IoT Core refuses as invalid, still writing the params and the points", func() {
			awscommon.SetIoTDataPlaneClient(mock.PublishFailure{IoTDataPlaneClientInterface: shadows, Err: &iotdatatypes.InvalidRequestException{}, Topic: notifyTopic})

			Expect(handle(fromNodeWith(wirelessDeviceID, now(), unindexed()))).To(Succeed())

			Expect(shadows.PublishCalls).To(HaveLen(2))
			Expect(*shadows.PublishCalls[1].Topic).To(HaveSuffix("/batch"))
			Expect(shadowParams()).NotTo(BeEmpty())
		})
	})

	It("should drop the message for a points publish IoT Core refuses as invalid, which no retry changes", func() {
		seedNode()
		seedRecordedConfig()
		awscommon.SetIoTDataPlaneClient(mock.PublishFailure{IoTDataPlaneClientInterface: shadows, Err: &iotdatatypes.InvalidRequestException{}})

		Expect(handle(fromNodeWith(wirelessDeviceID, now(), unindexed()))).To(Succeed())

		Expect(shadowParams()).NotTo(BeEmpty())
	})

	It("should return a throttled points publish, and send the same points when the message is retried", func() {
		seedNode()
		seedRecordedConfig()
		throttled := &iotdatatypes.ThrottlingException{}
		sentAt := time.Now().Add(-time.Minute).Truncate(time.Second)
		message := fromNodeWith(wirelessDeviceID, sentAt.Format(time.RFC3339), unindexed())

		awscommon.SetIoTDataPlaneClient(mock.PublishFailure{IoTDataPlaneClientInterface: shadows, Err: throttled})
		Expect(handle(message)).To(MatchError(throttled))
		awscommon.SetIoTDataPlaneClient(shadows)
		Expect(handle(message)).To(Succeed())

		Expect(shadows.PublishCalls).To(HaveLen(2))
		refused, retried := shadows.PublishCalls[0], shadows.PublishCalls[1]
		Expect(string(refused.Payload)).To(MatchJSON(fmt.Sprintf(`{"data":[{"k":"Light.Brightness","dt":"int","t":%d,"v":40}]}`, sentAt.UnixMilli())))
		Expect(retried.Payload).To(MatchJSON(refused.Payload))
		Expect(retried.Topic).To(Equal(refused.Topic))
	})

	It("should key apart two frames sent within one second, as AWS stamps them to the nanosecond", func() {
		seedNode()
		seedRecordedConfig()
		first := time.Now().Add(-time.Minute).Truncate(time.Second).Add(100*time.Millisecond + 123456*time.Nanosecond)
		second := first.Add(800 * time.Millisecond)

		Expect(handle(fromNodeWith(wirelessDeviceID, first.Format(time.RFC3339Nano), unindexed()))).To(Succeed())
		Expect(handle(fromNodeWith(wirelessDeviceID, second.Format(time.RFC3339Nano), unindexed()))).To(Succeed())

		Expect(shadows.PublishCalls).To(HaveLen(2))
		Expect(string(shadows.PublishCalls[0].Payload)).To(MatchJSON(fmt.Sprintf(`{"data":[{"k":"Light.Brightness","dt":"int","t":%d,"v":40}]}`, first.UnixMilli())))
		Expect(string(shadows.PublishCalls[1].Payload)).To(MatchJSON(fmt.Sprintf(`{"data":[{"k":"Light.Brightness","dt":"int","t":%d,"v":40}]}`, second.UnixMilli())))
	})

	It("should write the params and iparams shadows concurrently for an indexed parameter, still after two reads", func() {
		seedNode()
		seedConfig()
		concurrent := &concurrentShadows{IoTDataPlaneClientInterface: awscommon.GetIoTDataPlaneClient()}
		concurrent.arrived.Add(2)
		awscommon.SetIoTDataPlaneClient(concurrent)

		Expect(handle(fromNodeWith(wirelessDeviceID, now(), fromNode()))).To(Succeed())

		Expect(reads()).To(ConsistOf(indexRead, recordRead))
		Expect(shadowParams()["Light"]).To(HaveKeyWithValue("Power", true))
		testNode := node.NewNode(nodeID)
		indexed, err := testNode.ReadFromIndexedReportedShadow(rmngctx.NewRmngContextWithNode(context.Background(), testNode, nodeID))
		Expect(err).To(BeNil())
		Expect(indexed.Params).To(HaveKeyWithValue("Light", HaveKeyWithValue("Power", true)))
	})

	DescribeTable("should return either shadow write's failure, so the from-node message is retried",
		func(failing string) {
			seedNode()
			seedConfig()
			throttled := errors.New("ThrottlingException")
			awscommon.SetIoTDataPlaneClient(shadowFailure{
				IoTDataPlaneClientInterface: awscommon.GetIoTDataPlaneClient(), shadow: failing, err: throttled,
			})

			// Power is indexed, so both shadows are written.
			Expect(handle(fromNodeWith(wirelessDeviceID, now(), fromNode()))).To(MatchError(throttled))
		},
		Entry("the params shadow", shadowName),
		Entry("the iparams shadow", "iparams"),
	)

	DescribeTable("should return a shadow write that panics as an error, so the from-node message is retried",
		func(failing string) {
			seedNode()
			seedConfig()
			awscommon.SetIoTDataPlaneClient(shadowFailure{
				IoTDataPlaneClientInterface: awscommon.GetIoTDataPlaneClient(), shadow: failing, panics: true,
			})

			Expect(handle(fromNodeWith(wirelessDeviceID, now(), fromNode()))).To(MatchError(ContainSubstring("panicked")))
		},
		Entry("the params shadow", shadowName),
		Entry("the iparams shadow", "iparams"),
	)

	It("should write no notify map, on the first from-node message or any later one, and read no shadow", func() {
		seedNode()
		seedConfig()
		iotData := shadows

		first := time.Now().Add(-time.Hour)
		shadowReads := iotData.GetThingShadowCalls
		Expect(handle(fromNodeWith(wirelessDeviceID, first.Format(time.RFC3339), fromNode()))).To(Succeed())
		Expect(iotData.GetThingShadowCalls).To(Equal(shadowReads))
		Expect(shadowParams()).NotTo(HaveKey("notify"))

		// A Sidewalk from-node message triggers no notification.
		shadowReads = iotData.GetThingShadowCalls
		Expect(handle(fromNodeWith(wirelessDeviceID, now(), fromNode()))).To(Succeed())
		Expect(iotData.GetThingShadowCalls).To(Equal(shadowReads))
		Expect(shadowParams()).NotTo(HaveKey("notify"))
	})

	It("should write a late from-node message, stamped with its own send time", func() {
		seedNode()
		seedConfig()
		current := time.Now().Truncate(time.Second)
		Expect(handle(fromNodeWith(wirelessDeviceID, current.Format(time.RFC3339),
			base64.StdEncoding.EncodeToString(brightness(10))))).To(Succeed())

		late := current.Add(-30 * time.Minute)
		Expect(handle(fromNodeWith(wirelessDeviceID, late.Format(time.RFC3339),
			base64.StdEncoding.EncodeToString(brightness(20))))).To(Succeed())

		Expect(shadowParams()["Light"]).To(HaveKeyWithValue("Brightness", BeNumerically("==", 20)))
		Expect(reported()["sidewalk"]).To(HaveKeyWithValue("sent_at", BeNumerically("==", late.UnixMilli())))
	})

	It("should read a payload that arrives hex-wrapped", func() {
		seedNode()
		seedConfig()

		// IoT Wireless has been seen sending base64(hex(bytes)); AWS's own documented sample is that shape.
		wrapped := base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString(powerOn())))

		Expect(handle(fromNodeWith(wirelessDeviceID, now(), wrapped))).To(Succeed())
		Expect(shadowParams()["Light"]).To(HaveKeyWithValue("Power", true))
	})

	It("should write an enum's index as its string", func() {
		seedNode()
		seedConfig()

		// {12: 1}: Thermostat.Mode = "heat", as in the firmware spec.
		frame := base64.StdEncoding.EncodeToString([]byte{0xA1, 0x0C, 0x01})
		Expect(handle(fromNodeWith(wirelessDeviceID, now(), frame))).To(Succeed())
		Expect(shadowParams()["Thermostat"]).To(HaveKeyWithValue("Mode", "heat"))
	})

	It("should build no key table to decode with from a record with no configuration yet", func() {
		seedNode()
		details, err := sidewalktest.Record(nodeID)
		Expect(err).To(BeNil())

		_, _, err = sidewalk.NodeConfig(details)
		Expect(err).To(MatchError(sidewalk.ErrNoUsableConfig))
		Expect(errors.Is(err, sidewalk.ErrInvalidConfig)).To(BeFalse())
	})

	It("should write no notify params when the stored config declares a notify service with an id", func() {
		seedNode()
		withNotify := nodeConfig
		withNotify.Services = []config.NodeCfgService{{
			ID:     config.NotifyParamsKey,
			Params: []config.NodeCfgDeviceParam{{ID: "version", Type: "esp.param.version", DataType: "int"}},
		}}
		Expect(sidewalktest.StoreConfig(nodeID, sidewalktest.Doc(withNotify,
			map[string]any{"Light.Power": 5, "notify.version": 9}))).To(Succeed())

		// {9: 2}: notify.version = 2, had the key table been built.
		frame := base64.StdEncoding.EncodeToString([]byte{0xA1, 0x09, 0x02})
		Expect(handle(fromNodeWith(wirelessDeviceID, now(), frame))).To(Succeed())
		Expect(shadows.Shadows).NotTo(HaveKey(nodeID))
	})

	It("should mirror an indexed service parameter into the indexed shadow", func() {
		withService := nodeConfig
		withService.Services = []config.NodeCfgService{{
			ID: "System",
			Params: []config.NodeCfgDeviceParam{
				{ID: "Reboot", Type: "esp.param.reboot", DataType: "bool", Properties: []string{"read", "write", "indexed"}},
			},
		}}
		seedNode()
		Expect(sidewalktest.StoreConfig(nodeID, sidewalktest.Doc(withService, map[string]any{"System.Reboot": 9}))).To(Succeed())

		// {9: true}: System.Reboot = true.
		Expect(handle(fromNodeWith(wirelessDeviceID, now(), base64.StdEncoding.EncodeToString([]byte{0xA1, 0x09, 0xF5})))).To(Succeed())
		Expect(string(shadows.Shadows[nodeID]["iparams"])).To(ContainSubstring(`"System":{"Reboot":true}`))
	})

	It("should accept a from-node message whose send time is unparseable, treating it as current", func() {
		seedNode()
		seedConfig()
		before := time.Now().UnixMilli()
		Expect(handle(fromNodeWith(wirelessDeviceID, "not a timestamp", fromNode()))).To(Succeed())
		Expect(reported()["sidewalk"]).To(HaveKeyWithValue("sent_at", BeNumerically(">=", before)))
	})

	Describe("result", func() {
		DescribeTable("should return an error only for a failure a retry could fix, and write the shadow only for a message it decodes",
			func(setup func() json.RawMessage, wantErr, wantWritten bool) {
				err := handle(setup())
				if wantErr {
					Expect(err).To(HaveOccurred())
				} else {
					Expect(err).NotTo(HaveOccurred())
				}
				if wantWritten {
					Expect(shadowParams()).To(HaveKey("Light"))
				} else {
					Expect(shadows.Shadows).NotTo(HaveKey(nodeID))
				}
			},
			Entry("a from-node message written to the shadow", func() json.RawMessage {
				seedNode()
				seedConfig()
				return fromNodeWith(wirelessDeviceID, now(), fromNode())
			}, false, true),
			Entry("a late from-node message, which is still written", func() json.RawMessage {
				seedNode()
				seedConfig()
				return fromNodeWith(wirelessDeviceID, time.Now().Add(-time.Hour).Format(time.RFC3339), fromNode())
			}, false, true),
			Entry("a malformed event", func() json.RawMessage {
				return json.RawMessage(`not json`)
			}, false, false),
			Entry("an event naming no wireless device", func() json.RawMessage {
				return fromNodeEvent("", now())
			}, false, false),
			Entry("a payload that is not base64", func() json.RawMessage {
				seedNode()
				seedConfig()
				return fromNodeWith(wirelessDeviceID, now(), "!!!not base64!!!")
			}, false, false),
			Entry("a from-node message stamped implausibly far ahead", func() json.RawMessage {
				seedNode()
				seedConfig()
				return fromNodeWith(wirelessDeviceID, future(), fromNode())
			}, false, false),
			Entry("a device no group row names", func() json.RawMessage {
				return fromNodeEvent("no-such-device", now())
			}, false, false),
			Entry("a node a Wi-Fi claim moved", func() json.RawMessage {
				seedNode()
				seedConfig()
				Expect(sidewalktest.GroupNode(groupID, nodeID, "")).To(Succeed())
				Expect(node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor())).
					ClaimDirectNode(nodeID, sidewalktransport.Name, nil, nil)).To(Succeed())
				return fromNodeWith(wirelessDeviceID, now(), fromNode())
			}, false, false),
			Entry("a claimed node in no group", func() json.RawMessage {
				Expect(sidewalktest.ClaimNode(nodeID, wirelessDeviceID)).To(Succeed())
				seedConfig()
				return fromNodeWith(wirelessDeviceID, now(), fromNode())
			}, false, false),
			Entry("a frame carrying a key the stored config does not know beside a known one", func() json.RawMessage {
				seedNode()
				seedConfig()
				// {5: true, 0x60: true}
				frame := []byte{0xA2, 0x05, 0xF5, 0x18, unknownID, 0xF5}
				return fromNodeWith(wirelessDeviceID, now(), base64.StdEncoding.EncodeToString(frame))
			}, false, true),
			Entry("a node with no stored config yet", func() json.RawMessage {
				seedNode()
				return fromNodeWith(wirelessDeviceID, now(), fromNode())
			}, false, false),
			Entry("a node whose stored config has invalid ids", func() json.RawMessage {
				seedNode()
				seedInvalidConfig()
				return fromNodeWith(wirelessDeviceID, now(), fromNode())
			}, false, false),
			Entry("a device two group rows name, refused without an error", func() json.RawMessage {
				seedNode()
				Expect(sidewalktest.ClaimNode("node-b1b2c3d4e5f6", wirelessDeviceID)).To(Succeed())
				Expect(sidewalktest.GroupNode("group2", "node-b1b2c3d4e5f6", sidewalktransport.Name)).To(Succeed())
				return fromNodeWith(wirelessDeviceID, now(), fromNode())
			}, false, false),
			Entry("a wireless device lookup that fails, which is retried", func() json.RawMessage {
				seedNode()
				awscommon.SetDynamoDBClient(mock.TableReadFailure{
					DynamoDBClientInterface: awscommon.GetDynamoDBClient(), Table: group_node_db.GroupDeviceMappingTable,
					Err: errors.New("ProvisionedThroughputExceededException"),
				})
				return fromNodeWith(wirelessDeviceID, now(), fromNode())
			}, true, false),
			Entry("a node record read that fails, which is retried", func() json.RawMessage {
				seedNode()
				seedConfig()
				awscommon.SetDynamoDBClient(mock.TableReadFailure{
					DynamoDBClientInterface: awscommon.GetDynamoDBClient(), Table: node_details_db.NodeDetailsTable,
					Err: errors.New("ProvisionedThroughputExceededException"),
				})
				return fromNodeWith(wirelessDeviceID, now(), fromNode())
			}, true, false),
			Entry("a shadow write that fails, which is retried", func() json.RawMessage {
				seedNode()
				seedConfig()
				awscommon.SetIoTDataPlaneClient(mock.ShadowWriteFailure{
					IoTDataPlaneClientInterface: awscommon.GetIoTDataPlaneClient(), Err: errors.New("ThrottlingException"),
				})
				return fromNodeWith(wirelessDeviceID, now(), fromNode())
			}, true, false),
		)
	})
})

// countingShadows records the shadow every UpdateThingShadow names.
type countingShadows struct {
	awscommon.IoTDataPlaneClientInterface
	mu     sync.Mutex
	writes []string
}

func (c *countingShadows) UpdateThingShadow(ctx context.Context, params *iotdataplane.UpdateThingShadowInput,
	optFns ...func(*iotdataplane.Options)) (*iotdataplane.UpdateThingShadowOutput, error) {
	c.mu.Lock()
	c.writes = append(c.writes, aws.ToString(params.ShadowName))
	c.mu.Unlock()
	return c.IoTDataPlaneClientInterface.UpdateThingShadow(ctx, params, optFns...)
}

func (c *countingShadows) names() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.writes...)
}

// concurrentShadows holds every UpdateThingShadow until all that arrived expects have started, so writes made one after another fail.
type concurrentShadows struct {
	awscommon.IoTDataPlaneClientInterface
	arrived sync.WaitGroup
}

func (c *concurrentShadows) UpdateThingShadow(ctx context.Context, params *iotdataplane.UpdateThingShadowInput,
	optFns ...func(*iotdataplane.Options)) (*iotdataplane.UpdateThingShadowOutput, error) {
	c.arrived.Done()
	all := make(chan struct{})
	go func() {
		c.arrived.Wait()
		close(all)
	}()
	select {
	case <-all:
		return c.IoTDataPlaneClientInterface.UpdateThingShadow(ctx, params, optFns...)
	case <-time.After(2 * time.Second):
		return nil, errors.New("shadow writes were made one after another")
	}
}

// shadowFailure fails, or with panics panics, UpdateThingShadow on one shadow name and passes every other write through.
func refusePublish(client awscommon.IoTDataPlaneClientInterface, err error) awscommon.IoTDataPlaneClientInterface {
	return mock.PublishFailure{IoTDataPlaneClientInterface: client, Err: err}
}

func refuseShadow(client awscommon.IoTDataPlaneClientInterface, err error) awscommon.IoTDataPlaneClientInterface {
	return mock.ShadowWriteFailure{IoTDataPlaneClientInterface: client, Err: err}
}

// httpError is how the AWS SDK reports a status its API declares no error type for.
func httpError(status int) error {
	return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}}, Err: errors.New(http.StatusText(status))}}
}

type shadowFailure struct {
	awscommon.IoTDataPlaneClientInterface
	shadow string
	err    error
	panics bool
}

func (s shadowFailure) UpdateThingShadow(ctx context.Context, params *iotdataplane.UpdateThingShadowInput,
	optFns ...func(*iotdataplane.Options)) (*iotdataplane.UpdateThingShadowOutput, error) {
	if aws.ToString(params.ShadowName) == s.shadow {
		if s.panics {
			panic("shadow client failed")
		}
		return nil, s.err
	}
	return s.IoTDataPlaneClientInterface.UpdateThingShadow(ctx, params, optFns...)
}
