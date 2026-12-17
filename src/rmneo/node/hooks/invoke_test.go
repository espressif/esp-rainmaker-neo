// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package hooks_test

import (
	"encoding/json"
	"errors"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/hooks"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("hook names", func() {
	It("derives the function name from the node and the hook", func() {
		Expect(hooks.FunctionName("bridge", transport.HookNodeLeftGroup)).To(Equal("rmng-bridge-node-left-group-hook"))
		Expect(hooks.FunctionName("fake", transport.HookNodeConfigUploaded)).To(Equal("rmng-fake-node-config-uploaded-hook"))
	})

	DescribeTable("refuses an node that cannot be a Lambda name segment",
		func(node string) {
			_, err := hooks.FunctionName(node, transport.HookNodeLeftGroup)
			Expect(err).To(HaveOccurred())
		},
		Entry("empty", ""), Entry("a slash", "side/walk"), Entry("upper case", "Bridge"), Entry("too long", "abcdefghijklmnopq"),
	)

	DescribeTable("names whose hooks are invoked: each role, then its plugin",
		func(node hooks.Node, want []string) { Expect(node.RolesAndPlugin()).To(Equal(want)) },
		Entry("plugin node", hooks.Node{CloudTransport: "fake"}, []string{"fake"}),
		Entry("bridge parent", hooks.Node{CloudTransport: "mqtt", Roles: []string{"bridge"}}, []string{"bridge"}),
		Entry("bridge and controller", hooks.Node{CloudTransport: "mqtt", Roles: []string{"bridge", "controller", "bridge"}}, []string{"bridge", "controller"}),
		Entry("Wi-Fi node", hooks.Node{CloudTransport: "mqtt"}, nil),
		Entry("pure Matter node", hooks.Node{CloudTransport: "matter_bridge"}, nil),
		Entry("row written before cloud_transport existed", hooks.Node{Roles: []string{"bridge"}}, []string{"bridge"}),
	)
})

