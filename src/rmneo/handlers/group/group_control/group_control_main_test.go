// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	lambdasdk "github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestGroupControl(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Group control")
}

var _ = Describe("group control", func() {
	const groupID = "grp1"
	const other = "zz"
	var lambdaMock *mock.LambdaMock

	lightConfig := map[string]interface{}{"devices": []interface{}{map[string]interface{}{
		"id": "Light", "type": "esp.device.light",
		"params": []interface{}{map[string]interface{}{"id": "Power", "type": "esp.param.power", "data_type": "bool"}},
	}}}
	fanConfig := map[string]interface{}{"devices": []interface{}{map[string]interface{}{
		"id": "Fan", "type": "esp.device.fan",
		"params": []interface{}{map[string]interface{}{"id": "Speed", "type": "esp.param.speed", "data_type": "int"}},
	}}}
	place := func(nodeID string, nodeTransports group_node_db.NodeTransports, subgroups ...string) {
		ctx := rmngctx.NewRmngContext(utils.NewSystemActor())
		Expect(group_node_db.NewGroupNodeDB(ctx).AddNode(groupID, nodeID, nodeTransports, nil)).To(Succeed())
		for _, subgroup := range subgroups {
			_, err := group_node_db.NewGroupNodeDB(ctx).UpdateSubGroup(groupID, nodeID, subgroup, group_node_db.SubGroupOperationTypeAdd)
			Expect(err).NotTo(HaveOccurred())
		}
	}
	pluginMember := func(nodeID, transport string, cfg map[string]interface{}, subgroups ...string) {
		ctx := rmngctx.NewRmngContext(utils.NewSystemActor())
		Expect(node_details_db.NewNodeDetailsDB(ctx).ClaimForCloudTransportAsRead(nodeID, transport, nil)).To(Succeed())
		if cfg != nil {
			testNode := node.NewNode(nodeID)
			_, err := config.NewConfigService().SetNodeConfig(rmngctx.NewRmngContextWithNode(context.Background(), testNode, nodeID), cfg)
			Expect(err).NotTo(HaveOccurred())
		}
		place(nodeID, group_node_db.PluginNode(transport, false), subgroups...)
	}
	control := func(topic string, payload map[string]interface{}) json.RawMessage {
		raw, err := json.Marshal(ControlEvent{ToNodeEvent: transport.ToNodeEvent{Topic: topic, SentAt: 1700000000123, Payload: payload}, CloudTransport: test_utils.FakeTransportName})
		Expect(err).NotTo(HaveOccurred())
		return raw
	}
	lightsOn := map[string]interface{}{"esp.device.light": map[string]interface{}{"params": map[string]interface{}{"esp.param.power": true}}}
	handed := func() map[string]transport.ToNodeEvent {
		writes := map[string]transport.ToNodeEvent{}
		for _, call := range lambdaMock.InvokeCalls {
			var toNode transport.ToNodeEvent
			Expect(json.Unmarshal(call.Payload, &toNode)).To(Succeed())
			Expect(*call.FunctionName).To(Equal("rmng-fake-to-node"))
			writes[toNode.Topic] = toNode
		}
		return writes
	}

	BeforeEach(func() {
		test_utils.TestSetup()
		DeferCleanup(test_utils.UseTransports(test_utils.FakeTransport{}))
		DeferCleanup(test_utils.UseTransports(test_utils.FakeTransport{TransportName: other, NoFromCloud: true}))
		lambdaMock = awscommon.GetLambdaClient().(*mock.LambdaMock)
		lambdaMock.InvokeCalls = nil
		mock.LambdaHandlerMap["rmng-fake-to-node"] = func(context.Context, []byte) ([]byte, error) { return nil, nil }
	})
	AfterEach(func() { delete(mock.LambdaHandlerMap, "rmng-fake-to-node") })

	It("hands each of the plugin's members the control message with its row and the time it was sent, and leaves every other member alone", func() {
		place("wifi-1", group_node_db.MQTTNode)
		place("matter-1", group_node_db.PureMatterNode)
		pluginMember("fk-1", test_utils.FakeTransportName, lightConfig)
		pluginMember("fk-2", test_utils.FakeTransportName, fanConfig)
		pluginMember("zz-1", other, lightConfig)

		Expect(handleControl(context.Background(), control("rainmaker/nodes/groups/"+groupID+"/control", lightsOn))).To(Succeed())

		writes := handed()
		Expect(writes).To(HaveLen(2))
		toNode := writes["rainmaker_fake/nodes/fk-1/user/params-"+groupID+"/params"]
		Expect(toNode.SentAt).To(Equal(int64(1700000000123)))
		Expect(toNode.Payload).To(Equal(lightsOn))
		Expect(toNode.Member).To(MatchJSON(`{"group":"` + groupID + `","cloud_transport":"` + test_utils.FakeTransportName + `"}`))
		Expect(writes).To(HaveKey("rainmaker_fake/nodes/fk-2/user/params-" + groupID + "/params"))
	})

	It("reaches only the subgroup's members for a subgroup control message, on their live shadow name", func() {
		pluginMember("fk-1", test_utils.FakeTransportName, lightConfig, "sg1")
		pluginMember("fk-2", test_utils.FakeTransportName, lightConfig)

		Expect(handleControl(context.Background(), control("rainmaker/nodes/groups/"+groupID+"/subgroups/sg1/control", lightsOn))).To(Succeed())

		Expect(handed()).To(HaveLen(1))
		Expect(handed()).To(HaveKey("rainmaker_fake/nodes/fk-1/user/params-" + groupID + "-sg1/params"))
	})

	It("hands a member with no stored config the message too, since only the plugin reads the record", func() {
		pluginMember("fk-1", test_utils.FakeTransportName, nil)
		pluginMember("fk-2", test_utils.FakeTransportName, lightConfig)
		Expect(handleControl(context.Background(), control("rainmaker/nodes/groups/"+groupID+"/control", lightsOn))).To(Succeed())
		Expect(handed()).To(HaveLen(2))
	})

	It("drops a malformed event, a topic it does not own and a built-in transport, and does nothing for a group with no plugin member", func() {
		place("wifi-1", group_node_db.MQTTNode)
		Expect(handleControl(context.Background(), json.RawMessage(`{"topic": 3}`))).To(Succeed())
		Expect(handleControl(context.Background(), control("rainmaker/nodes/n1/user/params-g/params", lightsOn))).To(Succeed())
		raw, _ := json.Marshal(ControlEvent{ToNodeEvent: transport.ToNodeEvent{Topic: "rainmaker/nodes/groups/" + groupID + "/control", Payload: lightsOn}, CloudTransport: "mqtt"})
		Expect(handleControl(context.Background(), raw)).To(Succeed())
		Expect(handleControl(context.Background(), control("rainmaker/nodes/groups/"+groupID+"/control", lightsOn))).To(Succeed())
		Expect(handed()).To(BeEmpty())
	})

	Context("when a member's hand-off fails", func() {
		var flaky *flakyLambda

		BeforeEach(func() {
			memberBackoff = 0
			DeferCleanup(func() { memberBackoff = 200 * time.Millisecond })
			pluginMember("fk-1", test_utils.FakeTransportName, lightConfig)
			pluginMember("fk-2", test_utils.FakeTransportName, lightConfig)
			flaky = &flakyLambda{LambdaClientInterface: lambdaMock, failNode: "fk-1"}
			awscommon.SetLambdaClient(flaky)
			DeferCleanup(func() { awscommon.SetLambdaClient(lambdaMock) })
		})

		It("tries only that member again, so the members already reached are sent nothing twice", func() {
			flaky.failures = 1

			Expect(handleControl(context.Background(), control("rainmaker/nodes/groups/"+groupID+"/control", lightsOn))).To(Succeed())
			Expect(flaky.calls).To(Equal(map[string]int{"fk-1": 2, "fk-2": 1}))
		})

		It("gives up on that member after its last attempt and succeeds, so the event is not retried for the others", func() {
			flaky.failures = memberAttempts

			Expect(handleControl(context.Background(), control("rainmaker/nodes/groups/"+groupID+"/control", lightsOn))).To(Succeed())
			Expect(flaky.calls).To(Equal(map[string]int{"fk-1": memberAttempts, "fk-2": 1}))
		})
	})
})

