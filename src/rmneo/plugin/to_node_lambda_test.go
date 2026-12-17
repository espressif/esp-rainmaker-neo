// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package plugin_test

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/plugin"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// recorder keeps what ToNode was handed, with the groups each node carried, read without a DynamoDB call.
type recorder struct {
	sent   []transport.ToNodeMessage
	groups []group_node_db.NodesGroups
	rctx   *rmngctx.RmngContext
	err    error
}

func (r *recorder) toNode(rctx *rmngctx.RmngContext, msg transport.ToNodeMessage) error {
	r.rctx = rctx
	groups, err := rctx.Accessor.(*node.Node).GetNodesGroups(rctx)
	Expect(err).NotTo(HaveOccurred())
	r.groups = append(r.groups, groups)
	r.sent = append(r.sent, msg)
	return r.err
}

var _ = Describe("ToNodeLambdaHandler", func() {
	const (
		shadow     = "params-" + groupID
		externalID = "ext-1"
	)

	var (
		dynamo *mock.DynamoDBMock
		sender *recorder
		sentAt int64
	)

	payload := map[string]interface{}{"Light": map[string]interface{}{"Power": true}}

	event := func(topic string, sentAtMillis int64) json.RawMessage {
		raw, err := json.Marshal(transport.ToNodeEvent{Topic: topic, SentAt: sentAtMillis, Payload: payload})
		Expect(err).NotTo(HaveOccurred())
		return raw
	}
	paramsTopic := transport.PluginParamsTopic(test_utils.FakeTransportName, nodeID, shadow)
	fromCloudTopic := transport.PluginFromCloudTopic(test_utils.FakeTransportName, nodeID)

	send := func(fake test_utils.FakeTransport, raw json.RawMessage) error {
		fake.OnToNode = sender.toNode
		return plugin.ToNodeLambdaHandler(fake)(context.Background(), raw)
	}

	BeforeEach(func() {
		dynamo = setup()
		// The node's group row is read off the by-node-id index, so it must page.
		dynamo.MaxPageItems = 1
		sender = &recorder{}
		sentAt = time.Now().UnixMilli()
		claim(nodeID, test_utils.FakeTransportName, externalID)
		addToGroup(groupID, nodeID, onFake())
	})

	Context("on a params topic", func() {
		It("sends as the node, with the groups it read", func() {
			Expect(send(fakeAll, event(paramsTopic, sentAt))).To(Succeed())

			Expect(sender.sent).To(Equal([]transport.ToNodeMessage{{
				Kind:    transport.ToNodeParams,
				NodeID:  nodeID,
				Shadow:  shadow,
				Alias:   externalID,
				Payload: payload,
				SentAt:  time.UnixMilli(sentAt),
			}}))
			Expect(sender.groups).To(Equal([]group_node_db.NodesGroups{{Group: groupID, CloudTransport: test_utils.FakeTransportName, Roles: []string{}, Alias: externalID}}))
			Expect(sender.rctx.GetID()).To(Equal(nodeID))
		})

		It("returns a transient failure so Lambda retries it", func() {
			boom := errors.New("boom")
			sender.err = boom
			Expect(send(fakeAll, event(paramsTopic, sentAt))).To(MatchError(boom))
		})

		It("passes a zero SentAt through as the zero time", func() {
			Expect(send(fakeAll, event(paramsTopic, 0))).To(Succeed())
			Expect(sender.sent).To(HaveLen(1))
			Expect(sender.sent[0].SentAt.IsZero()).To(BeTrue())
		})

		It("drops a topic that names another node group's shadow", func() {
			Expect(send(fakeAll, event(transport.PluginParamsTopic(test_utils.FakeTransportName, nodeID, "params-g2"), sentAt))).To(Succeed())
			Expect(sender.sent).To(BeEmpty())
		})

		It("drops a topic another plugin owns", func() {
			Expect(send(fakeAll, event(transport.PluginParamsTopic(otherTransport, nodeID, shadow), sentAt))).To(Succeed())
			Expect(sender.sent).To(BeEmpty())
		})

		It("drops a node in no group", func() {
			claim("n2", test_utils.FakeTransportName, "")
			Expect(send(fakeAll, event(transport.PluginParamsTopic(test_utils.FakeTransportName, "n2", "params-"), sentAt))).To(Succeed())
			Expect(sender.sent).To(BeEmpty())
		})

		It("drops a node whose group row names another transport", func() {
			addToGroup(groupID, "n2", group_node_db.MQTTNode)
			Expect(send(fakeAll, event(transport.PluginParamsTopic(test_utils.FakeTransportName, "n2", shadow), sentAt))).To(Succeed())
			Expect(sender.sent).To(BeEmpty())
		})

		It("returns an error when the group row cannot be read", func() {
			awscommon.SetDynamoDBClient(&mock.FailingIndexQuery{DynamoDBMock: dynamo, IndexName: group_node_db.GroupDeviceMappingByNodeIDIndex})
			Expect(send(fakeAll, event(paramsTopic, sentAt))).To(HaveOccurred())
			Expect(sender.sent).To(BeEmpty())
		})
	})

	Context("from group control, carrying the member's row", func() {
		member := func(cloudTransport string) json.RawMessage {
			raw, err := json.Marshal(transport.ToNodeEvent{Topic: paramsTopic, SentAt: sentAt, Payload: payload, Member: json.RawMessage(`{"group":"` + groupID + `","cloud_transport":"` + cloudTransport + `","alias":"` + externalID + `"}`)})
			Expect(err).NotTo(HaveOccurred())
			return raw
		}

		It("hands the control message to ToNode with the carried row, reading no group row", func() {
			// A failing index read proves the carried row is used.
			awscommon.SetDynamoDBClient(&mock.FailingIndexQuery{DynamoDBMock: dynamo, IndexName: group_node_db.GroupDeviceMappingByNodeIDIndex})
			Expect(send(fakeAll, member(test_utils.FakeTransportName))).To(Succeed())
			Expect(sender.sent).To(Equal([]transport.ToNodeMessage{{
				Kind:    transport.ToNodeGroupControl,
				NodeID:  nodeID,
				Shadow:  shadow,
				Alias:   externalID,
				Payload: payload,
				SentAt:  time.UnixMilli(sentAt),
			}}))
			Expect(sender.groups).To(Equal([]group_node_db.NodesGroups{{Group: groupID, CloudTransport: test_utils.FakeTransportName, Alias: externalID}}))
		})

		It("still drops a carried row that names another transport", func() {
			Expect(send(fakeAll, member(otherTransport))).To(Succeed())
			Expect(sender.sent).To(BeEmpty())
		})
	})

	Context("with a maximum age", func() {
		aged := test_utils.FakeTransport{MaxAge: time.Minute}

		It("drops a message older than the transport sends", func() {
			Expect(send(aged, event(paramsTopic, time.Now().Add(-time.Hour).UnixMilli()))).To(Succeed())
			Expect(sender.sent).To(BeEmpty())
		})

		It("sends a message within it", func() {
			Expect(send(aged, event(paramsTopic, sentAt))).To(Succeed())
			Expect(sender.sent).To(HaveLen(1))
		})

		It("sends a message with no timestamp", func() {
			Expect(send(aged, event(paramsTopic, 0))).To(Succeed())
			Expect(sender.sent).To(HaveLen(1))
		})
	})

	Context("on a from_cloud topic", func() {
		It("hands the payload to ToNode as from_cloud", func() {
			Expect(send(fakeAll, event(fromCloudTopic, sentAt))).To(Succeed())

			Expect(sender.sent).To(Equal([]transport.ToNodeMessage{{
				Kind:    transport.ToNodeFromCloud,
				NodeID:  nodeID,
				Alias:   externalID,
				Payload: payload,
				SentAt:  time.UnixMilli(sentAt),
			}}))
			Expect(sender.groups).To(Equal([]group_node_db.NodesGroups{{Group: groupID, CloudTransport: test_utils.FakeTransportName, Roles: []string{}, Alias: externalID}}))
		})

		It("returns a transient failure so Lambda retries it", func() {
			boom := errors.New("boom")
			sender.err = boom
			Expect(send(fakeAll, event(fromCloudTopic, sentAt))).To(MatchError(boom))
		})

		It("drops a topic another plugin owns", func() {
			Expect(send(fakeAll, event(transport.PluginFromCloudTopic(otherTransport, nodeID), sentAt))).To(Succeed())
			Expect(sender.sent).To(BeEmpty())
		})

		It("drops a node in no group", func() {
			Expect(send(fakeAll, event(transport.PluginFromCloudTopic(test_utils.FakeTransportName, "n2"), sentAt))).To(Succeed())
			Expect(sender.sent).To(BeEmpty())
		})
	})

	It("drops a malformed event", func() {
		Expect(send(fakeAll, json.RawMessage(`{"topic":`))).To(Succeed())
		Expect(sender.sent).To(BeEmpty())
	})
})
