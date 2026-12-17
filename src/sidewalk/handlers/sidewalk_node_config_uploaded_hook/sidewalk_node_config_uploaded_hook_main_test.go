// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/hooks"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/sidewalktest"
	sidewalktransport "github.com/espressif/esp-rainmaker-neo/src/sidewalk/transport"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func TestSidewalkConfigHook(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Sidewalk Config Hook Suite")
}

var _ = Describe("Sidewalk node-config-uploaded hook", func() {
	var ctx context.Context

	const (
		// The claim's node record is what makes a node this plugin's.
		nodeID  = "sidewalk-node-a1b2c3"
		groupID = "group-of-the-node"
	)

	// placeNode puts the node in groupID the way association does.
	placeNode := func() {
		ExpectWithOffset(1, sidewalktest.GroupNode(groupID, nodeID, sidewalktransport.Name)).To(Succeed())
	}

	claimAs := func(id, cloudTransport string) {
		seedCtx := rmngctx.NewRmngContext(user.NewUser("sidewalk-claim"))
		seedCtx.SetAllow(utils.NodeAdminAdd, id)
		Expect(node_details_db.NewNodeDetailsDB(seedCtx).ClaimForCloudTransportAsRead(id, cloudTransport, nil)).To(Succeed())
	}

	goodIDs := map[string]any{"Light.Power": 1, "Light.Brightness": 2}

	storeConfigWith := func(id string, cfg config.NodeCfg, ids map[string]any) {
		ExpectWithOffset(1, sidewalktest.StoreConfig(id, sidewalktest.Doc(cfg, ids))).To(Succeed())
	}
	storeConfig := func(id string, cfg config.NodeCfg) { storeConfigWith(id, cfg, goodIDs) }

	readShadow := func(id string) node.ReportedOrDesiredShadow {
		testNode := node.NewNode(id)
		readCtx := rmngctx.NewRmngContextWithNode(context.Background(), testNode, id)
		shadow, err := testNode.ReadFromReportedShadow(readCtx)
		Expect(err).To(BeNil())
		return shadow
	}

	goodConfig := config.NodeCfg{
		Devices: []config.NodeCfgDevice{{
			ID: "Light",
			Params: []config.NodeCfgDeviceParam{
				{ID: "Power", Type: "esp.param.power", DataType: "bool"},
				{ID: "Brightness", Type: "esp.param.brightness", DataType: "int"},
			},
		}},
		Info: config.NodeCfgInfo{Type: "esp.device.lightbulb", Model: "ESP32-C6", FWVersion: "1.2.3"},
	}

	BeforeEach(func() {
		ctx = context.Background()
		test_utils.TestSetup()
		// Marking the node present also registers its session with core's presence handler.
		mock.LambdaHandlerMap[node.ConnectionFunctionName] = func(context.Context, []byte) ([]byte, error) { return []byte(`{}`), nil }
		DeferCleanup(func() { delete(mock.LambdaHandlerMap, node.ConnectionFunctionName) })
		claimAs(nodeID, sidewalktransport.Name)
	})

	It("should ignore an event naming no node", func() {
		Expect(handleConfigUploaded(ctx, hooks.NodeConfigUploadedEvent{})).To(Succeed())
	})

	It("should ignore a node whose record is not this plugin's, whatever the event says", func() {
		ordinary := "a1b2c3d4-e5f6-4a1b-8c2d-3e4f5a6b7c8d"
		storeConfig(ordinary, goodConfig)

		Expect(handleConfigUploaded(ctx, hooks.NodeConfigUploadedEvent{Node: hooks.Node{NodeID: ordinary, CloudTransport: sidewalktransport.Name}})).To(Succeed())
		Expect(node.ShadowOnline(readShadow(ordinary))).To(BeFalse())
	})

	It("should ignore a node on another plugin's transport", func() {
		other := "other-plugin-node-0001"
		DeferCleanup(test_utils.RegisterTransport(sidewalktest.OtherPlugin{}))
		claimAs(other, "otherplugin")
		storeConfig(other, goodConfig)

		Expect(handleConfigUploaded(ctx, hooks.NodeConfigUploadedEvent{Node: hooks.Node{NodeID: other, CloudTransport: sidewalktransport.Name}})).To(Succeed())
		Expect(node.ShadowOnline(readShadow(other))).To(BeFalse())
	})

	It("should mark the node present, which is what keeps it controllable", func() {
		placeNode()
		storeConfig(nodeID, goodConfig)
		// Storing fires this hook too; only what the hook itself invokes counts here.
		awscommon.GetLambdaClient().(*mock.LambdaMock).InvokeCalls = nil

		Expect(handleConfigUploaded(ctx, hooks.NodeConfigUploadedEvent{Node: hooks.Node{NodeID: nodeID, CloudTransport: sidewalktransport.Name}})).To(Succeed())

		// Without online=true the app's SDK drops the mqtt transport, and mqtt is the transport a to-node message to a Sidewalk node travels on.
		Expect(node.ShadowOnline(readShadow(nodeID))).To(BeTrue())
		invokes := awscommon.GetLambdaClient().(*mock.LambdaMock).InvokeCalls
		Expect(invokes).To(HaveLen(1))
		Expect(*invokes[0].FunctionName).To(Equal(node.ConnectionFunctionName))
		var presence transport.PresenceEvent
		Expect(json.Unmarshal(invokes[0].Payload, &presence)).To(Succeed())
		Expect(presence.ClientID).To(Equal(nodeID))
		Expect(presence.EventType).To(Equal("connected"))
	})

	It("should configure a node whose params carry no ids, which then never travel", func() {
		placeNode()
		storeConfigWith(nodeID, goodConfig, nil)

		Expect(handleConfigUploaded(ctx, hooks.NodeConfigUploadedEvent{Node: hooks.Node{NodeID: nodeID, CloudTransport: sidewalktransport.Name}})).To(Succeed())
		Expect(node.ShadowOnline(readShadow(nodeID))).To(BeTrue())
	})

	It("should not retry an invalid config, and still mark the node present so the app can show it", func() {
		placeNode()
		storeConfigWith(nodeID, goodConfig, map[string]any{"Light.Power": 1, "Light.Brightness": 1})

		// The upload route itself stays generic, so this is the only place a bad config is caught at upload.
		Expect(handleConfigUploaded(ctx, hooks.NodeConfigUploadedEvent{Node: hooks.Node{NodeID: nodeID, CloudTransport: sidewalktransport.Name}})).To(Succeed())
		Expect(node.ShadowOnline(readShadow(nodeID))).To(BeTrue())
	})

	It("should fail, so the invoke is retried, when the node record cannot be read", func() {
		storeConfig(nodeID, goodConfig)
		awscommon.GetDynamoDBClient().(*mock.DynamoDBMock).NextGetItemError = errors.New("ProvisionedThroughputExceededException")

		Expect(handleConfigUploaded(ctx, hooks.NodeConfigUploadedEvent{Node: hooks.Node{NodeID: nodeID, CloudTransport: sidewalktransport.Name}})).To(HaveOccurred())
		Expect(node.ShadowOnline(readShadow(nodeID))).To(BeFalse())
	})

	It("should fail rather than guess when the node has no stored configuration", func() {
		err := handleConfigUploaded(ctx, hooks.NodeConfigUploadedEvent{Node: hooks.Node{NodeID: nodeID, CloudTransport: sidewalktransport.Name}})
		Expect(err).To(HaveOccurred())
		Expect(node.ShadowOnline(readShadow(nodeID))).To(BeFalse())
	})

	Describe("the group row the node_id index has not caught up with", func() {

		shadowOnline := func(shadow string) bool {
			raw, err := awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock).GetDirect(nodeID, shadow)
			return err == nil && strings.Contains(string(raw), `"online":true`)
		}
		// lagIndex makes the node_id index answer with rows, as it can right after association.
		lagIndex := func(rows ...map[string]types.AttributeValue) {
			original := awscommon.GetDynamoDBClient()
			awscommon.SetDynamoDBClient(mock.IndexLag{DynamoDBClientInterface: original,
				Index: group_node_db.GroupDeviceMappingByNodeIDIndex, Items: rows})
			DeferCleanup(awscommon.SetDynamoDBClient, original)
		}
		upload := func() error {
			return handleConfigUploaded(ctx, hooks.NodeConfigUploadedEvent{Node: hooks.Node{NodeID: nodeID, CloudTransport: sidewalktransport.Name}})
		}

		BeforeEach(func() {
			storeConfig(nodeID, goodConfig)
		})

		It("should fail, so the invoke is retried, while the index shows no row, and mark no shadow present", func() {
			placeNode()
			lagIndex()

			Expect(upload()).To(MatchError(errNoGroupYet))
			Expect(shadowOnline("params-")).To(BeFalse())
			Expect(shadowOnline("params-" + groupID)).To(BeFalse())
		})

		It("should mark the node present in its own group once the index has caught up", func() {
			placeNode()
			lagIndex()
			Expect(upload()).To(HaveOccurred())

			awscommon.SetDynamoDBClient(awscommon.GetDynamoDBClient().(mock.IndexLag).DynamoDBClientInterface)
			Expect(upload()).To(Succeed())
			Expect(shadowOnline("params-" + groupID)).To(BeTrue())
		})
	})

	Describe("the group row", func() {
		const wirelessDeviceID = "wireless-device-current"

		upload := func() error {
			return handleConfigUploaded(ctx, hooks.NodeConfigUploadedEvent{Node: hooks.Node{NodeID: nodeID, CloudTransport: sidewalktransport.Name}})
		}

		// uploadWith runs the hook with the group-node table failing as fail says.
		uploadWith := func(fail func(awscommon.DynamoDBClientInterface) awscommon.DynamoDBClientInterface) error {
			original := awscommon.GetDynamoDBClient()
			awscommon.SetDynamoDBClient(fail(original))
			defer awscommon.SetDynamoDBClient(original)
			return upload()
		}

		BeforeEach(func() {
			Expect(sidewalktest.ClaimNode(nodeID, wirelessDeviceID)).To(Succeed())
			storeConfig(nodeID, goodConfig)
			placeNode()
		})

		It("should only read the group row, which already carries the device", func() {
			Expect(uploadWith(func(client awscommon.DynamoDBClientInterface) awscommon.DynamoDBClientInterface {
				return mock.TableUpdateFailure{DynamoDBClientInterface: client, Table: group_node_db.GroupDeviceMappingTable, Err: errThrottled}
			})).To(Succeed())
			Expect(node.ShadowOnline(readShadow(nodeID))).To(BeTrue())
			row, err := group_node_db.NewGroupNodeDB(rmngctx.NewRmngContext(utils.NewSystemActor())).GetGroupNode(groupID, nodeID)
			Expect(err).To(BeNil())
			want := group_node_db.PluginNode(sidewalktransport.Name, false)
			want.Alias = wirelessDeviceID
			Expect(row.ToNodeTransports()).To(Equal(want))
		})

		It("should fail, so the invoke is retried, when the row cannot be read", func() {
			Expect(uploadWith(func(client awscommon.DynamoDBClientInterface) awscommon.DynamoDBClientInterface {
				return mock.TableReadFailure{DynamoDBClientInterface: client, Table: group_node_db.GroupDeviceMappingTable, Err: errThrottled}
			})).To(HaveOccurred())
			Expect(node.ShadowOnline(readShadow(nodeID))).To(BeFalse())
		})
	})
})

var errThrottled = errors.New("ProvisionedThroughputExceededException")
