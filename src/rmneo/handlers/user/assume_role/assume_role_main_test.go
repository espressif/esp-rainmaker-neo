// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/sharing_request_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/user_group_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"

	"github.com/espressif/esp-rainmaker-neo/src/espuser/auth"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodb_types "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// putNodeInGroup adds a group_device_mapping row directly via the dynamo mock, bypassing the user-level AddNode authz that would block users who don't yet own the node.
func putNodeInGroup(ctx context.Context, groupID, nodeID string, subgroups ...string) {
	item := map[string]dynamodb_types.AttributeValue{
		"group_id": &dynamodb_types.AttributeValueMemberS{Value: groupID},
		"node_id":  &dynamodb_types.AttributeValueMemberS{Value: nodeID},
	}
	for i, sg := range subgroups {
		if sg == "" {
			continue
		}
		item[fmt.Sprintf("subgrp%d", i+1)] = &dynamodb_types.AttributeValueMemberS{Value: sg}
	}
	_, err := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock).PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(group_node_db.GroupDeviceMappingTable),
		Item:      item,
	})
	Expect(err).To(BeNil())
}

// setRowTransport sets the transport on the node's group row, which decides whether the params service grants a shadow write.
func setRowTransport(ctx context.Context, groupID, nodeID, transportName string) {
	ddb := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
	key := map[string]dynamodb_types.AttributeValue{
		"group_id": &dynamodb_types.AttributeValueMemberS{Value: groupID},
		"node_id":  &dynamodb_types.AttributeValueMemberS{Value: nodeID},
	}
	got, err := ddb.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(group_node_db.GroupDeviceMappingTable), Key: key})
	Expect(err).To(BeNil())
	Expect(got.Item).ToNot(BeNil())
	got.Item["cloud_transport"] = &dynamodb_types.AttributeValueMemberS{Value: transportName}
	_, err = ddb.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(group_node_db.GroupDeviceMappingTable), Item: got.Item})
	Expect(err).To(BeNil())
}

// putEmptySubEntityGrant writes a subentity user-group row with no shared subgroups, a state the sharing APIs never leave behind but the policy builders must still deny.
func putEmptySubEntityGrant(ctx context.Context, userID, groupID string) {
	_, err := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock).PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(user_group_db.UserGroupMappingTable),
		Item: map[string]dynamodb_types.AttributeValue{
			"user_id":     &dynamodb_types.AttributeValueMemberS{Value: userID},
			"group_id":    &dynamodb_types.AttributeValueMemberS{Value: groupID},
			"access_type": &dynamodb_types.AttributeValueMemberS{Value: string(utils.GroupSubEntityAccess)},
		},
	})
	Expect(err).To(BeNil())
}

var (
	profile    *mock.Profile
	timingFile *os.File
	_          = BeforeSuite(func() {
		timingFile, _ = test_utils.CreateCommonSummaryFile("assume_role_main.txt")
	})
)

type ActionResourcePair struct {
	Action   string
	Resource []string
}

// supportedGroupsPerSession is the largest number of full-access groups whose ARNs still fit maxSessionPolicyChars on the unscoped route: ~273 chars per group on ~650 of fixed overhead.
const supportedGroupsPerSession = 5

// supportedSharedSubgroupsPerSession is the same budget for a caller holding only shared subgroups: ~298 chars per subgroup (shadow filter, unicast and subgroup control ARNs).
const supportedSharedSubgroupsPerSession = 4

func TestAssumeRoleMain(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Assume Role Main Suite")
}