var _ = Describe("firing a hook", func() {
	var (
		ctx        *rmngctx.RmngContext
		lambdaMock *mock.LambdaMock
	)

	calls := func(fnName string) [][]byte {
		var payloads [][]byte
		for _, call := range lambdaMock.InvokeCalls {
			if *call.FunctionName == fnName {
				payloads = append(payloads, call.Payload)
			}
		}
		return payloads
	}

	BeforeEach(func() {
		test_utils.TestSetup()
		ctx = rmngctx.NewRmngContext(utils.NewSystemActor())
		lambdaMock = awscommon.GetLambdaClient().(*mock.LambdaMock)
		lambdaMock.InvokeCalls = nil
		DeferCleanup(test_utils.UseTransports(test_utils.FakeTransport{NoFromCloud: true, Subscribed: []transport.Hook{transport.HookNodeAssociated, transport.HookNodeConfigUploaded, transport.HookNodeLeftGroup, transport.HookNodeRolesChanged}}))
	})

	It("invokes the node's typed hook with the node, the node and how it is reached", func() {
		hooks.OnNodeLeftGroup(ctx, "node-1", group_node_db.NodesGroups{Group: "grp-1", CloudTransport: "fake", Alias: "dev-1"})
		payloads := calls("rmng-fake-node-left-group-hook")
		Expect(payloads).To(HaveLen(1))
		var event hooks.NodeLeftGroupEvent
		Expect(json.Unmarshal(payloads[0], &event)).To(Succeed())
		Expect(event).To(Equal(hooks.NodeLeftGroupEvent{Node: hooks.Node{NodeID: "node-1", CloudTransport: "fake"}, OldGroupID: "grp-1", Alias: "dev-1"}))
	})

	It("fires nothing for a node with no roles and plugin transport", func() {
		hooks.OnNodeLeftGroup(ctx, "node-1", group_node_db.NodesGroups{Group: "grp-1", CloudTransport: "mqtt"})
		Expect(hooks.OnNodeConfigUploaded(ctx, hooks.Node{NodeID: "node-1", CloudTransport: "matter_bridge"})).To(Succeed())
		Expect(hooks.OnNodeAssociated(ctx, hooks.Node{NodeID: "node-1", CloudTransport: "mqtt"}, hooks.Association{})).To(Succeed())
		Expect(lambdaMock.InvokeCalls).To(BeEmpty())
	})

	It("fires no hook the plugin does not declare", func() {
		DeferCleanup(test_utils.UseTransports(test_utils.FakeTransport{NoFromCloud: true, Subscribed: []transport.Hook{transport.HookNodeConfigUploaded}}))
		hooks.OnNodeLeftGroup(ctx, "node-1", group_node_db.NodesGroups{Group: "grp-1", CloudTransport: "fake"})
		Expect(hooks.OnNodeAssociated(ctx, hooks.Node{NodeID: "node-1", CloudTransport: "fake"}, hooks.Association{GroupID: "g"})).To(Succeed())
		Expect(lambdaMock.InvokeCalls).To(BeEmpty())
		Expect(hooks.OnNodeConfigUploaded(ctx, hooks.Node{NodeID: "node-1", CloudTransport: "fake"})).To(Succeed())
		Expect(calls("rmng-fake-node-config-uploaded-hook")).To(HaveLen(1))
	})

	It("fires nothing for a first association", func() {
		hooks.OnNodeLeftGroup(ctx, "node-1", group_node_db.NodesGroups{CloudTransport: "fake"})
		Expect(lambdaMock.InvokeCalls).To(BeEmpty())
	})

	It("treats a hook nobody deployed as a no-op, not an error", func() {
		Expect(hooks.OnNodeConfigUploaded(ctx, hooks.Node{NodeID: "node-1", CloudTransport: "fake"})).To(Succeed())
		Expect(calls("rmng-fake-node-config-uploaded-hook")).To(HaveLen(1), "the invoke was attempted")
	})

	It("returns any other invoke failure for node-config-uploaded and node-associated", func() {
		lambdaMock.InvokeError = errors.New("throttled")
		Expect(hooks.OnNodeConfigUploaded(ctx, hooks.Node{NodeID: "node-1", CloudTransport: "fake"})).NotTo(Succeed())
		Expect(hooks.OnNodeAssociated(ctx, hooks.Node{NodeID: "node-1", CloudTransport: "fake"}, hooks.Association{GroupID: "g"})).NotTo(Succeed())
	})

	It("tells a node's role about a disconnect with the presence event beside the node", func() {
		node := hooks.Node{NodeID: "node-1", CloudTransport: "mqtt", Roles: []string{"bridge"}}
		presence := transport.PresenceEvent{ClientID: "node-1", EventType: "disconnected", Timestamp: 1700000000000}
		hooks.OnNodeDisconnected(ctx, node, presence)
		payloads := calls("rmng-bridge-node-disconnected-hook")
		Expect(payloads).To(HaveLen(1))
		var event hooks.NodeDisconnectedEvent
		Expect(json.Unmarshal(payloads[0], &event)).To(Succeed())
		Expect(event).To(Equal(hooks.NodeDisconnectedEvent{Node: node, PresenceEvent: presence}))
	})

	It("tells the node's previous role that its roles changed", func() {
		hooks.OnNodeRolesChanged(ctx, hooks.Node{NodeID: "node-1", CloudTransport: "mqtt", Roles: []string{"bridge"}})
		Expect(calls("rmng-bridge-node-roles-changed-hook")).To(HaveLen(1))
	})

	It("tells the plugin about an association with what its pairing needs", func() {
		Expect(hooks.OnNodeAssociated(ctx, hooks.Node{NodeID: "node-1", CloudTransport: "fake"}, hooks.Association{GroupID: "g", UserID: "u", Challenge: "c", MatterNodeID: "m"})).To(Succeed())
		payloads := calls("rmng-fake-node-associated-hook")
		Expect(payloads).To(HaveLen(1))
		var event hooks.NodeAssociatedEvent
		Expect(json.Unmarshal(payloads[0], &event)).To(Succeed())
		Expect(event).To(Equal(hooks.NodeAssociatedEvent{Node: hooks.Node{NodeID: "node-1", CloudTransport: "fake"}, Association: hooks.Association{GroupID: "g", UserID: "u", Challenge: "c", MatterNodeID: "m"}}))
	})
})

var _ = Describe("compatibility with the previous release's consumers", func() {
	It("keeps node_id and old_group_id where the bridge cascade reads them", func() {
		raw, err := json.Marshal(hooks.NodeLeftGroupEvent{Node: hooks.Node{NodeID: "n", CloudTransport: "mqtt", Roles: []string{"bridge"}}, OldGroupID: "g"})
		Expect(err).NotTo(HaveOccurred())
		var legacy struct {
			NodeID     string `json:"node_id"`
			OldGroupID string `json:"old_group_id"`
		}
		Expect(json.Unmarshal(raw, &legacy)).To(Succeed())
		Expect(legacy.NodeID).To(Equal("n"))
		Expect(legacy.OldGroupID).To(Equal("g"))
	})

	It("sends the node-associated hook the association's fields at the top level", func() {
		raw, err := json.Marshal(hooks.NodeAssociatedEvent{Node: hooks.Node{NodeID: "n", CloudTransport: "fake"}, Association: hooks.Association{GroupID: "g", UserID: "u", Challenge: "c", MatterNodeID: "m"}})
		Expect(err).NotTo(HaveOccurred())
		var fields map[string]interface{}
		Expect(json.Unmarshal(raw, &fields)).To(Succeed())
		Expect(fields).To(HaveKeyWithValue("group_id", "g"))
		Expect(fields).To(HaveKeyWithValue("user_id", "u"))
		Expect(fields).To(HaveKeyWithValue("challenge", "c"))
		Expect(fields).To(HaveKeyWithValue("matter_node_id", "m"))
		Expect(fields).To(HaveKeyWithValue("node_id", "n"))
	})
})
