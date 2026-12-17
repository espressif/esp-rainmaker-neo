// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package plugin_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func TestPlugin(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Transport Plugin Suite")
}

const (
	nodeID         = "n1"
	groupID        = "g1"
	externalID     = "dev-1"
	otherTransport = "other"
)

var (
	alias   = transport.AliasFor("fake")
	fakeAll = test_utils.FakeTransport{}
)

// setup installs fresh mocks with the fake's alias index and returns the DynamoDB mock.
func setup() *mock.DynamoDBMock {
	test_utils.TestSetup()
	return awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
}

func systemCtx() *rmngctx.RmngContext {
	return rmngctx.NewRmngContext(utils.NewSystemActor())
}

// claim leaves id's record on transportName, naming externalID as the plugin's own id when externalID is not empty.
func claim(id, transportName, externalID string) {
	db := node_details_db.NewNodeDetailsDB(systemCtx())
	Expect(db.ClaimForCloudTransportAsRead(id, transportName, nil)).To(Succeed())
	if externalID != "" {
		Expect(db.RecordAlias(id, alias, "", externalID)).To(Equal(externalID))
	}
}

// addToGroup writes id's row as association does, copying the alias from the record of a node on the fake.
func addToGroup(group, id string, nodeTransports group_node_db.NodeTransports) {
	if nodeTransports.CloudTransport == test_utils.FakeTransportName {
		details, err := node_details_db.NewNodeDetailsDB(systemCtx()).GetNodeDetails(id)
		Expect(err).NotTo(HaveOccurred())
		nodeTransports.Alias = details.Alias(alias)
	}
	Expect(group_node_db.NewGroupNodeDB(systemCtx()).AddNode(group, id, nodeTransports, nil)).To(Succeed())
}

func onFake() group_node_db.NodeTransports {
	return group_node_db.PluginNode(test_utils.FakeTransportName, false)
}