var _ = Describe("Assume Role Main", func() {
	var (
		ctx           context.Context
		stsMock       *mock.STSMock
		testUser      *user.User
		testUser2     *user.User
		rmng_context  *rmngctx.RmngContext
		rmng_context2 *rmngctx.RmngContext
		testGroup     *group.Group
		topicPrefix   string
	)

	BeforeEach(func() {
		ctx = context.Background()
		test_utils.TestSetup()
		stsMock = awscommon.GetSTSClient().(*mock.STSMock)

		GinkgoT().Setenv("IOT_USER_ROLE_ARN", "arn:aws:iam::123456789012:role/IoTUserRole")
		GinkgoT().Setenv("AWS_REGION", "us-east-1")

		testUser, rmng_context = test_utils.SetupTestUser(ctx, "test-user-id", "test-user@example.com")
		var err error
		testGroup, err = group.CreateGroupForUserWithOptions(rmng_context, "Test Group", nil)
		Expect(err).To(BeNil())
		Expect(testGroup).ToNot(BeNil())
		topicPrefix = "arn:aws:iot:us-east-1:00112233445566778899:"

		testUser2, rmng_context2 = test_utils.SetupTestUser(ctx, "test-user-id-2", "test-user-id-2@example.com")
	})

	AfterEach(func() {
		os.Unsetenv("IOT_USER_ROLE_ARN")
	})

	Describe("MQTT mode (no services)", func() {
		It("should set correct policy of the group the user is part of", func() {
			CallAssumeRoleHandler(ctx, testUser.GetID())

			policy := *stsMock.GetLastAssumeRoleInput().Policy

			expectedPairs := []ActionResourcePair{
				{
					Action: "iot:Publish",
					Resource: []string{
						topicPrefix + "topic/rainmaker*nodes/*/user/params-" + testGroup.GroupID + "*/*",
						topicPrefix + "topic/rainmaker/nodes/groups/" + testGroup.GroupID + "/*control",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + testGroup.GroupID + "*/*",
					},
				},
				{
					Action: "iot:Subscribe",
					Resource: []string{
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + testGroup.GroupID + "*/*",
					},
				},
				{
					Action: "iot:Connect",
					Resource: []string{
						topicPrefix + "client/user:test-user@example.com:*",
					},
				},
			}

			for _, pair := range expectedPairs {
				resources := GetResourceForAction(policy, pair.Action)
				Expect(resources).To(ConsistOf(pair.Resource), "For action: "+pair.Action)
			}
		})

		It("should let a user request only its own groups' params shadows and never write or delete one", func() {
			CallAssumeRoleHandler(ctx, testUser.GetID())
			policy := *stsMock.GetLastAssumeRoleInput().Policy

			for _, resource := range GetResourceForAction(policy, "iot:Publish") {
				if strings.Contains(resource, "$aws/") {
					Expect(resource).To(Equal(topicPrefix+"*/$aws/things/*/shadow/name/params-"+testGroup.GroupID+"*/*"), "no publish resource reaches jobs, the classic shadow or another group's shadow")
				}
			}
			Expect(resourcesFor(policy, "Deny", "iot:Publish")).To(ConsistOf("arn:aws:iot:*:*:topic/$aws/*/update*", "arn:aws:iot:*:*:topic/$aws/*/delete*"))
		})

		It("should set correct policy if user is part of multiple groups", func() {
			group2, err := group.CreateGroupForUserWithOptions(rmng_context, "Test Group 2", nil)
			Expect(err).To(BeNil())
			Expect(group2).ToNot(BeNil())

			CallAssumeRoleHandler(ctx, testUser.GetID())
			policy := *stsMock.GetLastAssumeRoleInput().Policy
			expectedPairs := []ActionResourcePair{
				{
					Action: "iot:Publish",
					Resource: []string{
						topicPrefix + "topic/rainmaker*nodes/*/user/params-" + testGroup.GroupID + "*/*",
						topicPrefix + "topic/rainmaker/nodes/groups/" + testGroup.GroupID + "/*control",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + testGroup.GroupID + "*/*",
						topicPrefix + "topic/rainmaker*nodes/*/user/params-" + group2.GroupID + "*/*",
						topicPrefix + "topic/rainmaker/nodes/groups/" + group2.GroupID + "/*control",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + group2.GroupID + "*/*",
					},
				},
				{
					Action: "iot:Subscribe",
					Resource: []string{
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + testGroup.GroupID + "*/*",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + group2.GroupID + "*/*",
					},
				},
			}

			for _, pair := range expectedPairs {
				resources := GetResourceForAction(policy, pair.Action)
				// A policy's resource list is a set: the groups it is built from come back in group-id order, and those IDs are random per run.
				Expect(resources).To(ConsistOf(pair.Resource), "For action: "+pair.Action)
			}
		})

		It("should set correct policy for a user with owned groups and those shared with them", func() {
			group3, err := group.CreateGroupForUserWithOptions(rmng_context2, "Test Group 3", nil)
			Expect(err).To(BeNil())
			Expect(group3).ToNot(BeNil())

			_, err = group.ShareGroupWithTarget(rmng_context, testGroup.GroupID, group.ShareTarget{UserID: testUser2.GetID()}, utils.GroupSecondaryAccess, auth.UserInfo{})
			Expect(err).To(BeNil())
			sharingRequests, err := group.GetMySharingRequests(rmng_context2)
			Expect(err).To(BeNil())
			Expect(sharingRequests).To(HaveLen(1))
			sharingRequestID := sharingRequests[0].SharingRequestID
			err = group.ApproveSharingRequest(rmng_context2, sharingRequestID)
			Expect(err).To(BeNil())

			dbMock := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
			dbMock.ProfileReset()

			CallAssumeRoleHandler(ctx, testUser2.GetID())

			p := dbMock.ProfileGet()
			profile = &p
			readCount, writeCount := profile.TotalCounts()
			// 1 for ListGroupsForUser, 1 LoadGroup per group (2) and 1 for the OIDC caller ResolveESPUserByID lookup.
			Expect(readCount).To(Equal(4))
			Expect(writeCount).To(Equal(0))

			policy := *stsMock.GetLastAssumeRoleInput().Policy
			expectedPairs := []ActionResourcePair{
				{
					Action: "iot:Publish",
					Resource: []string{
						topicPrefix + "topic/rainmaker*nodes/*/user/params-" + group3.GroupID + "*/*",
						topicPrefix + "topic/rainmaker/nodes/groups/" + group3.GroupID + "/*control",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + group3.GroupID + "*/*",
						topicPrefix + "topic/rainmaker*nodes/*/user/params-" + testGroup.GroupID + "*/*",
						topicPrefix + "topic/rainmaker/nodes/groups/" + testGroup.GroupID + "/*control",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + testGroup.GroupID + "*/*",
					},
				},
				{
					Action: "iot:Subscribe",
					Resource: []string{
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + group3.GroupID + "*/*",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + testGroup.GroupID + "*/*",
					},
				},
			}

			for _, pair := range expectedPairs {
				resources := GetResourceForAction(policy, pair.Action)
				Expect(resources).To(ConsistOf(pair.Resource), "For action: "+pair.Action)
			}
		})

		It("should set correct policy for a user with multiple subgroups", func() {
			group3, err := group.CreateGroupForUserWithOptions(rmng_context2, "Test Group 3", nil)
			Expect(err).To(BeNil())
			Expect(group3).ToNot(BeNil())

			subGroup, err := group.CreateSubGroup(rmng_context, testGroup.GroupID, "Test Sub Group", nil)
			Expect(err).To(BeNil())
			Expect(subGroup).ToNot(BeNil())

			_, err = group.ShareSubGroupWithTarget(rmng_context, testGroup.GroupID, subGroup.SubGroupID, group.ShareTarget{UserID: testUser2.GetID()}, auth.UserInfo{})
			Expect(err).To(BeNil())
			sharingRequests, err := group.GetMySharingRequests(rmng_context2)
			Expect(err).To(BeNil())
			Expect(sharingRequests).To(HaveLen(1))
			sharingRequestID := sharingRequests[0].SharingRequestID
			err = group.ApproveSharingRequest(rmng_context2, sharingRequestID)
			Expect(err).To(BeNil())

			CallAssumeRoleHandler(ctx, testUser2.GetID())
			policy := *stsMock.GetLastAssumeRoleInput().Policy
			expectedPairs := []ActionResourcePair{
				{
					Action: "iot:Publish",
					Resource: []string{
						topicPrefix + "topic/rainmaker*nodes/*/user/params-" + group3.GroupID + "*/*",
						topicPrefix + "topic/rainmaker/nodes/groups/" + group3.GroupID + "/*control",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + group3.GroupID + "*/*",
						topicPrefix + "topic/rainmaker*nodes/*/user/params-" + testGroup.GroupID + "*" + subGroup.SubGroupID + "*/*",
						topicPrefix + "topic/rainmaker/nodes/groups/" + testGroup.GroupID + "/subgroups/" + subGroup.SubGroupID + "/control",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + testGroup.GroupID + "*" + subGroup.SubGroupID + "*/*",
					},
				},
				{
					Action: "iot:Receive",
					Resource: []string{
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + group3.GroupID + "*/*",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + testGroup.GroupID + "*" + subGroup.SubGroupID + "*/*",
					},
				},
				{
					Action: "iot:Subscribe",
					Resource: []string{
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + group3.GroupID + "*/*",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + testGroup.GroupID + "*" + subGroup.SubGroupID + "*/*",
					},
				},
			}

			for _, pair := range expectedPairs {
				resources := GetResourceForAction(policy, pair.Action)
				Expect(resources).To(ConsistOf(pair.Resource), "For action: "+pair.Action)
			}
		})

		It("should return an error for invalid request body", func() {
			request := events.APIGatewayProxyRequest{
				Body: "invalid json",
				RequestContext: events.APIGatewayProxyRequestContext{
					Identity: events.APIGatewayRequestIdentity{
						CognitoIdentityID:             testUser.GetID(),
						CognitoAuthenticationProvider: oidcProvider(testUser.GetID()),
					},
				},
			}

			response, err := handleRequest(ctx, request)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(400))
			Expect(response.Body).To(ContainSubstring("Invalid request body"))
		})

		It("should return a generic 500 without the STS error text when AssumeRole fails", func() {
			stsMock.AssumeRoleError = errors.New("AccessDenied: sts internal detail")
			DeferCleanup(func() { stsMock.AssumeRoleError = nil })

			response := callRaw(ctx, testUser.GetID(), Request{})
			Expect(response.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(response.Body).To(ContainSubstring("Internal Server Error"))
			Expect(response.Body).ToNot(ContainSubstring("sts internal detail"))
		})

		It("should return 500 when IOT_USER_ROLE_ARN is not set", func() {
			os.Unsetenv("IOT_USER_ROLE_ARN")
			response := callRaw(ctx, testUser.GetID(), Request{})
			Expect(response.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(response.Body).To(ContainSubstring("Internal Server Error"))
		})

		It("should not grant the whole group for a subentity row with no shared subgroups", func() {
			putEmptySubEntityGrant(ctx, testUser.GetID(), "orphan-group")

			response := callRaw(ctx, testUser.GetID(), Request{})
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			policy := *stsMock.GetLastAssumeRoleInput().Policy
			Expect(policy).To(ContainSubstring(testGroup.GroupID))
			Expect(policy).ToNot(ContainSubstring("orphan-group"))
		})

		It("should return 409 when the only grant is a subentity row with no shared subgroups", func() {
			putEmptySubEntityGrant(ctx, testUser2.GetID(), testGroup.GroupID)

			response := callRaw(ctx, testUser2.GetID(), Request{})
			Expect(response.StatusCode).To(Equal(http.StatusConflict))
			Expect(response.Body).To(ContainSubstring("User has no groups"))
		})

		DescribeTable("should return 401 when the caller cannot be resolved",
			func(pathParams map[string]string) {
				response := callRawWithProvider(ctx, "", "", Request{}, pathParams)
				Expect(response.StatusCode).To(Equal(http.StatusUnauthorized))
				Expect(stsMock.GetLastAssumeRoleInput()).To(BeNil())
			},
			Entry("on the unscoped route", nil),
			Entry("on a group-scoped route", map[string]string{"groupId": "any-group"}),
		)

		It("should forward request tags to STS AssumeRole", func() {
			response := callRaw(ctx, testUser.GetID(), Request{
				Tags: map[string]string{"clientType": "mobile", "appVersion": "1.2.3"},
			})
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			input := stsMock.GetLastAssumeRoleInput()
			tagMap := make(map[string]string, len(input.Tags))
			for _, t := range input.Tags {
				tagMap[*t.Key] = *t.Value
			}
			Expect(tagMap).To(HaveKeyWithValue("clientType", "mobile"))
			Expect(tagMap).To(HaveKeyWithValue("appVersion", "1.2.3"))
		})
	})

	Describe("Services mode (per-node, path-routed)", func() {
		const nodeID = "node-abc"

		BeforeEach(func() {
			putNodeInGroup(ctx, testGroup.GroupID, nodeID)
			GinkgoT().Setenv("FILES_BUCKET_NAME", "esp-rm-files-123456789012-us-east-1")
		})

		It("should emit only S3 statements scoped to node when services=[s3]", func() {
			response := CallAssumeRoleHandlerWithServices(ctx, testUser.GetID(), testGroup.GroupID, nodeID, []string{"s3"})
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			policy := *stsMock.GetLastAssumeRoleInput().Policy

			Expect(GetResourceForAction(policy, "s3:ListBucket")).To(ConsistOf("arn:aws:s3:::esp-rm-files-123456789012-us-east-1"))
			Expect(GetResourceForAction(policy, "s3:GetObject")).To(ConsistOf("arn:aws:s3:::esp-rm-files-123456789012-us-east-1/node-data/" + nodeID + "/*"))
			Expect(GetResourceForAction(policy, "s3:DeleteObject")).To(ConsistOf("arn:aws:s3:::esp-rm-files-123456789012-us-east-1/node-data/" + nodeID + "/*"))

			// No IoT/Cognito statements
			Expect(GetResourceForAction(policy, "iot:Publish")).To(BeEmpty())
			Expect(GetResourceForAction(policy, "iot:Subscribe")).To(BeEmpty())
			Expect(GetResourceForAction(policy, "iot:Connect")).To(BeEmpty())
			Expect(GetResourceForAction(policy, "cognito-identity:GetCredentialsForIdentity")).To(BeEmpty())
		})

		It("should emit only KVS statements scoped to node when services=[kvs]", func() {
			response := CallAssumeRoleHandlerWithServices(ctx, testUser.GetID(), testGroup.GroupID, nodeID, []string{"kvs"})
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			policy := *stsMock.GetLastAssumeRoleInput().Policy
			expectedArn := "arn:aws:kinesisvideo:us-east-1:00112233445566778899:channel/rmng-v1-" + nodeID + "/*"

			Expect(GetResourceForAction(policy, "kinesisvideo:ConnectAsViewer")).To(ConsistOf(expectedArn))
			Expect(GetResourceForAction(policy, "kinesisvideo:GetSignalingChannelEndpoint")).To(ConsistOf(expectedArn))
			Expect(GetResourceForAction(policy, "kinesisvideo:DescribeSignalingChannel")).To(ConsistOf(expectedArn))
			Expect(GetResourceForAction(policy, "kinesisvideo:GetIceServerConfig")).To(ConsistOf(expectedArn))

			Expect(GetResourceForAction(policy, "s3:GetObject")).To(BeEmpty())
			Expect(GetResourceForAction(policy, "iot:Publish")).To(BeEmpty())
		})

		It("should emit both S3 and KVS statements when services=[s3,kvs]", func() {
			response := CallAssumeRoleHandlerWithServices(ctx, testUser.GetID(), testGroup.GroupID, nodeID, []string{"s3", "kvs"})
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			policy := *stsMock.GetLastAssumeRoleInput().Policy
			Expect(GetResourceForAction(policy, "s3:GetObject")).To(ConsistOf("arn:aws:s3:::esp-rm-files-123456789012-us-east-1/node-data/" + nodeID + "/*"))
			Expect(GetResourceForAction(policy, "kinesisvideo:ConnectAsViewer")).To(ConsistOf("arn:aws:kinesisvideo:us-east-1:00112233445566778899:channel/rmng-v1-" + nodeID + "/*"))
		})

		It("should use O(1) DB access (point lookups only)", func() {
			dbMock := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
			dbMock.ProfileReset()

			response := CallAssumeRoleHandlerWithServices(ctx, testUser.GetID(), testGroup.GroupID, nodeID, []string{"s3"})
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			p := dbMock.ProfileGet()
			readCount, writeCount := p.TotalCounts()
			// 1 GetItem on group_device_mapping + 1 Query on user_group_mapping (point key)
			// + 1 for the OIDC caller ResolveESPUserByID lookup.
			Expect(readCount).To(Equal(3))
			Expect(writeCount).To(Equal(0))
		})

		It("should return 400 when body has services but path params are absent", func() {
			response := callRaw(ctx, testUser.GetID(), Request{Services: []string{"s3"}})
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("services requires"))
		})

		It("should return 400 when services is empty on the per-node route", func() {
			response := callRawWithPath(ctx, testUser.GetID(), Request{}, map[string]string{
				"groupId": testGroup.GroupID,
				"nodeId":  nodeID,
			})
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("services is required"))
		})

		It("should return 400 when services contains an unsupported value", func() {
			response := callRawWithPath(ctx, testUser.GetID(), Request{Services: []string{"mqtt"}}, map[string]string{
				"groupId": testGroup.GroupID,
				"nodeId":  nodeID,
			})
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("unsupported service"))
		})

		It("should return 403 when user has no access to the group", func() {
			response := CallAssumeRoleHandlerWithServices(ctx, testUser2.GetID(), testGroup.GroupID, nodeID, []string{"s3"})
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
			Expect(response.Body).To(ContainSubstring("does not have access"))
		})

		It("should return 403 when node does not belong to the supplied group", func() {
			otherGroup, err := group.CreateGroupForUserWithOptions(rmng_context, "Other", nil)
			Expect(err).To(BeNil())
			response := CallAssumeRoleHandlerWithServices(ctx, testUser.GetID(), otherGroup.GroupID, nodeID, []string{"s3"})
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
			Expect(response.Body).To(ContainSubstring("User does not have access to this node"))
		})

		It("should return 403 when user has subgroup access but node belongs to a sibling subgroup", func() {
			subA, err := group.CreateSubGroup(rmng_context, testGroup.GroupID, "SubA", nil)
			Expect(err).To(BeNil())
			subB, err := group.CreateSubGroup(rmng_context, testGroup.GroupID, "SubB", nil)
			Expect(err).To(BeNil())

			putNodeInGroup(ctx, testGroup.GroupID, nodeID, subB.SubGroupID)

			_, err = group.ShareSubGroupWithTarget(rmng_context, testGroup.GroupID, subA.SubGroupID, group.ShareTarget{UserID: testUser2.GetID()}, auth.UserInfo{})
			Expect(err).To(BeNil())
			sharingRequests, err := group.GetMySharingRequests(rmng_context2)
			Expect(err).To(BeNil())
			err = group.ApproveSharingRequest(rmng_context2, sharingRequests[0].SharingRequestID)
			Expect(err).To(BeNil())

			response := CallAssumeRoleHandlerWithServices(ctx, testUser2.GetID(), testGroup.GroupID, nodeID, []string{"kvs"})
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
			Expect(response.Body).To(ContainSubstring("User does not have access to this node"))
		})

		It("should allow user access via a shared subgroup that the node belongs to", func() {
			subGroup, err := group.CreateSubGroup(rmng_context, testGroup.GroupID, "Sub", nil)
			Expect(err).To(BeNil())

			putNodeInGroup(ctx, testGroup.GroupID, nodeID, subGroup.SubGroupID)

			_, err = group.ShareSubGroupWithTarget(rmng_context, testGroup.GroupID, subGroup.SubGroupID, group.ShareTarget{UserID: testUser2.GetID()}, auth.UserInfo{})
			Expect(err).To(BeNil())
			sharingRequests, err := group.GetMySharingRequests(rmng_context2)
			Expect(err).To(BeNil())
			err = group.ApproveSharingRequest(rmng_context2, sharingRequests[0].SharingRequestID)
			Expect(err).To(BeNil())

			response := CallAssumeRoleHandlerWithServices(ctx, testUser2.GetID(), testGroup.GroupID, nodeID, []string{"kvs"})
			Expect(response.StatusCode).To(Equal(http.StatusOK))
		})

		It("should let the primary user write and read back only a Sidewalk node's params shadow in this group", func() {
			setRowTransport(ctx, testGroup.GroupID, nodeID, "sidewalk")
			response := CallAssumeRoleHandlerWithServices(ctx, testUser.GetID(), testGroup.GroupID, nodeID, []string{"params"})
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			policy := *stsMock.GetLastAssumeRoleInput().Policy
			iotARN := "arn:aws:iot:us-east-1:00112233445566778899:"
			shadow := "$aws/things/" + nodeID + "/shadow/name/params-" + testGroup.GroupID + "*"
			Expect(GetResourceForAction(policy, "iot:Publish")).To(ConsistOf(iotARN+"topic/"+shadow+"/update", iotARN+"topic/"+shadow+"/get"))
			Expect(GetResourceForAction(policy, "iot:Subscribe")).To(ConsistOf(iotARN + "*/" + shadow + "/*"))
			Expect(GetResourceForAction(policy, "iot:Receive")).To(ConsistOf(iotARN + "*/" + shadow + "/*"))
			Expect(GetResourceForAction(policy, "iot:Connect")).To(ConsistOf(iotARN + "client/user:test-user@example.com:*"))
			Expect(GetResourceForAction(policy, "s3:GetObject")).To(BeEmpty())
		})

		It("should refuse params for a node that reports its own params", func() {
			setRowTransport(ctx, testGroup.GroupID, nodeID, "mqtt")
			response := CallAssumeRoleHandlerWithServices(ctx, testUser.GetID(), testGroup.GroupID, nodeID, []string{"params"})
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
			Expect(response.Body).To(ContainSubstring("This node reports its own params"))
		})

		It("should refuse params to a member with only a shared subgroup", func() {
			subGroup, err := group.CreateSubGroup(rmng_context, testGroup.GroupID, "Sub", nil)
			Expect(err).To(BeNil())
			putNodeInGroup(ctx, testGroup.GroupID, nodeID, subGroup.SubGroupID)
			setRowTransport(ctx, testGroup.GroupID, nodeID, "sidewalk")
			_, err = group.ShareSubGroupWithTarget(rmng_context, testGroup.GroupID, subGroup.SubGroupID, group.ShareTarget{UserID: testUser2.GetID()}, auth.UserInfo{})
			Expect(err).To(BeNil())
			sharingRequests, err := group.GetMySharingRequests(rmng_context2)
			Expect(err).To(BeNil())
			Expect(group.ApproveSharingRequest(rmng_context2, sharingRequests[0].SharingRequestID)).To(Succeed())

			response := CallAssumeRoleHandlerWithServices(ctx, testUser2.GetID(), testGroup.GroupID, nodeID, []string{"params"})
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
			Expect(response.Body).To(ContainSubstring("Only the group's primary user can write a node's params"))
		})

		It("should refuse params to a secondary user of the whole group", func() {
			setRowTransport(ctx, testGroup.GroupID, nodeID, "sidewalk")
			_, err := group.ShareGroupWithTarget(rmng_context, testGroup.GroupID, group.ShareTarget{UserID: testUser2.GetID()}, utils.GroupSecondaryAccess, auth.UserInfo{})
			Expect(err).To(BeNil())
			sharingRequests, err := group.GetMySharingRequests(rmng_context2)
			Expect(err).To(BeNil())
			Expect(group.ApproveSharingRequest(rmng_context2, sharingRequests[0].SharingRequestID)).To(Succeed())

			response := CallAssumeRoleHandlerWithServices(ctx, testUser2.GetID(), testGroup.GroupID, nodeID, []string{"params"})
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
			Expect(response.Body).To(ContainSubstring("Only the group's primary user can write a node's params"))
		})

		It("should refuse params for a node in another group", func() {
			response := CallAssumeRoleHandlerWithServices(ctx, testUser.GetID(), testGroup.GroupID, "other-node", []string{"params"})
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
			Expect(response.Body).To(ContainSubstring("User does not have access to this node"))
		})

		It("should omit S3 statements when FILES_BUCKET_NAME is unset", func() {
			os.Unsetenv("FILES_BUCKET_NAME")
			response := CallAssumeRoleHandlerWithServices(ctx, testUser.GetID(), testGroup.GroupID, nodeID, []string{"s3"})
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			policy := *stsMock.GetLastAssumeRoleInput().Policy
			Expect(GetResourceForAction(policy, "s3:ListBucket")).To(BeEmpty())
			Expect(GetResourceForAction(policy, "s3:GetObject")).To(BeEmpty())
		})
	})

	// Open to regular users so a client with many groups can stay inside the STS budget one group at a time, without ever widening its own grant.
	Describe("Group-scoped routes for regular users", func() {
		// shareSubGroupWithUser2 shares subGroupID of testGroup with testUser2 and approves it.
		shareSubGroupWithUser2 := func(subGroupID string) {
			_, err := group.ShareSubGroupWithTarget(rmng_context, testGroup.GroupID, subGroupID, group.ShareTarget{UserID: testUser2.GetID()}, auth.UserInfo{})
			Expect(err).To(BeNil())
			sharingRequests, err := group.GetMySharingRequests(rmng_context2)
			Expect(err).To(BeNil())
			idx := slices.IndexFunc(sharingRequests, func(r *sharing_request_db.SharingRequestEntry) bool { return r.SubEntityID == subGroupID })
			Expect(idx).To(BeNumerically(">=", 0))
			Expect(group.ApproveSharingRequest(rmng_context2, sharingRequests[idx].SharingRequestID)).To(BeNil())
		}

		It("should scope the policy to the requested group for a full-access member", func() {
			response := CallAssumeRoleHandlerWithGroup(ctx, testUser.GetID(), testGroup.GroupID, "")
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			policy := *stsMock.GetLastAssumeRoleInput().Policy
			expectedPairs := []ActionResourcePair{
				{
					Action: "iot:Publish",
					Resource: []string{
						topicPrefix + "topic/rainmaker*nodes/*/user/params-" + testGroup.GroupID + "*/*",
						topicPrefix + "topic/rainmaker/nodes/groups/" + testGroup.GroupID + "/*control",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + testGroup.GroupID + "*/*",
					},
				},
				{
					Action: "iot:Connect",
					Resource: []string{
						topicPrefix + "client/user:test-user@example.com:*",
					},
				},
			}
			for _, pair := range expectedPairs {
				Expect(GetResourceForAction(policy, pair.Action)).To(Equal(pair.Resource), "For action: "+pair.Action)
			}
		})

		It("should encode only the requested group when the caller has several", func() {
			otherGroup, err := group.CreateGroupForUserWithOptions(rmng_context, "Other Group", nil)
			Expect(err).To(BeNil())

			response := CallAssumeRoleHandlerWithGroup(ctx, testUser.GetID(), testGroup.GroupID, "")
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			policy := *stsMock.GetLastAssumeRoleInput().Policy
			Expect(policy).ToNot(ContainSubstring(otherGroup.GroupID))
			Expect(len(policy)).To(BeNumerically("<=", maxSessionPolicyChars))
		})

		It("should keep the policy inside the STS budget past the unscoped ceiling", func() {
			for i := 0; i <= supportedGroupsPerSession; i++ {
				extra, err := group.CreateGroupForUserWithOptions(rmng_context, fmt.Sprintf("Scoped Group %d", i), nil)
				Expect(err).To(BeNil())
				Expect(extra).ToNot(BeNil())
			}

			// The unscoped route can no longer serve this caller at all.
			unscoped := callRaw(ctx, testUser.GetID(), Request{})
			Expect(unscoped.StatusCode).To(Equal(http.StatusInternalServerError))

			response := CallAssumeRoleHandlerWithGroup(ctx, testUser.GetID(), testGroup.GroupID, "")
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(len(*stsMock.GetLastAssumeRoleInput().Policy)).To(BeNumerically("<=", maxSessionPolicyChars))
		})

		It("should scope the policy to one subgroup for a full-access member", func() {
			subGroup, err := group.CreateSubGroup(rmng_context, testGroup.GroupID, "Sub", nil)
			Expect(err).To(BeNil())

			response := CallAssumeRoleHandlerWithGroup(ctx, testUser.GetID(), testGroup.GroupID, subGroup.SubGroupID)
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			policy := *stsMock.GetLastAssumeRoleInput().Policy
			Expect(GetResourceForAction(policy, "iot:Publish")).To(Equal([]string{
				topicPrefix + "topic/rainmaker*nodes/*/user/params-" + testGroup.GroupID + "*" + subGroup.SubGroupID + "*/*",
				topicPrefix + "topic/rainmaker/nodes/groups/" + testGroup.GroupID + "/subgroups/" + subGroup.SubGroupID + "/control",
				topicPrefix + "*/$aws/things/*/shadow/name/params-" + testGroup.GroupID + "*" + subGroup.SubGroupID + "*/*",
			}))
		})

		It("should give a subentity member only its shared subgroups, not the group wildcards", func() {
			subA, err := group.CreateSubGroup(rmng_context, testGroup.GroupID, "SubA", nil)
			Expect(err).To(BeNil())
			_, err = group.CreateSubGroup(rmng_context, testGroup.GroupID, "SubB", nil)
			Expect(err).To(BeNil())
			shareSubGroupWithUser2(subA.SubGroupID)

			response := CallAssumeRoleHandlerWithGroup(ctx, testUser2.GetID(), testGroup.GroupID, "")
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			policy := *stsMock.GetLastAssumeRoleInput().Policy
			Expect(GetResourceForAction(policy, "iot:Publish")).To(Equal([]string{
				topicPrefix + "topic/rainmaker*nodes/*/user/params-" + testGroup.GroupID + "*" + subA.SubGroupID + "*/*",
				topicPrefix + "topic/rainmaker/nodes/groups/" + testGroup.GroupID + "/subgroups/" + subA.SubGroupID + "/control",
				topicPrefix + "*/$aws/things/*/shadow/name/params-" + testGroup.GroupID + "*" + subA.SubGroupID + "*/*",
			}))
			Expect(policy).ToNot(ContainSubstring("*control"))
		})

		It("should point a subentity member with too many shared subgroups at the per-subgroup route", func() {
			var subGroupIDs []string
			for i := 0; i < 12; i++ {
				sub, err := group.CreateSubGroup(rmng_context, testGroup.GroupID, fmt.Sprintf("Shared %d", i), nil)
				Expect(err).To(BeNil())
				shareSubGroupWithUser2(sub.SubGroupID)
				subGroupIDs = append(subGroupIDs, sub.SubGroupID)
			}

			response := CallAssumeRoleHandlerWithGroup(ctx, testUser2.GetID(), testGroup.GroupID, "")
			Expect(response.StatusCode).To(Equal(http.StatusUnprocessableEntity))
			Expect(response.Body).To(ContainSubstring("request per subgroup"))

			perSubgroup := CallAssumeRoleHandlerWithGroup(ctx, testUser2.GetID(), testGroup.GroupID, subGroupIDs[0])
			Expect(perSubgroup.StatusCode).To(Equal(http.StatusOK))
		})

		It("should let a subentity member scope down to its own shared subgroup", func() {
			subA, err := group.CreateSubGroup(rmng_context, testGroup.GroupID, "SubA", nil)
			Expect(err).To(BeNil())
			shareSubGroupWithUser2(subA.SubGroupID)

			response := CallAssumeRoleHandlerWithGroup(ctx, testUser2.GetID(), testGroup.GroupID, subA.SubGroupID)
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			policy := *stsMock.GetLastAssumeRoleInput().Policy
			Expect(GetResourceForAction(policy, "iot:Publish")).To(Equal([]string{
				topicPrefix + "topic/rainmaker*nodes/*/user/params-" + testGroup.GroupID + "*" + subA.SubGroupID + "*/*",
				topicPrefix + "topic/rainmaker/nodes/groups/" + testGroup.GroupID + "/subgroups/" + subA.SubGroupID + "/control",
				topicPrefix + "*/$aws/things/*/shadow/name/params-" + testGroup.GroupID + "*" + subA.SubGroupID + "*/*",
			}))
		})

		It("should return forbidden when a subentity member asks for a sibling subgroup", func() {
			subA, err := group.CreateSubGroup(rmng_context, testGroup.GroupID, "SubA", nil)
			Expect(err).To(BeNil())
			subB, err := group.CreateSubGroup(rmng_context, testGroup.GroupID, "SubB", nil)
			Expect(err).To(BeNil())
			shareSubGroupWithUser2(subA.SubGroupID)

			response := CallAssumeRoleHandlerWithGroup(ctx, testUser2.GetID(), testGroup.GroupID, subB.SubGroupID)
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
			Expect(response.Body).To(ContainSubstring("User does not have access to this subgroup"))
		})

		It("should return forbidden when the caller has no access to the group", func() {
			response := CallAssumeRoleHandlerWithGroup(ctx, testUser2.GetID(), testGroup.GroupID, "")
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
			Expect(response.Body).To(ContainSubstring("User does not have access to this group"))
		})

		It("should return forbidden for a non-existent group", func() {
			response := CallAssumeRoleHandlerWithGroup(ctx, testUser.GetID(), "nonexistent-group", "")
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
			Expect(response.Body).To(ContainSubstring("User does not have access to this group"))
		})

		It("should return bad request when a full-access member asks for a non-existent subgroup", func() {
			response := CallAssumeRoleHandlerWithGroup(ctx, testUser.GetID(), testGroup.GroupID, "nonexistent-subgroup")
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("Subgroup not found"))
		})
	})

	Describe("Admin handleRequest", func() {
		var (
			adminUser     *user.User
			adminContext  *rmngctx.RmngContext
			adminGroup    *group.Group
			adminSubgroup *group.SubGroup
		)

		BeforeEach(func() {
			adminUser, adminContext = test_utils.SetupTestAdminUser(ctx, "admin-user-id", "admin-user@example.com")

			var err error
			adminGroup, err = group.CreateGroupForUserWithOptions(adminContext, "Admin Test Group", nil)
			Expect(err).To(BeNil())
			Expect(adminGroup).ToNot(BeNil())

			adminSubgroup, err = group.CreateSubGroup(adminContext, adminGroup.GroupID, "Admin Test SubGroup", nil)
			Expect(err).To(BeNil())
			Expect(adminSubgroup).ToNot(BeNil())
		})

		It("should set correct policy when admin requests specific group access", func() {
			response := CallAssumeRoleHandlerWithGroupAsAdmin(ctx, adminUser.GetID(), adminGroup.GroupID, "")
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			policy := *stsMock.GetLastAssumeRoleInput().Policy

			expectedPairs := []ActionResourcePair{
				{
					Action: "iot:Publish",
					Resource: []string{
						topicPrefix + "topic/rainmaker*nodes/*/user/params-" + adminGroup.GroupID + "*/*",
						topicPrefix + "topic/rainmaker/nodes/groups/" + adminGroup.GroupID + "/*control",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + adminGroup.GroupID + "*/*",
					},
				},
				{
					Action: "iot:Subscribe",
					Resource: []string{
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + adminGroup.GroupID + "*/*",
					},
				},
			}

			for _, pair := range expectedPairs {
				resources := GetResourceForAction(policy, pair.Action)
				Expect(resources).To(ConsistOf(pair.Resource), "For action: "+pair.Action)
			}
		})

		It("should set correct policy when admin requests specific subgroup access", func() {
			response := CallAssumeRoleHandlerWithGroupAsAdmin(ctx, adminUser.GetID(), adminGroup.GroupID, adminSubgroup.SubGroupID)
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			policy := *stsMock.GetLastAssumeRoleInput().Policy

			expectedPairs := []ActionResourcePair{
				{
					Action: "iot:Publish",
					Resource: []string{
						topicPrefix + "topic/rainmaker*nodes/*/user/params-" + adminGroup.GroupID + "*" + adminSubgroup.SubGroupID + "*/*",
						topicPrefix + "topic/rainmaker/nodes/groups/" + adminGroup.GroupID + "/subgroups/" + adminSubgroup.SubGroupID + "/control",
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + adminGroup.GroupID + "*" + adminSubgroup.SubGroupID + "*/*",
					},
				},
				{
					Action: "iot:Subscribe",
					Resource: []string{
						topicPrefix + "*/$aws/things/*/shadow/name/params-" + adminGroup.GroupID + "*" + adminSubgroup.SubGroupID + "*/*",
					},
				},
			}

			for _, pair := range expectedPairs {
				resources := GetResourceForAction(policy, pair.Action)
				Expect(resources).To(ConsistOf(pair.Resource), "For action: "+pair.Action)
			}
		})

		It("should let an admin assume role for any node", func() {
			nodeID := "admin-target-node"
			putNodeInGroup(ctx, testGroup.GroupID, nodeID)

			GinkgoT().Setenv("FILES_BUCKET_NAME", "esp-rm-files-123456789012-us-east-1")

			response := CallAssumeRoleHandlerWithServicesAsAdmin(ctx, adminUser.GetID(), testGroup.GroupID, nodeID, []string{"s3"})
			Expect(response.StatusCode).To(Equal(http.StatusOK))
		})

		It("should return forbidden when a regular user requests a group it cannot access", func() {
			response := CallAssumeRoleHandlerWithGroup(ctx, testUser.GetID(), adminGroup.GroupID, "")

			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
			Expect(response.Body).To(ContainSubstring("User does not have access to this group"))
		})

		It("should return bad request when admin requests non-existent group", func() {
			response := CallAssumeRoleHandlerWithGroupAsAdmin(ctx, adminUser.GetID(), "nonexistent-group", "")

			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("Group not found"))
		})

		It("should return bad request when admin requests non-existent subgroup", func() {
			response := CallAssumeRoleHandlerWithGroupAsAdmin(ctx, adminUser.GetID(), adminGroup.GroupID, "nonexistent-subgroup")

			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("Subgroup not found"))
		})
	})

	// The session policy grows per accessible group. STS caps the AssumeRole
	// Policy parameter at 2048 chars and its API model does not declare that max,
	// so an overrun is only caught by STS at request time.
	Describe("Session policy size budget", func() {
		// groupsForUser gives the user full access to n groups total (testGroup
		// already counts as one) and returns the policy the handler would send.
		policyForGroupCount := func(n int) string {
			for i := 1; i < n; i++ {
				extra, err := group.CreateGroupForUserWithOptions(rmng_context, fmt.Sprintf("Budget Group %d", i), nil)
				Expect(err).To(BeNil())
				Expect(extra).ToNot(BeNil())
			}
			CallAssumeRoleHandler(ctx, testUser.GetID())
			return *stsMock.GetLastAssumeRoleInput().Policy
		}

		It("should stay within the STS limit at the supported group count", func() {
			policy := policyForGroupCount(supportedGroupsPerSession)

			Expect(len(policy)).To(BeNumerically("<=", maxSessionPolicyChars),
				fmt.Sprintf("policy for %d groups is %d chars; STS rejects anything over %d",
					supportedGroupsPerSession, len(policy), maxSessionPolicyChars))
		})

		It("should stay within the STS limit at the supported shared subgroup count", func() {
			for i := 0; i < supportedSharedSubgroupsPerSession; i++ {
				subGroup, err := group.CreateSubGroup(rmng_context, testGroup.GroupID, fmt.Sprintf("Budget Sub Group %d", i), nil)
				Expect(err).To(BeNil())
				_, err = group.ShareSubGroupWithTarget(rmng_context, testGroup.GroupID, subGroup.SubGroupID, group.ShareTarget{UserID: testUser2.GetID()}, auth.UserInfo{})
				Expect(err).To(BeNil())
			}
			sharingRequests, err := group.GetMySharingRequests(rmng_context2)
			Expect(err).To(BeNil())
			Expect(sharingRequests).To(HaveLen(supportedSharedSubgroupsPerSession))
			for _, sharingRequest := range sharingRequests {
				Expect(group.ApproveSharingRequest(rmng_context2, sharingRequest.SharingRequestID)).To(Succeed())
			}

			CallAssumeRoleHandler(ctx, testUser2.GetID())
			policy := *stsMock.GetLastAssumeRoleInput().Policy

			Expect(len(policy)).To(BeNumerically("<=", maxSessionPolicyChars),
				fmt.Sprintf("policy for %d shared subgroups is %d chars; STS rejects anything over %d",
					supportedSharedSubgroupsPerSession, len(policy), maxSessionPolicyChars))
		})

		It("should reject with a diagnosable error instead of letting STS fail opaquely", func() {
			for i := 1; i <= supportedGroupsPerSession; i++ {
				extra, err := group.CreateGroupForUserWithOptions(rmng_context, fmt.Sprintf("Overflow Group %d", i), nil)
				Expect(err).To(BeNil())
				Expect(extra).ToNot(BeNil())
			}

			response := callRaw(ctx, testUser.GetID(), Request{})

			Expect(response.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(response.Body).To(ContainSubstring("too many accessible groups"))
		})
	})

	Describe("User with no groups", func() {
		// Used to reach STS with an empty Resource list and fail as a 500 (GitHub #7).
		It("should return 409 without calling STS once the user has left their only group", func() {
			Expect(group.DeleteGroup(rmng_context, testGroup.GroupID)).To(Succeed())
			before := stsMock.GetLastAssumeRoleInput()

			response := callRaw(ctx, testUser.GetID(), Request{})

			Expect(response.StatusCode).To(Equal(http.StatusConflict))
			Expect(response.Body).To(ContainSubstring("User has no groups"))
			Expect(stsMock.GetLastAssumeRoleInput()).To(BeIdenticalTo(before))
		})
	})
})

