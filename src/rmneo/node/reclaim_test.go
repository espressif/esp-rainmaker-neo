// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/iotutil"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/iot"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// selfSignedPEM is a certificate with CN = cn, as a claim issues over a device's own key.
func selfSignedPEM(commonName string) string {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: commonName}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

var _ = Describe("ReplaceNodeInRmng of a plugin node", func() {
	const nodeID = "plugin-node"
	var (
		ctx        *rmngctx.RmngContext
		iotClient  *mock.IoTClientMock
		pluginCert string
	)

	// claimedByPlugin leaves the node as a plugin's claim does: a record naming the plugin and its device, and a thing holding the device's certificate with a policy the replacement must not inherit.
	claimedByPlugin := func() {
		ExpectWithOffset(1, node_details_db.NewNodeDetailsDB(ctx).ClaimForCloudTransportAsRead(nodeID, "fake", nil)).To(Succeed())
		_, err := awscommon.GetDynamoDBClient().UpdateItem(ctx.Context, &dynamodb.UpdateItemInput{
			TableName:                 aws.String(node_details_db.NodeDetailsTable),
			Key:                       map[string]types.AttributeValue{"node_id": &types.AttributeValueMemberS{Value: nodeID}},
			UpdateExpression:          aws.String("SET #a = :a"),
			ExpressionAttributeNames:  map[string]string{"#a": "alias_fk"},
			ExpressionAttributeValues: map[string]types.AttributeValue{":a": &types.AttributeValueMemberS{Value: "device-1"}},
		})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		arn, err := iotutil.RegisterCertificate(ctx.Context, pluginCert)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		ExpectWithOffset(1, iotutil.CreateThing(ctx.Context, nodeID)).To(Succeed())
		ExpectWithOffset(1, iotutil.AttachCertificateToThing(ctx.Context, nodeID, arn)).To(Succeed())
		_, err = iotClient.AttachPolicy(ctx.Context, &iot.AttachPolicyInput{PolicyName: aws.String("rmng-bridge-policy"), Target: aws.String(arn)})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
	}
	record := func() *node_details_db.NodeDetails {
		details, err := node_details_db.NewNodeDetailsDB(ctx).GetNodeDetails(nodeID)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return details
	}
	expectUnchanged := func() {
		ExpectWithOffset(1, record().CloudTransport()).To(Equal("fake"))
		ExpectWithOffset(1, record().Alias(transport.AliasFor("fk"))).To(Equal("device-1"))
		ExpectWithOffset(1, iotClient.VerifyThingHasCertificate(nodeID, pluginCert)).To(BeTrue())
		ExpectWithOffset(1, iotClient.VerifyCertificateActive(pluginCert)).To(BeTrue())
	}

	BeforeEach(func() {
		test_utils.TestSetup()
		ctx = rmngctx.NewRmngContext(utils.NewSystemActor())
		iotClient = awscommon.GetIoTClient().(*mock.IoTClientMock)
		DeferCleanup(test_utils.UseTransports(test_utils.FakeTransport{NoFromCloud: true, Subscribed: []transport.Hook{transport.HookNodeRolesChanged}}))
		pluginCert = selfSignedPEM(nodeID)
		claimedByPlugin()
	})

	It("makes it a node on its own session, retiring the plugin's certificate first and keeping the plugin's device", func() {
		typeChanges := recordTypeChanges()
		wifiCert := selfSignedPEM(nodeID)
		Expect(node.ReplaceNodeInRmng(ctx, nodeID, wifiCert, []string{"env:wifi"}, node.Registration{})).To(Succeed())
		details := record()
		Expect(details.CloudTransport()).To(Equal("mqtt"))
		Expect(details.Roles()).To(BeEmpty())
		Expect(details.Alias(transport.AliasFor("fk"))).To(Equal("device-1"), "a later plugin claim reuses the device")
		Expect(iotClient.VerifyThingHasCertificate(nodeID, wifiCert)).To(BeTrue())
		Expect(iotClient.VerifyThingHasCertificate(nodeID, pluginCert)).To(BeFalse())
		Expect(iotClient.VerifyCertificateActive(pluginCert)).To(BeFalse())
		Expect(typeChanges()).To(HaveLen(1), "the plugin that lost the node is told")
	})

	It("moves the node's group row onto MQTT for a claimant who is not in the group", func() {
		Expect(group_node_db.NewGroupNodeDB(ctx).AddNode("plugin-group", nodeID, group_node_db.PluginNode("fake", false), nil)).To(Succeed())
		claimant := rmngctx.NewRmngContext(user.NewUser("claimant"))
		Expect(claimant.SetAllowMultiple([]string{utils.NodeAdminAll.String(), utils.NodeAll.String(), utils.NodeWriteShadow.String()}, nodeID)).To(Succeed())

		Expect(node.ReplaceNodeInRmng(claimant, nodeID, selfSignedPEM(nodeID), nil, node.Registration{Roles: []string{"hub"}})).To(Succeed())

		row, err := group_node_db.NewGroupNodeDB(ctx).GetGroupNode("plugin-group", nodeID)
		Expect(err).NotTo(HaveOccurred())
		Expect(row.ToNodeTransports()).To(Equal(group_node_db.MQTTNode))
		Expect(row.Transports).To(Equal([]string{"mqtt"}))
		Expect(row.Roles).To(Equal([]string{"hub"}))
	})

	It("records the roles the re-claim states", func() {
		Expect(node.ReplaceNodeInRmng(ctx, nodeID, selfSignedPEM(nodeID), nil, node.Registration{Roles: []string{"hub"}})).To(Succeed())
		Expect(record().Roles()).To(Equal([]string{"hub"}))
		Expect(record().CloudTransport()).To(Equal("mqtt"))
	})

	It("changes nothing when the plugin's certificate cannot be deactivated", func() {
		iotClient.ForceUpdateCertificateError = true
		Expect(node.ReplaceNodeInRmng(ctx, nodeID, selfSignedPEM(nodeID), nil, node.Registration{})).NotTo(Succeed())
		expectUnchanged()
	})

	It("leaves the node on the plugin with no active certificate when the new one cannot be bound, and the next claim recovers it", func() {
		iotClient.ForceCertAttachmentError = true
		Expect(node.ReplaceNodeInRmng(ctx, nodeID, selfSignedPEM(nodeID), nil, node.Registration{})).NotTo(Succeed())
		Expect(record().CloudTransport()).To(Equal("fake"))
		Expect(iotClient.VerifyCertificateActive(pluginCert)).To(BeFalse())

		iotClient.ForceCertAttachmentError = false
		wifiCert := selfSignedPEM(nodeID)
		Expect(node.ReplaceNodeInRmng(ctx, nodeID, wifiCert, nil, node.Registration{})).To(Succeed())
		Expect(record().CloudTransport()).To(Equal("mqtt"))
		Expect(iotClient.VerifyThingHasCertificate(nodeID, wifiCert)).To(BeTrue())
	})

	It("changes nothing for a certificate that does not parse", func() {
		Expect(node.ReplaceNodeInRmng(ctx, nodeID, "not-a-pem", nil, node.Registration{})).NotTo(Succeed())
		expectUnchanged()
	})

	It("returns ErrNodeNotFound for a node with no record", func() {
		Expect(node.ReplaceNodeInRmng(ctx, "no-such-node", selfSignedPEM("no-such-node"), nil, node.Registration{})).To(MatchError(node.ErrNodeNotFound))
	})

	It("refuses an admin certificate update: only a claim changes a node's transport", func() {
		Expect(node.UpdateNodeInRmng(ctx, nodeID, selfSignedPEM(nodeID), nil, nil, node.Registration{})).To(MatchError(node.ErrNodeOnPlugin))
		expectUnchanged()
	})
})
