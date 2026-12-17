// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	bridgetransport "github.com/espressif/esp-rainmaker-neo/src/bridge/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iotdataplane"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/bridge/db/bridge_children_db"
	"github.com/espressif/esp-rainmaker-neo/src/bridge/testutil"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/nodes_online_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/hooks"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func TestPresenceCascade(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Bridge PresenceCascade Suite")
}

var _ = Describe("handlePresenceDisconnect", func() {
	const (
		bridgeName = "rmng-bridge-001"
		groupID    = "grp-A"
	)

	var (
		ctx     context.Context
		bcDB    *bridge_children_db.BridgeChildrenDB
		seedCtx *rmngctx.RmngContext
		iotData *mock.IoTDataPlaneMock
	)

	readReported := func(thingName, shadowName string) map[string]interface{} {
		raw, ok := iotData.Shadows[thingName][shadowName]
		if !ok {
			return nil
		}
		var doc struct {
			State struct {
				Reported map[string]interface{} `json:"reported"`
			} `json:"state"`
		}
		Expect(json.Unmarshal(raw, &doc)).To(Succeed())
		return doc.State.Reported
	}

	readIparamsOnline := func(thingName string) interface{} {
		r := readReported(thingName, "iparams")
		if r == nil {
			return nil
		}
		return r["online"]
	}

	// addChildInGroup seeds a child in both bridge_children and group_device_mapping
	// so WriteToReportedShadow can resolve the child's named shadow (params-<groupID>).
	addChildInGroup := func(child string) {
		Expect(bcDB.AddChild(bridgeName, child, "loc-"+child)).To(Succeed())
		groupNodeDB := group_node_db.NewGroupNodeDB(seedCtx)
		Expect(groupNodeDB.AddNode(groupID, child, bridgetransport.Child, nil)).To(Succeed())
	}

	setSession := func(version int) {
		Expect(nodes_online_db.NewNodesOnlineDB(seedCtx).AddNodeSession(nodes_online_db.NodesOnlineEntry{
			ClientID: bridgeName, SessionID: "session-1", VersionNumber: version, EventType: "connected",
		})).To(Succeed())
	}

	BeforeEach(func() {
		test_utils.TestSetup()
		testutil.RegisterTestTables()
		ctx = context.Background()
		seedCtx = rmngctx.NewRmngContextWithCtx(ctx, utils.NewSystemActor())
		bcDB = bridge_children_db.NewBridgeChildrenDB(seedCtx)
		iotData = awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)

		Expect(node_details_db.NewNodeDetailsDB(seedCtx).AddNode(node_details_db.NewNodeDetails(bridgeName, "", []string{"bridge"}, nil))).To(Succeed())
		setSession(1)
	})

	event := hooks.NodeDisconnectedEvent{
		Node:          hooks.Node{NodeID: bridgeName, Roles: []string{"bridge"}},
		PresenceEvent: transport.PresenceEvent{ClientID: bridgeName, EventType: "disconnected", SessionID: "session-1", VersionNumber: 1},
	}

	Describe("happy path", func() {
		It("marks every child offline on BOTH the indexed (iparams) and named (params-<groupID>) shadows", func() {
			for _, suffix := range []string{"c1", "c2", "c3"} {
				addChildInGroup(bridgeName + "--" + suffix)
			}

			Expect(onBridgeDisconnect(seedCtx, event)).To(Succeed())

			namedShadow := "params-" + groupID
			for _, suffix := range []string{"c1", "c2", "c3"} {
				child := bridgeName + "--" + suffix
				Expect(readIparamsOnline(child)).To(BeEquivalentTo(false),
					"child %s should have iparams.online=false", child)
				reported := readReported(child, namedShadow)
				Expect(reported).NotTo(BeNil(),
					"child %s named shadow %s should exist", child, namedShadow)
				Expect(reported["online"]).To(BeEquivalentTo(false),
					"child %s named shadow online should be false", child)
			}
		})

		It("records disconnect_info on both shadows when the event carries reason+timestamp", func() {
			child := bridgeName + "--c1"
			addChildInGroup(child)

			ev := event
			ev.DisconnectReason = "CLIENT_INITIATED_DISCONNECT"
			ev.Timestamp = 1700000000000

			Expect(onBridgeDisconnect(seedCtx, ev)).To(Succeed())

			for _, shadow := range []string{"iparams", "params-" + groupID} {
				reported := readReported(child, shadow)
				Expect(reported).NotTo(BeNil(), "shadow %s should exist", shadow)
				di, ok := reported["disconnect_info"].(map[string]interface{})
				Expect(ok).To(BeTrue(), "%s missing disconnect_info", shadow)
				Expect(di["last_disconnect_reason"]).To(Equal("CLIENT_INITIATED_DISCONNECT"))
				Expect(di["last_disconnect_ts"]).To(BeEquivalentTo(1700000000000))
			}
		})
	})

	Describe("a retried event", func() {
		It("leaves the children online when the bridge has reconnected since", func() {
			child := bridgeName + "--c1"
			addChildInGroup(child)
			setSession(2)
			Expect(onBridgeDisconnect(seedCtx, event)).To(Succeed())
			Expect(readReported(child, "iparams")).To(BeNil())
		})

		It("leaves the children as they are when the bridge has no session on record", func() {
			child := bridgeName + "--c1"
			addChildInGroup(child)
			other := event
			other.NodeID = "rmng-bridge-unseen"
			Expect(onBridgeDisconnect(seedCtx, other)).To(Succeed())
			Expect(readReported(child, "iparams")).To(BeNil())
		})
	})

	Describe("failures", func() {
		It("returns an unreadable session, so the event is retried", func() {
			original := awscommon.GetDynamoDBClient()
			awscommon.SetDynamoDBClient(&mock.FailingGetItem{DynamoDBMock: original.(*mock.DynamoDBMock), TableName: nodes_online_db.NodesOnlineTable})
			DeferCleanup(func() { awscommon.SetDynamoDBClient(original) })
			Expect(onBridgeDisconnect(seedCtx, event)).NotTo(Succeed())
		})

		It("marks the other children offline and returns the one it could not, naming it", func() {
			marked, failing := bridgeName+"--c1", bridgeName+"--c2"
			addChildInGroup(marked)
			addChildInGroup(failing)
			awscommon.SetIoTDataPlaneClient(failingThing{IoTDataPlaneMock: iotData, thing: failing})
			DeferCleanup(func() { awscommon.SetIoTDataPlaneClient(iotData) })
			Expect(onBridgeDisconnect(seedCtx, event)).To(MatchError(ContainSubstring(failing)))
			Expect(readIparamsOnline(marked)).To(BeEquivalentTo(false))
		})
	})

	Describe("no children", func() {
		It("succeeds quickly when the bridge has no children", func() {
			Expect(onBridgeDisconnect(seedCtx, event)).To(Succeed())
		})
	})
})

// failingThing refuses the shadow writes of one thing.
type failingThing struct {
	*mock.IoTDataPlaneMock
	thing string
}

func (f failingThing) UpdateThingShadow(ctx context.Context, in *iotdataplane.UpdateThingShadowInput, optFns ...func(*iotdataplane.Options)) (*iotdataplane.UpdateThingShadowOutput, error) {
	if aws.ToString(in.ThingName) == f.thing {
		return nil, errors.New("ThrottlingException")
	}
	return f.IoTDataPlaneMock.UpdateThingShadow(ctx, in, optFns...)
}