// End users federate through the OIDC provider ("<issuer>:<sub>"); Cognito admins keep the "CognitoSignIn:<sub>" marker.
// extractCallerIdentity reads the shape to pick the resolver.
func oidcProvider(userID string) string    { return "https://issuer.example:" + userID }
func cognitoProvider(userID string) string { return ":CognitoSignIn:" + userID }

// callRaw invokes the handler against the default /v1/assumed-roles route (no path parameters) with the given body, as an OIDC end user.
func callRaw(ctx context.Context, userID string, body Request) events.APIGatewayProxyResponse {
	return callRawWithPath(ctx, userID, body, nil)
}

// callRawWithPath invokes the handler with explicit PathParameters as an OIDC end user. Used to simulate the per-node /v1/groups/{group_id}/nodes/{node_id}/assumed-roles route in tests.
func callRawWithPath(ctx context.Context, userID string, body Request, pathParams map[string]string) events.APIGatewayProxyResponse {
	return callRawWithProvider(ctx, userID, oidcProvider(userID), body, pathParams)
}

func callRawWithProvider(ctx context.Context, userID, provider string, body Request, pathParams map[string]string) events.APIGatewayProxyResponse {
	requestJSON, _ := json.Marshal(body)
	request := events.APIGatewayProxyRequest{
		Body:           string(requestJSON),
		PathParameters: pathParams,
		RequestContext: events.APIGatewayProxyRequestContext{
			Identity: events.APIGatewayRequestIdentity{
				CognitoIdentityID:             userID,
				CognitoAuthenticationProvider: provider,
			},
		},
	}
	response, err := handleRequest(ctx, request)
	Expect(err).To(BeNil())
	return response
}

