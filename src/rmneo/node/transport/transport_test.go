// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package transport_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
)

func TestTransport(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Transport Suite")
}

var _ = Describe("the transport registry", func() {
	It("finds a registered transport and forgets it on restore", func() {
		restore := test_utils.RegisterTransport(test_utils.FakeTransport{})
		got, err := transport.Get(test_utils.FakeTransportName)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(Equal(test_utils.FakeTransport{}))

		restore()
		got, err = transport.Get(test_utils.FakeTransportName)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).ToNot(Equal(test_utils.FakeTransport{}))
	})

	It("restores the transport a test replaced", func() {
		outer := test_utils.RegisterTransport(test_utils.FakeTransport{MaxAge: time.Second})
		DeferCleanup(outer)
		inner := test_utils.RegisterTransport(test_utils.FakeTransport{MaxAge: time.Minute})
		inner()
		got, err := transport.Get(test_utils.FakeTransportName)
		Expect(err).ToNot(HaveOccurred())
		Expect(got.ToNodeMaxAge()).To(Equal(time.Second))
	})

	It("gives a valid plugin name nothing registered the defaults", func() {
		got, err := transport.Get("addon")
		Expect(err).ToNot(HaveOccurred())
		Expect(got.Name()).To(Equal("addon"))
		Expect(got.UserDirectWrite()).To(Equal(transport.UserDirectWrite{}))
		Expect(got.ToNodeMaxAge()).To(BeZero())
		Expect(got.Hooks()).To(ConsistOf(transport.HookNodeAssociated, transport.HookNodeConfigUploaded, transport.HookNodeLeftGroup, transport.HookNodeRolesChanged, transport.HookNodeDisconnected))
	})

	DescribeTable("refuses a name that is no plugin's",
		func(name string) {
			_, err := transport.Get(name)
			Expect(err).To(MatchError(transport.ErrUnknownTransport))
		},
		Entry("empty", ""),
		Entry("invalid characters", "Add-On"),
	)

	It("counts only core's closed set as built in", func() {
		DeferCleanup(test_utils.RegisterTransport(test_utils.FakeTransport{TransportName: transport.TransportMQTT}))
		Expect(transport.IsBuiltIn(transport.TransportMQTT)).To(BeTrue())
		Expect(transport.IsBuiltIn(transport.TransportMatterBridge)).To(BeTrue())
		Expect(transport.IsBuiltIn(test_utils.FakeTransportName)).To(BeFalse())
		Expect(transport.IsBuiltIn("")).To(BeFalse())
	})

	DescribeTable("ValidPluginName", func(name string, valid bool) {
		Expect(transport.ValidPluginName(name)).To(Equal(valid))
	},
		Entry("a lowercase name", "custom", true),
		Entry("letters then digits", "custom2", true),
		Entry("one character", "a", false),
		Entry("an uppercase letter", "Custom", false),
		Entry("a leading digit", "2custom", false),
		Entry("a hyphen, which would split a Lambda name", "ac-me", false),
		Entry("a slash, which would add a topic level", "ac/me", false),
		Entry("seventeen characters", "abcdefghijklmnopq", false),
		Entry("empty", "", false),
	)
})

