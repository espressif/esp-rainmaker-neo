// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package hooks_test

import (
	"context"
	"errors"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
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

const (
	nodeID         = "n1"
	otherNodeID    = "n2"
	groupID        = "g1"
	externalID     = "dev-1"
	otherTransport = "other"
)

var (
	alias         = transport.AliasFor(test_utils.FakeTransportName)
	fakeTransport = test_utils.FakeTransport{}
)

func setup() {
	test_utils.TestSetup()
}

// claim leaves id's record on transportName, naming externalID as the plugin's own id when externalID is not empty.
func claim(id, transportName, externalID string) {
	db := node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor()))
	Expect(db.ClaimForCloudTransportAsRead(id, transportName, nil)).To(Succeed())
	if externalID != "" {
		Expect(db.RecordAlias(id, alias, "", externalID)).To(Equal(externalID))
	}
}

type fakeHooks struct {
	calls []any
	rctx  *rmngctx.RmngContext
	err   error
}

func (h *fakeHooks) record(rctx *rmngctx.RmngContext, call any) error {
	h.rctx = rctx
	h.calls = append(h.calls, call)
	return h.err
}

func (h *fakeHooks) OnNodeConfigUploaded(rctx *rmngctx.RmngContext, upload hooks.NodeConfigUpload) error {
	return h.record(rctx, upload)
}

func (h *fakeHooks) OnNodeAssociated(rctx *rmngctx.RmngContext, event hooks.NodeAssociatedEvent) error {
	return h.record(rctx, event)
}

func (h *fakeHooks) OnNodeLeftGroup(rctx *rmngctx.RmngContext, event hooks.NodeLeftGroupEvent) error {
	return h.record(rctx, event)
}

func (h *fakeHooks) OnNodeDisconnected(rctx *rmngctx.RmngContext, event hooks.NodeDisconnectedEvent) error {
	return h.record(rctx, event)
}

// actsOnlyOnNode reports whether rctx is the system actor allowed on nodeID and refused on any other node.
func actsOnlyOnNode(rctx *rmngctx.RmngContext) bool {
	_, ok := rctx.GetAccessor().(*utils.SystemActor)
	return ok && rctx.IsAuthorized(utils.NodeGet, nodeID) == nil && rctx.IsAuthorized(utils.NodeGet, otherNodeID) != nil
}