func CallAssumeRoleHandler(ctx context.Context, userID string) events.APIGatewayProxyResponse {
	stsMock := awscommon.GetSTSClient().(*mock.STSMock)
	response := callRaw(ctx, userID, Request{})
	Expect(response.StatusCode).To(Equal(200))

	var responseBody Response
	json.Unmarshal([]byte(response.Body), &responseBody)
	Expect(responseBody.AccessKey).To(Equal("new-access-key"))
	Expect(responseBody.SecretKey).To(Equal("new-secret-key"))
	Expect(responseBody.SessionToken).To(Equal("new-session-token"))
	Expect(responseBody.Expiration).ToNot(BeNil())
	Expect(*responseBody.Expiration).To(BeNumerically(">", 0))
	Expect(*stsMock.GetLastAssumeRoleInput().RoleArn).To(Equal("arn:aws:iam::123456789012:role/IoTUserRole"))
	return response
}

func CallAssumeRoleHandlerWithServices(ctx context.Context, userID, groupID, nodeID string, services []string) events.APIGatewayProxyResponse {
	return callRawWithProvider(ctx, userID, oidcProvider(userID), Request{Services: services}, servicesPathParams(groupID, nodeID))
}

func CallAssumeRoleHandlerWithServicesAsAdmin(ctx context.Context, userID, groupID, nodeID string, services []string) events.APIGatewayProxyResponse {
	return callRawWithProvider(ctx, userID, cognitoProvider(userID), Request{Services: services}, servicesPathParams(groupID, nodeID))
}