var _ = Describe("ParseControlTopic", func() {
	It("reads a group and a subgroup control message", func() {
		groupID, subgroupID, err := ParseControlTopic("rainmaker/nodes/groups/g1/control")
		Expect(err).NotTo(HaveOccurred())
		Expect([]string{groupID, subgroupID}).To(Equal([]string{"g1", ""}))
		groupID, subgroupID, err = ParseControlTopic("rainmaker/nodes/groups/g1/subgroups/s1/control")
		Expect(err).NotTo(HaveOccurred())
		Expect([]string{groupID, subgroupID}).To(Equal([]string{"g1", "s1"}))
	})
	DescribeTable("refuses any other topic",
		func(topic string) {
			_, _, err := ParseControlTopic(topic)
			Expect(err).To(HaveOccurred())
		},
		Entry("a unicast topic", "rainmaker/nodes/n1/user/params-g/params"),
		Entry("no group", "rainmaker/nodes/groups//control"),
		Entry("no subgroup", "rainmaker/nodes/groups/g1/subgroups//control"),
		Entry("a different suffix", "rainmaker/nodes/groups/g1/status"),
	)
})

// flakyLambda fails the hand-off to failNode the first failures times and counts every hand-off by node.
type flakyLambda struct {
	awscommon.LambdaClientInterface
	failNode string
	failures int
	mu       sync.Mutex
	calls    map[string]int
}

func (f *flakyLambda) Invoke(ctx context.Context, input *lambdasdk.InvokeInput, opts ...func(*lambdasdk.Options)) (*lambdasdk.InvokeOutput, error) {
	var toNode transport.ToNodeEvent
	_ = json.Unmarshal(input.Payload, &toNode)
	nodeID := strings.Split(toNode.Topic, "/")[2]
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[nodeID]++
	fail := nodeID == f.failNode && f.calls[nodeID] <= f.failures
	f.mu.Unlock()
	if fail {
		return nil, errors.New("throttled")
	}
	return f.LambdaClientInterface.Invoke(ctx, input, opts...)
}