var _ = Describe("the hook wrappers", func() {
	var (
		ctx  context.Context
		fake *fakeHooks
		boom error
	)

	BeforeEach(func() {
		setup()
		ctx = context.Background()
		fake = &fakeHooks{}
		boom = errors.New("boom")
	})

	Describe("NodeConfigUploadedLambda", func() {
		var dynamo *mock.DynamoDBMock

		BeforeEach(func() {
			dynamo = awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
			claim(nodeID, test_utils.FakeTransportName, externalID)
		})

		uploaded := func(nodeTransport, id string) error {
			return hooks.NodeConfigUploadedLambdaHandler(fakeTransport, fake.OnNodeConfigUploaded)(ctx, hooks.NodeConfigUploadedEvent{Node: hooks.Node{NodeID: id, CloudTransport: nodeTransport}})
		}

		It("hands the handler the record, read as the system actor on that node only", func() {
			Expect(uploaded(test_utils.FakeTransportName, nodeID)).To(Succeed())
			Expect(fake.calls).To(HaveLen(1))
			upload := fake.calls[0].(hooks.NodeConfigUpload)
			Expect(upload.NodeID).To(Equal(nodeID))
			Expect(upload.Details.Alias(alias)).To(Equal(externalID))
			Expect(actsOnlyOnNode(fake.rctx)).To(BeTrue())
		})

		It("returns the handler's error", func() {
			fake.err = boom
			Expect(uploaded(test_utils.FakeTransportName, nodeID)).To(MatchError(boom))
		})

		It("returns an error when the record cannot be read", func() {
			awscommon.SetDynamoDBClient(&mock.FailingGetItem{DynamoDBMock: dynamo, TableName: node_details_db.NodeDetailsTable})
			Expect(uploaded(test_utils.FakeTransportName, nodeID)).To(HaveOccurred())
			Expect(fake.calls).To(BeEmpty())
		})

		DescribeTable("drops without calling the handler",
			func(prepare func(), nodeTransport, id string) {
				prepare()
				Expect(uploaded(nodeTransport, id)).To(Succeed())
				Expect(fake.calls).To(BeEmpty())
			},
			Entry("an event for another transport", func() {}, otherTransport, nodeID),
			Entry("an event naming no node", func() {}, test_utils.FakeTransportName, ""),
			Entry("a node with no record", func() {}, test_utils.FakeTransportName, "n2"),
			Entry("a record on another transport", func() { claim("n2", otherTransport, "") }, test_utils.FakeTransportName, "n2"),
		)
	})

	Describe("NodeAssociatedLambda", func() {
		event := hooks.NodeAssociatedEvent{Node: hooks.Node{NodeID: nodeID, CloudTransport: test_utils.FakeTransportName}, Association: hooks.Association{GroupID: groupID, UserID: "u1"}}

		It("passes the event to the handler as the system actor on that node only", func() {
			Expect(hooks.NodeAssociatedLambdaHandler(fakeTransport, fake.OnNodeAssociated)(ctx, event)).To(Succeed())
			Expect(fake.calls).To(Equal([]any{event}))
			Expect(actsOnlyOnNode(fake.rctx)).To(BeTrue())
		})

		It("returns the handler's error", func() {
			fake.err = boom
			Expect(hooks.NodeAssociatedLambdaHandler(fakeTransport, fake.OnNodeAssociated)(ctx, event)).To(MatchError(boom))
		})

		It("drops an event for another transport or naming no node", func() {
			other, empty := event, event
			other.CloudTransport, empty.NodeID = otherTransport, ""
			Expect(hooks.NodeAssociatedLambdaHandler(fakeTransport, fake.OnNodeAssociated)(ctx, other)).To(Succeed())
			Expect(hooks.NodeAssociatedLambdaHandler(fakeTransport, fake.OnNodeAssociated)(ctx, empty)).To(Succeed())
			Expect(fake.calls).To(BeEmpty())
		})
	})

	Describe("NodeLeftGroupLambda", func() {
		event := hooks.NodeLeftGroupEvent{Node: hooks.Node{NodeID: nodeID, CloudTransport: test_utils.FakeTransportName}, OldGroupID: groupID}

		It("passes the event to the handler as the system actor on that node only", func() {
			Expect(hooks.NodeLeftGroupLambdaHandler(fakeTransport, fake.OnNodeLeftGroup)(ctx, event)).To(Succeed())
			Expect(fake.calls).To(Equal([]any{event}))
			Expect(actsOnlyOnNode(fake.rctx)).To(BeTrue())
		})

		It("returns the handler's error", func() {
			fake.err = boom
			Expect(hooks.NodeLeftGroupLambdaHandler(fakeTransport, fake.OnNodeLeftGroup)(ctx, event)).To(MatchError(boom))
		})

		It("drops an event for another transport or naming no node", func() {
			other, empty := event, event
			other.CloudTransport, empty.NodeID = otherTransport, ""
			Expect(hooks.NodeLeftGroupLambdaHandler(fakeTransport, fake.OnNodeLeftGroup)(ctx, other)).To(Succeed())
			Expect(hooks.NodeLeftGroupLambdaHandler(fakeTransport, fake.OnNodeLeftGroup)(ctx, empty)).To(Succeed())
			Expect(fake.calls).To(BeEmpty())
		})
	})

	Describe("NodeDisconnectedLambda", func() {
		const role = "bridge"
		roleTransport := test_utils.FakeTransport{TransportName: role}
		event := hooks.NodeDisconnectedEvent{
			Node:          hooks.Node{NodeID: nodeID, Roles: []string{role}},
			PresenceEvent: transport.PresenceEvent{ClientID: nodeID, EventType: "disconnected", Timestamp: 1700000000000},
		}

		It("passes the event to the handler of a role the node has, as the system actor on that node only", func() {
			Expect(hooks.NodeDisconnectedLambdaHandler(roleTransport, fake.OnNodeDisconnected)(ctx, event)).To(Succeed())
			Expect(fake.calls).To(Equal([]any{event}))
			Expect(actsOnlyOnNode(fake.rctx)).To(BeTrue())
		})

		It("returns the handler's error", func() {
			fake.err = boom
			Expect(hooks.NodeDisconnectedLambdaHandler(roleTransport, fake.OnNodeDisconnected)(ctx, event)).To(MatchError(boom))
		})

		It("drops an event for a node without the role or naming no node", func() {
			empty := event
			empty.NodeID = ""
			Expect(hooks.NodeDisconnectedLambdaHandler(fakeTransport, fake.OnNodeDisconnected)(ctx, event)).To(Succeed())
			Expect(hooks.NodeDisconnectedLambdaHandler(roleTransport, fake.OnNodeDisconnected)(ctx, empty)).To(Succeed())
			Expect(fake.calls).To(BeEmpty())
		})
	})

})
