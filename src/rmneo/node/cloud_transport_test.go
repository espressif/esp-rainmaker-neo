// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"errors"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

var _ = Describe("node record and cloud transport", func() {
	const nodeID = "n1"
	alias := transport.AliasFor(test_utils.FakeTransportName)
	systemCtx := func() *rmngctx.RmngContext { return rmngctx.NewRmngContext(utils.NewSystemActor()) }
	addRecord := func(roles []string) {
		Expect(node_details_db.NewNodeDetailsDB(systemCtx()).AddNode(node_details_db.NewNodeDetails(nodeID, transport.TransportMQTT, roles, nil))).To(Succeed())
	}
	clientStatus := func(err error) int {
		var rmErr *rmerror.RMError
		Expect(errors.As(err, &rmErr)).To(BeTrue())
		status, _ := rmErr.ClientError()
		return status
	}

	BeforeEach(func() {
		test_utils.TestSetup()
	})

	Describe("GetRecord", func() {
		It("returns nil for a node with no record", func() {
			Expect(node.GetRecord(systemCtx(), nodeID)).To(BeNil())
		})

		It("returns the record", func() {
			addRecord(nil)
			details, err := node.GetRecord(systemCtx(), nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(details.CloudTransport()).To(Equal(transport.TransportMQTT))
		})

		It("refuses a caller with no grant on the node", func() {
			addRecord(nil)
			_, err := node.GetRecord(rmngctx.NewRmngContext(user.NewUser("stranger")), nodeID)
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("RecordAlias", func() {
		It("keeps the id recorded first", func() {
			Expect(node.ClaimForPlugin(systemCtx(), nodeID, test_utils.FakeTransportName, nil)).To(Succeed())
			Expect(node.RecordAlias(systemCtx(), nodeID, alias, "", "d1")).To(Equal("d1"))
			Expect(node.RecordAlias(systemCtx(), nodeID, alias, "", "d2")).To(Equal("d1"))
		})

		It("fails on a node with no record", func() {
			_, err := node.RecordAlias(systemCtx(), nodeID, alias, "", "d1")
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("ClaimForPlugin", func() {
		It("moves a node on its own session onto the plugin", func() {
			addRecord(nil)
			read, err := node.GetRecord(systemCtx(), nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(node.ClaimForPlugin(systemCtx(), nodeID, test_utils.FakeTransportName, read)).To(Succeed())
			Expect(node.GetRecord(systemCtx(), nodeID)).To(HaveField("CloudTransport()", test_utils.FakeTransportName))
		})

		It("refuses a node holding a role with 403", func() {
			addRecord([]string{"bridge"})
			read, err := node.GetRecord(systemCtx(), nodeID)
			Expect(err).NotTo(HaveOccurred())
			err = node.ClaimForPlugin(systemCtx(), nodeID, test_utils.FakeTransportName, read)
			Expect(err).To(MatchError(node_details_db.ErrOwnedByOtherCloudTransport))
			Expect(clientStatus(err)).To(Equal(http.StatusForbidden))
		})

		It("answers 503 for a record written since the caller read none", func() {
			addRecord(nil)
			err := node.ClaimForPlugin(systemCtx(), nodeID, test_utils.FakeTransportName, nil)
			Expect(err).To(MatchError(node_details_db.ErrNodeChanged))
			Expect(clientStatus(err)).To(Equal(http.StatusServiceUnavailable))
		})
	})

	Describe("RecordCloudTransport", func() {
		It("types a pure Matter node matter_bridge", func() {
			Expect(node.RecordCloudTransport(systemCtx(), nodeID, group_node_db.PureMatterNode)).To(BeEmpty())
			Expect(node.GetRecord(systemCtx(), nodeID)).To(HaveField("CloudTransport()", transport.TransportMatterBridge))
		})

		It("leaves a node on its own session alone", func() {
			Expect(node.RecordCloudTransport(systemCtx(), nodeID, group_node_db.MQTTNode)).To(BeEmpty())
			Expect(node.GetRecord(systemCtx(), nodeID)).To(BeNil())
		})

		It("types a plugin's node and returns the alias the plugin recorded", func() {
			Expect(node.ClaimForPlugin(systemCtx(), nodeID, test_utils.FakeTransportName, nil)).To(Succeed())
			Expect(node.RecordAlias(systemCtx(), nodeID, alias, "", "d1")).To(Equal("d1"))
			Expect(node.RecordCloudTransport(systemCtx(), nodeID, group_node_db.PluginNode(test_utils.FakeTransportName, true))).To(Equal("d1"))
		})

		It("passes on the 403 of a node holding a role", func() {
			addRecord([]string{"bridge"})
			_, err := node.RecordCloudTransport(systemCtx(), nodeID, group_node_db.PluginNode(test_utils.FakeTransportName, true))
			Expect(clientStatus(err)).To(Equal(http.StatusForbidden))
		})
	})
})