func servicesPathParams(groupID, nodeID string) map[string]string {
	return map[string]string{"groupId": groupID, "nodeId": nodeID}
}

func CallAssumeRoleHandlerWithGroup(ctx context.Context, userID, groupID, subgroupID string) events.APIGatewayProxyResponse {
	return callRawWithProvider(ctx, userID, oidcProvider(userID), Request{}, groupPathParams(groupID, subgroupID))
}

func CallAssumeRoleHandlerWithGroupAsAdmin(ctx context.Context, userID, groupID, subgroupID string) events.APIGatewayProxyResponse {
	return callRawWithProvider(ctx, userID, cognitoProvider(userID), Request{}, groupPathParams(groupID, subgroupID))
}

func groupPathParams(groupID, subgroupID string) map[string]string {
	pathParams := map[string]string{"groupId": groupID}
	if subgroupID != "" {
		pathParams["subGroupId"] = subgroupID
	}
	return pathParams
}

// GetResourceForAction lists the resources the policy allows the action on.
func GetResourceForAction(policy string, action string) []string {
	return resourcesFor(policy, "Allow", action)
}

func resourcesFor(policy, effect, action string) []string {
	var policyDoc map[string]interface{}
	err := json.Unmarshal([]byte(policy), &policyDoc)
	if err != nil {
		return nil
	}

	statements, ok := policyDoc["Statement"].([]interface{})
	if !ok {
		return nil
	}

	var resources []string
	for _, stmt := range statements {
		statement, ok := stmt.(map[string]interface{})
		if !ok || statement["Effect"] != effect {
			continue
		}

		actions, ok := statement["Action"].([]interface{})
		if !ok {
			actionStr, ok := statement["Action"].(string)
			if !ok {
				continue
			}
			actions = []interface{}{actionStr}
		}

		for _, act := range actions {
			if act.(string) == action {
				resource, ok := statement["Resource"].([]interface{})
				if !ok {
					resourceStr, ok := statement["Resource"].(string)
					if !ok {
						continue
					}
					resources = append(resources, resourceStr)
				} else {
					for _, res := range resource {
						resources = append(resources, res.(string))
					}
				}
				break
			}
		}
	}

	return resources
}

var _ = AfterSuite(func() {
	if profile != nil {
		fmt.Fprintf(timingFile, "\n--- Assume Role ---\n")
		profile.Print(timingFile)
		fmt.Fprintf(timingFile, "-----------------------------\n\n")
	}
	timingFile.Close()
})