var _ = Describe("plugin topics and names", func() {
	It("names the to-node Lambda and the topics", func() {
		Expect(transport.ToNodeFunctionName("custom")).To(Equal("rmng-custom-to-node"))
		Expect(transport.PluginParamsTopic("custom", "n1", "params-g1")).To(Equal("rainmaker_custom/nodes/n1/user/params-g1/params"))
		Expect(transport.PluginFromCloudTopic("custom", "n1")).To(Equal("rainmaker_custom/nodes/n1/from_cloud"))
	})

	It("parses the topics it names", func() {
		nodeID, shadow, err := transport.ParsePluginParamsTopic("custom", transport.PluginParamsTopic("custom", "n1", "params-g1"))
		Expect(err).ToNot(HaveOccurred())
		Expect([]string{nodeID, shadow}).To(Equal([]string{"n1", "params-g1"}))
		nodeID, err = transport.ParsePluginFromCloudTopic("custom", transport.PluginFromCloudTopic("custom", "n1"))
		Expect(err).ToNot(HaveOccurred())
		Expect(nodeID).To(Equal("n1"))
	})

	DescribeTable("refuses a params topic the plugin does not own", func(topic string) {
		_, _, err := transport.ParsePluginParamsTopic("custom", topic)
		Expect(err).To(HaveOccurred())
	},
		Entry("another plugin's", "rainmaker_other/nodes/n1/user/params-g1/params"),
		Entry("the node's own MQTT topic", "rainmaker/nodes/n1/user/params-g1/params"),
		Entry("no node id", "rainmaker_custom/nodes//user/params-g1/params"),
		Entry("no shadow", "rainmaker_custom/nodes/n1/user//params"),
		Entry("an extra level", "rainmaker_custom/nodes/n1/user/params-g1/params/x"),
		Entry("a from_cloud topic", "rainmaker_custom/nodes/n1/from_cloud"),
	)

	DescribeTable("refuses a from_cloud topic the plugin does not own", func(topic string) {
		_, err := transport.ParsePluginFromCloudTopic("custom", topic)
		Expect(err).To(HaveOccurred())
	},
		Entry("another plugin's", "rainmaker_other/nodes/n1/from_cloud"),
		Entry("no node id", "rainmaker_custom/nodes//from_cloud"),
		Entry("a params topic", "rainmaker_custom/nodes/n1/user/params-g1/params"),
	)
})

var _ = Describe("sending through a plugin", func() {
	var (
		iot        *mock.IoTDataPlaneMock
		lambdaMock *mock.LambdaMock
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		iot = awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
		iot.PublishCalls = nil
		lambdaMock = awscommon.GetLambdaClient().(*mock.LambdaMock)
		lambdaMock.InvokeCalls = nil
		lambdaMock.InvokeError = nil
	})

	It("publishes params and from_cloud on the plugin's topics", func() {
		Expect(transport.SendPluginParams(context.Background(), "custom", "n1", "params-g1", map[string]interface{}{"k": 1})).To(Succeed())
		Expect(transport.SendPluginFromCloud(context.Background(), "custom", "n1", map[string]interface{}{"k": 2})).To(Succeed())
		Expect(iot.PublishCalls).To(HaveLen(2))
		Expect(*iot.PublishCalls[0].Topic).To(Equal("rainmaker_custom/nodes/n1/user/params-g1/params"))
		Expect(iot.PublishCalls[0].Payload).To(MatchJSON(`{"k":1}`))
		Expect(*iot.PublishCalls[1].Topic).To(Equal("rainmaker_custom/nodes/n1/from_cloud"))
	})

	It("refuses a payload that cannot be marshalled, publishing nothing", func() {
		Expect(transport.Publish(context.Background(), "t", map[string]interface{}{"bad": make(chan int)})).ToNot(Succeed())
		Expect(iot.PublishCalls).To(BeEmpty())
	})

	It("invokes the to-node Lambda for a group member with the control message, what node read about the member and the time it was sent", func() {
		mock.LambdaHandlerMap["rmng-custom-to-node"] = func(context.Context, []byte) ([]byte, error) { return nil, nil }
		DeferCleanup(func() { delete(mock.LambdaHandlerMap, "rmng-custom-to-node") })
		sentAt := time.UnixMilli(1_700_000_000_000)
		member := json.RawMessage(`{"group":"g1","subgroups":["s1"],"cloud_transport":"custom"}`)
		Expect(transport.SendPluginGroupControl(context.Background(), "custom", "n1", "params-g1-s1", member, map[string]interface{}{"k": 1}, sentAt)).To(Succeed())
		Expect(lambdaMock.InvokeCalls).To(HaveLen(1))
		Expect(*lambdaMock.InvokeCalls[0].FunctionName).To(Equal("rmng-custom-to-node"))
		var event transport.ToNodeEvent
		Expect(json.Unmarshal(lambdaMock.InvokeCalls[0].Payload, &event)).To(Succeed())
		Expect(event).To(Equal(transport.ToNodeEvent{Topic: "rainmaker_custom/nodes/n1/user/params-g1-s1/params", SentAt: sentAt.UnixMilli(), Payload: map[string]interface{}{"k": float64(1)}, Member: member}))
	})

	It("returns a failed invoke so the group write is retried", func() {
		lambdaMock.InvokeError = errors.New("throttled")
		Expect(transport.SendPluginGroupControl(context.Background(), "custom", "n1", "params-g1", nil, nil, time.Time{})).To(MatchError(ContainSubstring("throttled")))
	})
})
