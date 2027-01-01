// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/iot"
	"github.com/espressif/esp-rainmaker-neo/src/espuser/auth"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/assoc_request_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/automation_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/hooks"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/node_reset_handler"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/ids"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var (
	profile    *mock.Profile
	timingFile *os.File
)

func TestNode(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Node Suite")
}

var _ = BeforeSuite(func() {
	var err error
	timingFile, err = test_utils.CreateCommonSummaryFile("user_node_association.txt")
	Expect(err).NotTo(HaveOccurred(), "Failed to create timing summary file")
})

func AssertRequestIdNotInDB(requestID string) {
	dbMock := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)

	found := false
	dbMock.ForEachRow(assoc_request_db.AssocRequestsTable, func(item map[string]types.AttributeValue) error {
		if item["request_id"].(*types.AttributeValueMemberS).Value == requestID {
			found = true
		}
		return nil
	})
	Expect(found).To(BeFalse(), "Request ID should not be in the database")
}

// failingAssocGet fails every read of the assoc-requests table, as a throttled table would; other tables pass through so the caller's user still loads.
type failingAssocGet struct {
	*mock.DynamoDBMock
}

func (f failingAssocGet) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if aws.ToString(in.TableName) == assoc_request_db.AssocRequestsTable {
		return nil, &types.ProvisionedThroughputExceededException{Message: aws.String("throttled")}
	}
	return f.DynamoDBMock.GetItem(ctx, in, opts...)
}

func AddNodeToGroup(ctx *rmngctx.RmngContext, groupID, nodeID string) {
	_, err := group.AddNode(ctx, groupID, nodeID, group_node_db.MQTTNode)
	Expect(err).To(BeNil())
}

var _ = Describe("Associate Main", func() {
	var (
		ctx                      context.Context
		rmng_context             *rmngctx.RmngContext
		request                  events.APIGatewayProxyRequest
		dbMock                   *mock.DynamoDBMock
		userID                   string
		nodeID                   string
		nodeCert                 string
		rsaNodeID                string
		rsaNodeCert              string
		requestID                string
		challenge                string
		challengeResponse        string
		rsaChallenge             string
		rsaChallengeResponse     string
		invalidChallengeResponse string
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		dbMock = awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)

		userID = "test-user-id"
		ctx = context.Background()

		// Set up user using helper function
		newUser, _ := test_utils.SetupTestUser(ctx, userID, "test-user@example.com")
		rmng_context = rmngctx.NewRmngContext(newUser)

		nodeID = "MpRByu2UUq3n2h82iYmzio"
		nodeCert = "-----BEGIN CERTIFICATE-----\nMIIB7DCCAZKgAwIBAgIRAMagrcNPGqRhGmmQSsmwi6AwCgYIKoZIzj0EAwIwKzET\nMBEGA1UEAwwKRVNQIE1hdHRlcjEUMBIGCisGAQQBgqJ8AgEMBDEzMUIwHhcNMjQw\nODI5MDkzODQ5WhcNMjgwODI5MDkzODQ5WjBNMR8wHQYDVQQDDBZNcFJCeXUyVVVx\nM24yaDgyaVltemlvMRQwEgYKKwYBBAGConwCAQwEMTMxQjEUMBIGCisGAQQBgqJ8\nAgIMBDAwMDIwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAARa3t4+jZ1Z+M6cHg9V\nOUuVwZlklPb9aj76YE1ASvLSyQMrcQjuPKVdydEll+7m6w9iyouHUaMX8TA3jS0n\ngjUHo3UwczAOBgNVHQ8BAf8EBAMCB4AwEwYDVR0lBAwwCgYIKwYBBQUHAwIwDAYD\nVR0TAQH/BAIwADAdBgNVHQ4EFgQUWots8I8v2QgCWz8N+G+iGEiYByEwHwYDVR0j\nBBgwFoAUHB8LytM7DN3gXC1lg4gp0ZrD3lIwCgYIKoZIzj0EAwIDSAAwRQIhALgI\nP5qFd9fFGWvuEVswYdQpCxuDcGMPz6WztMskg6dDAiBk+qIX0dgoT3DvbR0lpnOo\nhlKcZjU3+YwEDU62cYl77g==\n-----END CERTIFICATE-----\n-----BEGIN CERTIFICATE-----\nMIIBvDCCAWOgAwIBAgIIC6S3aD9evm4wCgYIKoZIzj0EAwIwNDEcMBoGA1UEAwwT\nRVNQIE1hdHRlciBQQUEgdGVzdDEUMBIGCisGAQQBgqJ8AgEMBDEzMUIwIBcNMjMw\nMzEwMDAwMDAwWhgPOTk5OTEyMzEyMzU5NTlaMCsxEzARBgNVBAMMCkVTUCBNYXR0\nZXIxFDASBgorBgEEAYKifAIBDAQxMzFCMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcD\nQgAEHQvGtYuLFltNTmaIaZu1VF4EmMX6ZOTzpyOd71iAARz8hkmo4zYf9AFqJoBj\n/i0thZmJ7ZQitfi7H5cc4+B1CaNmMGQwEgYDVR0TAQH/BAgwBgEB/wIBADAOBgNV\nHQ8BAf8EBAMCAQYwHQYDVR0OBBYEFBwfC8rTOwzd4FwtZYOIKdGaw95SMB8GA1Ud\nIwQYMBaAFBBXiQ7CHOd7WlZhCcoLOeraCCdxMAoGCCqGSM49BAMCA0cAMEQCIC+x\nNht5SJsdcnsCgnBOXYBqloa5zyQnRHp+3zjKGWsYAiAqipiFgrSd6348eB9vM+FQ\nojjYWhZ1AJuT2zZBXFP6Zg==\n-----END CERTIFICATE-----"
		//		nodeKey = "-----BEGIN PRIVATE KEY-----\nMIGHAgEAMBMGByqGSM49AgEGCCqGSM49AwEHBG0wawIBAQQgNhpw7AiaetiMC9tL\nzROOBWhFmpL3KRiiqp+KvkmY4PKhRANCAARa3t4+jZ1Z+M6cHg9VOUuVwZlklPb9\naj76YE1ASvLSyQMrcQjuPKVdydEll+7m6w9iyouHUaMX8TA3jS0ngjUH\n-----END PRIVATE KEY-----"
		requestID = "test-request-id"
		challenge = "260D98A96121B1D7"
		challengeResponse = "304402207fecf8134627860300b0616f96b15edef4a9b303464f5ab5a0217dd4c417aac10220188e088873f74167ca8d3de3c0a23726bb7a6589a30d080e9065289af2844ddc"
		invalidChallengeResponse = "304402207fecf8134627860300b0616f96b15edef4a9b303464f5ab5a0217dd4c417aac10220188e088873f74167ca8d3de3c0a23726bb7a6589a30d080e9065289af2844ddd"
		rmng_context.SetAllow(utils.NodeAll, nodeID)
		rmng_context.SetAllow(utils.NodeAll, rsaNodeID)

		rsaNodeID = "SLwbTfgdAYHCVURNEiyxK2"
		rsaNodeCert = "-----BEGIN CERTIFICATE-----\nMIIDRzCCAi+gAwIBAgIRAJy9bKTgKudhF7yjb/uUtU0wDQYJKoZIhvcNAQELBQAw\nVTELMAkGA1UEBhMCSU4xCzAJBgNVBAgTAk1IMQ0wCwYDVQQHEwRQdW5lMRIwEAYD\nVQQKEwlFc3ByZXNzaWYxFjAUBgNVBAMTDUVTUC1SYWluTWFrZXIwHhcNMjQwOTE2\nMDUwMjI4WhcNMjgwOTE2MDUwMjI4WjAhMR8wHQYDVQQDDBZTTHdiVGZnZEFZSENW\nVVJORWl5eEsyMIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAzWZ319X5\nLlXl3ProzbxXFod/CrLR3s3yEFQAbBxEBWbLsQfP6HSqRzuoJhjtl0J/zkEeOXWS\n9eZJq5oOq164FYncvTxNHdNo093TTcNvTxZKIU2B1Z18l2LLBSy8g0gv+72RDNYY\nofMoTRP6AFYAd4ZQJDnqOv+ovByb4jJ3BhXZRI2XzJoaCYYI4jk+qTIyb2lBXpRT\nDocgeAKi0YPEiaM7I9lsRrNRJR/xIr/zYyBj/T1zYJoJ7VBi7zcvzBLWHjJniZL0\nqB6grfBtvrpcR4bycdhmI1MFUH6eAVNf5PrpF0kBAIRqS3+GjSCKk1oemWzmVBPK\nL4iyvVc7656dxQIDAQABo0YwRDAOBgNVHQ8BAf8EBAMCB4AwEwYDVR0lBAwwCgYI\nKwYBBQUHAwIwHQYDVR0OBBYEFH8WDofCR7enPNtnn5Iofqkp17rJMA0GCSqGSIb3\nDQEBCwUAA4IBAQAKrISNCifhYwc2Ea9flW0uOYp7gRw5pjI2erJxhHKwc75+3uxS\neMqS35AePXcNuKPC+vYMKNq+UOjXMic6vsMVxoB4BLzpaMXp4BI+dhxJ+Za+P7E5\nBPjKIlP/SqJJ/rovvqj8wwHBgWtBFtQPqLqB5RtJOh0wu4Vx5roe52LnwgvKTV2v\nQv1n8mD6GSHOddriVSOT3MsobqXRCNealr27oqv1wc7xqYBifHbM+rM3HVvhCB2L\nSf36Ebz4O/oLw3l0gxv1bf2z0s0WmjIGUWB1hDT4/R8Bqc2MJwhKsxleNzE6Ecl2\nDoGgYTeqI8rRpriH258k5xS7GmCfLwE95WoD\n-----END CERTIFICATE-----\n-----BEGIN CERTIFICATE-----\nMIIDaDCCAlCgAwIBAgICBnUwDQYJKoZIhvcNAQELBQAwVTELMAkGA1UEBhMCSU4x\nCzAJBgNVBAgTAk1IMQ0wCwYDVQQHEwRQdW5lMRIwEAYDVQQKEwlFc3ByZXNzaWYx\nFjAUBgNVBAMTDUVTUC1SYWluTWFrZXIwHhcNMjAwNDI0MTMzNzIxWhcNMzAwNDI0\nMTMzNzIxWjBVMQswCQYDVQQGEwJJTjELMAkGA1UECBMCTUgxDTALBgNVBAcTBFB1\nbmUxEjAQBgNVBAoTCUVzcHJlc3NpZjEWMBQGA1UEAxMNRVNQLVJhaW5NYWtlcjCC\nASIwDQYJKoZIhvcNAQEBBQADggEPADCCAQoCggEBAKHTyRirDV1QURE4wjpIWQyW\nVu7Qwjxvu+MkdOmec8gurN9DIPEQJOoa/pyfpuc1BceahjWUPdOxMwknKLc9dYs4\nyx/XkEOxRcY0OvtJg9Y2eAGgkuqKh+Z8DdFyAy2+VX48BaZxW4zf/a7cvGsQpffu\npNddVDJbLbK+Io0MT+tzcF9WM5ea4Hny4qBDeXXG6Uru4tnTTf/tnUqmHrVp95QT\nf9dMw+/98mEfpcQd35D9VxPwjTmZupx82AE/vvnu1m3vd1HzN/GEkdmHcvaMsNFh\nV6ucm2JTR9ocY+kBIOou3uTZmrZx6v6svKesDT3+Bmi8ncv2A71swCSjts6gDHMC\nAwEAAaNCMEAwDgYDVR0PAQH/BAQDAgKEMB0GA1UdJQQWMBQGCCsGAQUFBwMCBggr\nBgEFBQcDATAPBgNVHRMBAf8EBTADAQH/MA0GCSqGSIb3DQEBCwUAA4IBAQBnTjaZ\nIzMcL6aetdimuvWOfqrd1/Rvs3+HxFoZhU4utcV4ibg1O8MKaKejHtW3rDi+GLue\nykXDlo8UQdOEifng7WoQrKuRDuaF1dsaF4a80PBy5P4QHA9hensvkWldTZ2UqFrx\nO3sjrB+5chf4CoPEwEZ/ouKsMwFdgpFA3a7XTskwmuXQivXD8PGHXhPjLaRgAyZs\nO4psvoFW6QVXU2MRbNo2tiokQ2eVgW2t1vUdl0kjx5KMJQEdfY7ZmBFb+XL6goMD\nMIyP0BJg/V3WjuGYY3aWlkaob3TbBlePQkzAMtZlBtOjQsiwGBafIeOZcm2rN3Xv\nzy4NdNX/isyg/1C4\n-----END CERTIFICATE-----"
		rsaChallenge = "tzRLYOpLMEllEdtJEiDWBCPYkOcrxLFwRxJWGQEiuqrpKLrYhNZkbCuUALOJRaoc"
		rsaChallengeResponse = "3069d8c257faa42f8d4f569487b35f36658c81db6b57feba6551608b5662d8889e2927e1d4699d39cfa8cc7af608ffe7d892b9b647828860989b53f2a5418633e63a204f30f3f5eea731f4bbf87522312ae371afb921a922b5bee54f7c054f83b6998779f53953268d5e392a604015cdedda068878de93db86e17c418f4dd2580ad1322176343359a28a6de8890e141a9b34e6c3dabdc048007b8b312ae76d79e983bb7c382cc25bf58634a368e3a8931474b8eadbbac80dc7e1504ad38ea22a3ed03a8279008f907aa3aa74bd3b488b085a1a889baedc88c065b50db0753e979d2847f45f55d333e2a00e0cc8c7a4dab5df06f4c6142488dbd6242c04e3e887"
		request = events.APIGatewayProxyRequest{
			HTTPMethod: "POST",
			Path:       "/v1/groups/test-group-id/node-assoc-requests",
			Body:       `{}`,
			PathParameters: map[string]string{
				"groupId": "test-group-id",
			},
			RequestContext: events.APIGatewayProxyRequestContext{
				Identity: events.APIGatewayRequestIdentity{
					CognitoIdentityID:             userID,
					CognitoAuthenticationProvider: "https://issuer.example:" + userID,
				},
			},
		}

		// Assign the mock function to the variable
		ids.GenerateRequestId = func() string {
			return requestID
		}
		ids.GenerateChallenge = func() string {
			return challenge
		}
	})

	Describe("handleInitiate", func() {
		It("should successfully initiate the association process", func() {
			// Create a group for testing
			newUser := user.NewUser(userID)
			rmng_ctx := rmngctx.NewRmngContext(newUser)
			testGroupName := "test-initiate-group"
			testGroup, err := group.CreateGroupForUserWithOptions(rmng_ctx, testGroupName, nil)
			Expect(err).To(BeNil())

			// Set up request with path parameters
			request.PathParameters = map[string]string{"groupId": testGroup.GroupID}
			request.Resource = "/v1/groups/{groupId}/node-assoc-requests"

			response, err := handleInitiate(ctx, request)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusCreated))

			var responseBody map[string]string
			err = json.Unmarshal([]byte(response.Body), &responseBody)
			Expect(err).To(BeNil())
			Expect(responseBody["request_id"]).To(Equal(requestID))
			Expect(responseBody["challenge"]).To(Equal(challenge))

			// Verify that the data was stored in DynamoDB
			getItemInput := &dynamodb.GetItemInput{
				TableName: aws.String(assoc_request_db.AssocRequestsTable),
				Key: map[string]types.AttributeValue{
					"request_id": &types.AttributeValueMemberS{Value: requestID},
				},
			}
			result, err := dbMock.GetItem(ctx, getItemInput)
			Expect(err).To(BeNil())
			Expect(result.Item["challenge"].(*types.AttributeValueMemberS).Value).To(Equal(challenge))
			Expect(result.Item["user_id"].(*types.AttributeValueMemberS).Value).To(Equal(userID))
			Expect(result.Item["group_id"].(*types.AttributeValueMemberS).Value).To(Equal(testGroup.GroupID))
		})
	})
	Describe("handleVerify", func() {
		var (
			verifyRequest              events.APIGatewayProxyRequest
			new_group_id, old_group_id string
		)

		BeforeEach(func() {
			iotClientMock := mock.NewIoTClientMock()
			awscommon.SetIoTClient(iotClientMock)

			var err error
			newUser := user.NewUser(userID)
			rmng_context := rmngctx.NewRmngContext(newUser)

			new_group_name := "new-group-name"
			group.CreateGroupForUserWithOptions(rmng_context, new_group_name, nil)
			new_group_id, err = test_utils.GetGroupIDFromName(new_group_name)
			Expect(err).To(BeNil())

			old_group_name := "old-group-name"
			group.CreateGroupForUserWithOptions(rmng_context, old_group_name, nil)
			old_group_id, err = test_utils.GetGroupIDFromName(old_group_name)
			Expect(err).To(BeNil())

			verifyRequest = events.APIGatewayProxyRequest{
				PathParameters: map[string]string{
					"groupId":   new_group_id,
					"requestId": requestID,
				},
				Resource: "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
				RequestContext: events.APIGatewayProxyRequestContext{
					Identity: events.APIGatewayRequestIdentity{
						CognitoIdentityID:             userID,
						CognitoAuthenticationProvider: "https://issuer.example:" + userID,
					},
				},
				Body: `{"challenge_response":"` + challengeResponse + `","node_id":"` + nodeID + `"}`,
			}

			nodeIDRegistered, err := node.RegisterNodeInRmng(rmng_context, nodeCert, "", []string{}, []string{}, "test-user-id", node.Registration{})
			Expect(err).To(BeNil())
			Expect(nodeIDRegistered).To(Equal(nodeID))

			rsaNodeIDRegistered, err := node.RegisterNodeInRmng(rmng_context, rsaNodeCert, "", []string{}, []string{}, "test-user-id", node.Registration{})
			Expect(err).To(BeNil())
			Expect(rsaNodeIDRegistered).To(Equal(rsaNodeID))
		})

		It("should successfully verify the challenge response and add node to group for ECDSA", func() {
			// Store the request data in DynamoDB mock (including group_id for verify)
			storeInDynamoDB(ctx, requestID, challenge, userID, new_group_id)

			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(response.Body).To(ContainSubstring("success"))

			// Verify that the requestId was deleted from DynamoDB
			AssertRequestIdNotInDB(requestID)

			// Verify that the node was added to the group, tagged "rmng".
			test_utils.AssertNodeInGroup(new_group_id, nodeID, "mqtt")
		})

		It("should successfully verify the challenge response and add node to group for RSA", func() {
			// Store the request data in DynamoDB mock (including group_id)
			storeInDynamoDB(ctx, requestID, rsaChallenge, userID, new_group_id)

			verifyRequest.Body = `{"challenge_response":"` + rsaChallengeResponse + `","node_id":"` + rsaNodeID + `"}`
			dbMock.ProfileReset()

			response, err := handleVerify(ctx, verifyRequest)

			p := dbMock.ProfileGet()
			profile = &p
			readCnt, writeCnt := profile.TotalCounts()
			// The fifth is the node's roles, copied onto its new group row.
			Expect(readCnt).To(Equal(5))
			Expect(writeCnt).To(Equal(2))

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(response.Body).To(ContainSubstring("success"))

			// Verify that the requestId was deleted from DynamoDB
			AssertRequestIdNotInDB(requestID)

			// Verify that the node was added to the new group, tagged "rmng".
			test_utils.AssertNodeInGroup(new_group_id, rsaNodeID, "mqtt")
		})

		It("should return an error for invalid request body", func() {
			storeInDynamoDB(ctx, requestID, challenge, userID, new_group_id)
			rmng_context.SetAllow(utils.GroupAll, old_group_id)
			AddNodeToGroup(rmng_context, old_group_id, nodeID)
			test_utils.AssertNodeInGroup(old_group_id, nodeID)

			verifyRequest.Body = "invalid json"
			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("Invalid request body"))

			// Verify that the node is part of the old group
			test_utils.AssertNodeInGroup(old_group_id, nodeID)
		})

		It("should return an error for invalid request ID", func() {
			verifyRequest.PathParameters["requestId"] = "invalid-id"
			verifyRequest.Body = `{"challenge_response":"` + challengeResponse + `","node_id":"` + nodeID + `"}`
			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("Invalid request ID"))
		})

		It("should return 500, not Invalid request ID, when the request lookup fails", func() {
			storeInDynamoDB(ctx, requestID, challenge, userID, new_group_id)
			awscommon.SetDynamoDBClient(failingAssocGet{dbMock})
			DeferCleanup(awscommon.SetDynamoDBClient, dbMock)

			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusInternalServerError), response.Body)
			Expect(response.Body).ToNot(ContainSubstring("Invalid request ID"))
		})

		It("should return an error when group ID does not match stored value", func() {
			storeInDynamoDB(ctx, requestID, challenge, userID, new_group_id)
			verifyRequest.PathParameters["groupId"] = "wrong-group-id"

			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("Group ID mismatch"))
		})

		It("should return an error when user ID doesn't match", func() {
			// Store the request data with a different user ID (group_id must match path for other checks to run)
			storeInDynamoDB(ctx, requestID, challenge, "different-user-id", new_group_id)

			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusUnauthorized))
			Expect(response.Body).To(ContainSubstring("User ID mismatch"))
		})

		It("should return an error when group ID doesn't match stored group ID", func() {
			// Store the request data with one group_id
			storeInDynamoDB(ctx, requestID, challenge, userID, new_group_id)

			// Try to verify with a different group_id in the path
			verifyRequest.PathParameters["groupId"] = "wrong-group-id"
			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("Group ID mismatch"))
		})

		It("should return an error for invalid challenge response", func() {
			// Store the request data in DynamoDB mock (including group_id)
			storeInDynamoDB(ctx, requestID, challenge, userID, new_group_id)
			rmng_context.SetAllow(utils.GroupAll, old_group_id)
			AddNodeToGroup(rmng_context, old_group_id, nodeID)
			test_utils.AssertNodeInGroup(old_group_id, nodeID)

			verifyRequest.Body = `{"challenge_response":"` + invalidChallengeResponse + `","node_id":"` + nodeID + `"}`
			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusUnauthorized))
			Expect(response.Body).To(ContainSubstring("Invalid challenge response"))

			// Verify that the item was deleted from DynamoDB
			getItemInput := &dynamodb.GetItemInput{
				TableName: aws.String(assoc_request_db.AssocRequestsTable),
				Key: map[string]types.AttributeValue{
					"request_id": &types.AttributeValueMemberS{Value: requestID},
				},
			}
			result, err := dbMock.GetItem(ctx, getItemInput)
			Expect(err).To(BeNil())
			Expect(result.Item).To(BeNil())

			// Verify that the node is part of the old group
			test_utils.AssertNodeInGroup(old_group_id, nodeID)
		})

		It("should not add a node to a group that the user doesn't own", func() {
			// Store the request data in DynamoDB mock (with group_id = otherGroup so path matches)
			otherUserID := "other-user-id"

			// Set up other user using helper function
			_, otherUserContext := test_utils.SetupTestUser(ctx, otherUserID, "other-user@example.com")
			groupName := "Other User's Group"
			otherGroup, err := group.CreateGroupForUserWithOptions(otherUserContext, groupName, nil)
			Expect(err).To(BeNil())
			storeInDynamoDB(ctx, requestID, challenge, userID, otherGroup.GroupID)

			// Store the request data in DynamoDB mock with the other user's group_id
			storeInDynamoDB(ctx, requestID, challenge, userID, otherGroup.GroupID)

			verifyRequest := events.APIGatewayProxyRequest{
				PathParameters: map[string]string{
					"groupId":   otherGroup.GroupID,
					"requestId": requestID,
				},
				Resource: "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
				RequestContext: events.APIGatewayProxyRequestContext{
					Identity: events.APIGatewayRequestIdentity{
						CognitoIdentityID:             userID,
						CognitoAuthenticationProvider: "https://issuer.example:" + userID,
					},
				},
				Body: `{"challenge_response":"` + challengeResponse + `","node_id":"` + nodeID + `"}`,
			}

			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
			Expect(response.Body).To(ContainSubstring("Insufficient permissions for this group"))

			// Verify that the requestId was deleted from DynamoDB
			AssertRequestIdNotInDB(requestID)

			// Verify that the node was not added to the group
			test_utils.AssertNodeNotInGroup(otherGroup.GroupID, nodeID)
		})

		It("should move the node from an older group not owned by the current user", func() {
			// Enable node_data_reset Lambda invocation
			os.Setenv("NODE_DATA_RESET_FUNCTION_NAME", "test-node-data-reset")
			defer os.Unsetenv("NODE_DATA_RESET_FUNCTION_NAME")
			lambdaMock := awscommon.GetLambdaClient().(*mock.LambdaMock)
			lambdaMock.InvokeCalls = nil

			// Create a group owned by a different user
			otherUserID := "other-user-id"

			// Set up other user using helper function
			_, otherUserContext := test_utils.SetupTestUser(ctx, otherUserID, "other-user@example.com")
			oldGroupName := "Other User's Group"
			oldGroup, err := group.CreateGroupForUserWithOptions(otherUserContext, oldGroupName, nil)
			Expect(err).To(BeNil())
			otherUserContext.SetAllow(utils.NodeAll, nodeID)

			// Add the node to the other user's group
			AddNodeToGroup(otherUserContext, oldGroup.GroupID, nodeID)
			test_utils.AssertNodeInGroup(oldGroup.GroupID, nodeID)

			// Create a new group for the current user
			newGroupName := "Current User's Group"
			newGroup, err := group.CreateGroupForUserWithOptions(rmng_context, newGroupName, nil)
			Expect(err).To(BeNil())

			// Store the request data in DynamoDB mock (group_id = new group for verify)
			storeInDynamoDB(ctx, requestID, challenge, userID, newGroup.GroupID)

			// Prepare the verify request
			verifyRequest := events.APIGatewayProxyRequest{
				PathParameters: map[string]string{
					"groupId":   newGroup.GroupID,
					"requestId": requestID,
				},
				Resource: "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
				RequestContext: events.APIGatewayProxyRequestContext{
					Identity: events.APIGatewayRequestIdentity{
						CognitoIdentityID:             userID,
						CognitoAuthenticationProvider: "https://issuer.example:" + userID,
					},
				},
				Body: `{"challenge_response":"` + challengeResponse + `","node_id":"` + nodeID + `"}`,
			}

			// Execute the verify request
			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(response.Body).To(ContainSubstring("success"))

			// Verify that the requestId was deleted from DynamoDB
			AssertRequestIdNotInDB(requestID)

			// Verify that the node was moved to the new group
			test_utils.AssertNodeInGroup(newGroup.GroupID, nodeID, "mqtt")

			// Verify that the node was removed from the old group
			test_utils.AssertNodeNotInGroup(oldGroup.GroupID, nodeID)

			// Verify node_data_reset Lambda was invoked for the old group
			test_utils.AssertNodeDataResetInvoked("test-node-data-reset", nodeID, oldGroup.GroupID)
		})

		It("should clean up old group data via node_data_reset during cross-user reassociation", func() {
			// This test verifies that the permissions passed to node_data_reset
			// are sufficient to clean up automations in the old group, even though
			// the new user has no permissions on the old group.
			os.Setenv("NODE_DATA_RESET_FUNCTION_NAME", "test-node-data-reset")
			defer os.Unsetenv("NODE_DATA_RESET_FUNCTION_NAME")
			lambdaMock := awscommon.GetLambdaClient().(*mock.LambdaMock)
			lambdaMock.InvokeCalls = nil

			// Register the real node_data_reset handler so the mock Lambda executes it
			mock.LambdaHandlerMap["test-node-data-reset"] = func(ctx context.Context, payload []byte) ([]byte, error) {
				var event node.NodeDataResetEvent
				if err := json.Unmarshal(payload, &event); err != nil {
					return nil, err
				}
				err := node_reset_handler.HandleNodeDataReset(ctx, event)
				return nil, err
			}
			defer delete(mock.LambdaHandlerMap, "test-node-data-reset")

			// Create a group owned by a different user
			otherUserID := "other-user-cleanup"
			_, otherUserContext := test_utils.SetupTestUser(ctx, otherUserID, "other-cleanup@example.com")
			oldGroup, err := group.CreateGroupForUserWithOptions(otherUserContext, "Old User Group", nil)
			Expect(err).To(BeNil())
			otherUserContext.SetAllow(utils.NodeAll, nodeID)

			// Add the node to the other user's group
			AddNodeToGroup(otherUserContext, oldGroup.GroupID, nodeID)
			test_utils.AssertNodeInGroup(oldGroup.GroupID, nodeID)

			// Seed an automation referencing the node in the old group
			autoItem := automation_db.AutomationItem{
				GroupID:      oldGroup.GroupID,
				AutomationID: "cleanup-auto",
				Payload: map[string]interface{}{
					"name":       "Auto to clean up",
					"conditions": map[string]interface{}{"and": []interface{}{nodeID + "~cleanup-auto~0"}},
					"actions":    map[string]interface{}{"targets": []interface{}{map[string]interface{}{"node": nodeID, "path": "Light.Power", "value": true}}},
				},
			}
			item, marshalErr := attributevalue.MarshalMap(autoItem)
			Expect(marshalErr).To(BeNil())
			dbMock.PutItem(ctx, &dynamodb.PutItemInput{
				TableName: aws.String(automation_db.AutomationsTable),
				Item:      item,
			})
			test_utils.AssertAutomationExists(oldGroup.GroupID, "cleanup-auto")

			// Create a new group for the current user
			newGroup, err := group.CreateGroupForUserWithOptions(rmng_context, "New User Group", nil)
			Expect(err).To(BeNil())

			storeInDynamoDB(ctx, requestID, challenge, userID, newGroup.GroupID)

			verifyRequest := events.APIGatewayProxyRequest{
				PathParameters: map[string]string{
					"groupId":   newGroup.GroupID,
					"requestId": requestID,
				},
				Resource: "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
				RequestContext: events.APIGatewayProxyRequestContext{
					Identity: events.APIGatewayRequestIdentity{
						CognitoIdentityID:             userID,
						CognitoAuthenticationProvider: "https://issuer.example:" + userID,
					},
				},
				Body: `{"challenge_response":"` + challengeResponse + `","node_id":"` + nodeID + `"}`,
			}

			response, err := handleVerify(ctx, verifyRequest)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			// Verify the node moved to the new group
			test_utils.AssertNodeInGroup(newGroup.GroupID, nodeID, "mqtt")
			test_utils.AssertNodeNotInGroup(oldGroup.GroupID, nodeID)

			// Verify the automation in the old group was cleaned up by node_data_reset
			test_utils.AssertAutomationNotExists(oldGroup.GroupID, "cleanup-auto")
		})

		It("should return error when both challenge_response and nocsr_elements are provided (mutual exclusivity)", func() {
			storeInDynamoDB(ctx, requestID, challenge, userID, new_group_id)

			// Build request with BOTH challenge_response and nocsr_elements
			verifyRequest.Body = `{"challenge_response":"` + challengeResponse + `","node_id":"` + nodeID + `","nocsr_elements":"1234abcd"}`
			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("challenge_response and nocsr_elements are mutually exclusive"))
		})

		It("should return error when neither challenge_response nor nocsr_elements is provided", func() {
			storeInDynamoDB(ctx, requestID, challenge, userID, new_group_id)

			// Build request with NEITHER challenge_response nor nocsr_elements
			verifyRequest.Body = `{"node_id":"` + nodeID + `"}`
			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("Either challenge_response or nocsr_elements is required"))
		})

		It("should return error when nocsr_elements used on non-Matter group", func() {
			// Store non-Matter group request
			storeInDynamoDB(ctx, requestID, challenge, userID, new_group_id)

			// Generate test CSR and build NOCSRElements
			csrDER, _, _ := generateTestCSR()
			csrNonce := make([]byte, 32)
			nocsrElements := buildTestNOCSRElementsTLV(csrDER, csrNonce, nil)

			// Build request with nocsr_elements for non-Matter group
			requestBodyMap := map[string]string{
				"nocsr_elements":        hex.EncodeToString(nocsrElements),
				"attestation_challenge": hex.EncodeToString(make([]byte, 16)),
				"attestation_signature": hex.EncodeToString(make([]byte, 64)),
			}
			requestBodyJSON, _ := json.Marshal(requestBodyMap)
			verifyRequest.Body = string(requestBodyJSON)

			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("nocsr_elements is only valid for Matter-capable groups"))
		})

		It("should return error when challenge_response provided without node_id", func() {
			storeInDynamoDB(ctx, requestID, challenge, userID, new_group_id)

			// Build request with challenge_response but NO node_id
			verifyRequest.Body = `{"challenge_response":"` + challengeResponse + `"}`
			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("node_id is required when using challenge_response"))
		})

		It("should successfully verify challenge_response on Matter group and add node to group", func() {
			// Create a Matter group
			opts := &group.CreateGroupOptions{
				Capabilities: []string{"matter"},
			}
			matterGroup, err := group.CreateGroupForUserWithOptions(rmng_context, "Test Matter Challenge Response Group", opts)
			Expect(err).To(BeNil())

			// Store the request data in DynamoDB as a Matter group request
			storeInDynamoDBMatter(ctx, requestID, challenge, userID, matterGroup.GroupID)

			// Build request with challenge_response (not nocsr_elements)
			verifyRequest := events.APIGatewayProxyRequest{
				RequestContext: events.APIGatewayProxyRequestContext{
					Identity: events.APIGatewayRequestIdentity{
						CognitoIdentityID:             userID,
						CognitoAuthenticationProvider: "https://issuer.example:" + userID,
					},
				},
				PathParameters: map[string]string{
					"groupId":   matterGroup.GroupID,
					"requestId": requestID,
				},
				Resource: "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
				Body:     `{"challenge_response":"` + challengeResponse + `","node_id":"` + nodeID + `"}`,
			}

			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusOK))
			Expect(response.Body).To(ContainSubstring("success"))

			// Verify that the requestId was deleted from DynamoDB (immediate confirmation like non-Matter)
			AssertRequestIdNotInDB(requestID)

			// A challenge_response node on a Matter group is still a plain RainMaker node: "rmng".
			test_utils.AssertNodeInGroup(matterGroup.GroupID, nodeID, "mqtt")
		})

		// The caller owns the node's current group, so only their standing in the target group decides whether the node may move.
		Context("target group permission", func() {
			var targetGroupID string

			BeforeEach(func() {
				rmng_context.SetAllow(utils.GroupAll, old_group_id)
				AddNodeToGroup(rmng_context, old_group_id, nodeID)

				_, ownerCtx := test_utils.SetupTestUser(ctx, "target-owner", "target-owner@example.com")
				targetGroup, err := group.CreateGroupForUserWithOptions(ownerCtx, "Target Group", nil)
				Expect(err).To(BeNil())
				targetGroupID = targetGroup.GroupID
			})

			joinTargetAs := func(accessType utils.GroupAccessType) {
				ownerCtx := rmngctx.NewRmngContext(user.NewUser("target-owner"))
				_, err := group.ShareGroupWithTarget(ownerCtx, targetGroupID, group.ShareTarget{UserID: userID}, accessType, auth.UserInfo{})
				Expect(err).To(BeNil())
				callerCtx := rmngctx.NewRmngContext(user.NewUser(userID))
				reqs, err := group.GetMySharingRequests(callerCtx)
				Expect(err).To(BeNil())
				Expect(reqs).To(HaveLen(1))
				Expect(group.ApproveSharingRequest(callerCtx, reqs[0].SharingRequestID)).To(BeNil())
			}

			verifyIntoTarget := func() events.APIGatewayProxyResponse {
				storeInDynamoDB(ctx, requestID, challenge, userID, targetGroupID)
				verifyRequest.PathParameters["groupId"] = targetGroupID
				resp, err := handleVerify(ctx, verifyRequest)
				Expect(err).To(BeNil())
				return resp
			}

			It("should refuse a secondary member of the target group and leave the node in its current group", func() {
				joinTargetAs(utils.GroupSecondaryAccess)

				resp := verifyIntoTarget()

				Expect(resp.StatusCode).To(Equal(http.StatusForbidden), resp.Body)
				Expect(resp.Body).To(ContainSubstring("Insufficient permissions for this group"))
				AssertRequestIdNotInDB(requestID)
				test_utils.AssertNodeInGroup(old_group_id, nodeID)
				test_utils.AssertNodeNotInGroup(targetGroupID, nodeID)
			})

			It("should refuse a secondary member re-associating a node into its current group and leave it there", func() {
				ownerCtx := rmngctx.NewRmngContext(user.NewUser("target-owner"))
				ownerCtx.SetAllow(utils.NodeAll, nodeID)
				_, err := group.GetUserGroupAccess(ownerCtx, targetGroupID)
				Expect(err).To(BeNil())
				_, err = group.AddNode(ownerCtx, targetGroupID, nodeID, group_node_db.MQTTNode)
				Expect(err).To(BeNil())
				joinTargetAs(utils.GroupSecondaryAccess)

				resp := verifyIntoTarget()

				Expect(resp.StatusCode).To(Equal(http.StatusForbidden), resp.Body)
				Expect(resp.Body).To(ContainSubstring("Insufficient permissions for this group"))
				AssertRequestIdNotInDB(requestID)
				test_utils.AssertNodeInGroup(targetGroupID, nodeID)
			})

			It("should move the node for a primary member of the target group", func() {
				joinTargetAs(utils.GroupPrimaryAccess)

				resp := verifyIntoTarget()

				Expect(resp.StatusCode).To(Equal(http.StatusOK), resp.Body)
				AssertRequestIdNotInDB(requestID)
				test_utils.AssertNodeInGroup(targetGroupID, nodeID, "mqtt")
				test_utils.AssertNodeNotInGroup(old_group_id, nodeID)
			})
		})
	})

	Describe("handleConfirm", func() {
		var confirmRequest events.APIGatewayProxyRequest

		BeforeEach(func() {
			confirmRequest = events.APIGatewayProxyRequest{
				PathParameters: map[string]string{
					"groupId":   "test-group-id",
					"requestId": requestID,
				},
				Resource:       "/v1/groups/{groupId}/node-assoc-requests/{requestId}/confirm",
				RequestContext: request.RequestContext,
			}
		})

		It("should return 400 Invalid request ID for a missing request", func() {
			response, err := handleConfirm(ctx, confirmRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("Invalid request ID"))
		})

		It("should return 500, not Invalid request ID, when the request lookup fails", func() {
			storeInDynamoDBMatter(ctx, requestID, challenge, userID, "test-group-id")
			awscommon.SetDynamoDBClient(failingAssocGet{dbMock})
			DeferCleanup(awscommon.SetDynamoDBClient, dbMock)

			response, err := handleConfirm(ctx, confirmRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusInternalServerError), response.Body)
			Expect(response.Body).ToNot(ContainSubstring("Invalid request ID"))
		})
	})
})

// storeInDynamoDB is a backward-compatible wrapper for non-Matter groups
func storeInDynamoDB(ctx context.Context, requestID, challenge, userID, groupID string) error {
	rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, nil)
	assocDB := assoc_request_db.NewAssocRequestDB(rmngCtx)
	return assocDB.StoreAssocRequest(&assoc_request_db.AssocRequestEntry{
		RequestID:     requestID,
		Challenge:     challenge,
		UserID:        userID,
		GroupID:       groupID,
		IsMatterGroup: false,
		Status:        assoc_request_db.AssocStatusPending,
	})
}

// storeInDynamoDBMatter stores a Matter group association request
func storeInDynamoDBMatter(ctx context.Context, requestID, challenge, userID, groupID string) error {
	rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, nil)
	assocDB := assoc_request_db.NewAssocRequestDB(rmngCtx)
	return assocDB.StoreAssocRequest(&assoc_request_db.AssocRequestEntry{
		RequestID:     requestID,
		Challenge:     challenge,
		UserID:        userID,
		GroupID:       groupID,
		IsMatterGroup: true,
		Status:        assoc_request_db.AssocStatusPending,
	})
}

// expireAssocRequest rewrites the stored request with a past expiry, standing in for a row whose DynamoDB TTL sweep has not run yet.
func expireAssocRequest(ctx context.Context, requestID string) error {
	rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, nil)
	entry, err := assoc_request_db.NewAssocRequestDB(rmngCtx).GetAssocRequestByID(requestID)
	if err != nil {
		return err
	}
	entry.ExpirationTime = time.Now().Add(-time.Minute).Unix()
	item, err := attributevalue.MarshalMap(entry)
	if err != nil {
		return err
	}
	_, err = awscommon.GetDynamoDBClient().PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(assoc_request_db.AssocRequestsTable),
		Item:      item,
	})
	return err
}

func matterVerifyRequest(groupID, requestID, userID string, body map[string]string) events.APIGatewayProxyRequest {
	bodyJSON, _ := json.Marshal(body)
	return events.APIGatewayProxyRequest{
		PathParameters: map[string]string{"groupId": groupID, "requestId": requestID},
		Resource:       "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
		RequestContext: events.APIGatewayProxyRequestContext{
			Identity: events.APIGatewayRequestIdentity{
				CognitoIdentityID:             userID,
				CognitoAuthenticationProvider: "https://issuer.example:" + userID,
			},
		},
		Body: string(bodyJSON),
	}
}

// generateTestCSRWithCurve builds a CSR on an arbitrary curve, for exercising curves Matter forbids.
func generateTestCSRWithCurve(curve elliptic.Curve) ([]byte, error) {
	privateKey, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.CertificateRequest{Subject: pkix.Name{CommonName: "Test Device"}}
	return x509.CreateCertificateRequest(rand.Reader, template, privateKey)
}

// buildTestNOCSRElementsTLV builds a valid NOCSRElements TLV structure for testing
func buildTestNOCSRElementsTLV(csr, csrNonce, vendorReserved1 []byte) []byte {
	var buf bytes.Buffer

	// Structure start (0x15)
	buf.WriteByte(0x15)

	// CSR (tag 0x01) with 2-byte length
	if csr != nil {
		buf.WriteByte(0x31)                         // Context-specific tag (0x20) + 2-byte octet string (0x11)
		buf.WriteByte(0x01)                         // Tag value
		buf.WriteByte(byte(len(csr) & 0xFF))        // Length low byte
		buf.WriteByte(byte((len(csr) >> 8) & 0xFF)) // Length high byte
		buf.Write(csr)
	}

	// CSRNonce (tag 0x02) with 1-byte length
	if csrNonce != nil {
		buf.WriteByte(0x30) // Context-specific tag (0x20) + 1-byte octet string (0x10)
		buf.WriteByte(0x02) // Tag value
		buf.WriteByte(byte(len(csrNonce)))
		buf.Write(csrNonce)
	}

	// VendorReserved1 (tag 0x03) with 1-byte length
	if vendorReserved1 != nil {
		buf.WriteByte(0x30) // Context-specific tag (0x20) + 1-byte octet string (0x10)
		buf.WriteByte(0x03) // Tag value
		buf.WriteByte(byte(len(vendorReserved1)))
		buf.Write(vendorReserved1)
	}

	// Structure end (0x18)
	buf.WriteByte(0x18)

	return buf.Bytes()
}

// generateTestCSR creates a valid DER-encoded CSR for testing
func generateTestCSR() ([]byte, *ecdsa.PrivateKey, error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}

	template := &x509.CertificateRequest{
		Subject: pkix.Name{
			CommonName: "Test Device",
		},
	}

	csrDER, err := x509.CreateCertificateRequest(rand.Reader, template, privateKey)
	if err != nil {
		return nil, nil, err
	}

	return csrDER, privateKey, nil
}

// generateTestCertificate creates a self-signed certificate for testing
func generateTestCertificate(nodeID string) (string, *ecdsa.PrivateKey, error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", nil, err
	}

	serialNumber, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	template := &x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			CommonName: nodeID,
		},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().AddDate(1, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		return "", nil, err
	}

	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: certDER,
	})

	return string(certPEM), privateKey, nil
}

// base64EncodeWithLineBreaks encodes bytes to base64 with line breaks every 64 characters (PEM format)
func base64EncodeWithLineBreaks(data []byte) string {
	encoded := base64.StdEncoding.EncodeToString(data)
	var result strings.Builder
	for i := 0; i < len(encoded); i += 64 {
		end := i + 64
		if end > len(encoded) {
			end = len(encoded)
		}
		result.WriteString(encoded[i:end])
		if end < len(encoded) {
			result.WriteString("\n")
		}
	}
	return result.String()
}

// signAttestationData signs the TBS data (NOCSRElements || AttestationChallenge) with the given private key
func signAttestationData(nocsrElements, attestationChallenge []byte, privateKey *ecdsa.PrivateKey) ([]byte, error) {
	tbs := append(nocsrElements, attestationChallenge...)
	hash := sha256.Sum256(tbs)

	r, s, err := ecdsa.Sign(rand.Reader, privateKey, hash[:])
	if err != nil {
		return nil, err
	}

	// Convert to raw r||s format (64 bytes for P-256)
	rawSig := make([]byte, 64)
	rBytes := r.Bytes()
	sBytes := s.Bytes()
	copy(rawSig[32-len(rBytes):32], rBytes)
	copy(rawSig[64-len(sBytes):64], sBytes)

	return rawSig, nil
}

var _ = Describe("Matter Attestation Verification", func() {
	var (
		ctx           context.Context
		rmng_context  *rmngctx.RmngContext
		userID        string
		iotClientMock *mock.IoTClientMock
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		userID = "test-user-id"
		ctx = context.Background()

		newUser, _ := test_utils.SetupTestUser(ctx, userID, "test-user@example.com")
		rmng_context = rmngctx.NewRmngContext(newUser)

		iotClientMock = mock.NewIoTClientMock()
		awscommon.SetIoTClient(iotClientMock)
	})

	Describe("verifyMatterAttestation", func() {
		// Test vectors from verify_op_csr.py - known working artifacts from Matter commissioning
		It("should verify attestation using known-good test vectors from Python script via handleMatterVerify", func() {
			// NOCSRElements from DUT (254 bytes) - contains CSR + CSRNonce + vendor_reserved1
			// Exact hex from verify_op_csr.py with spaces removed
			nocsrElementsHex := "153001CB3081C8307002010030" +
				"0E310C300A060355040A0C03435352305930130607" +
				"2A8648CE3D020106082A8648CE3D03010703420004" +
				"A6D9549D9CC3B139615578468A23ACC35FA10090B9" +
				"08919899D61D3C98755FCFFC7531F86DFAFFD1666D" +
				"AE590187E1FF7BD592723E0508CFC51CDE1CF5B949" +
				"EFA000300A06082A8648CE3D040302034800304502" +
				"2100F19583CD6A94AD34E51FFFC323DDD932F277E8" +
				"0159CFE041B9F6F168255AFF0B022055ADCC02D892" +
				"144CFDCD9E2F1B19B698F45BE5ABF817F30D190BAB" +
				"1E47E0AF1E3002203D54C231AF36C1979E120D2570" +
				"38A83B07584A6B2EC3652BED70FFE96965892930" +
				"0308CDAB57130000000018"

			// AttestationChallenge from PASE/CASE session (16 bytes)
			attestationChallengeHex := "0C7F62C5656A405EF092B4402E870934"

			// CSR Attestation Signature from DUT (64 bytes - raw r||s format)
			csrSignatureHex := "62B1D5C7F34648217AB73A3EFA329E111F208D9760E37F8227D2F9842D0C255B" +
				"17D3C6E872DE3360D3821FD58D3FC67AA68BB1984D4A972A5EE451D59E6B8813"

			// DAC Certificate (493 bytes DER) - contains public key for verification
			// Exact hex from verify_op_csr.py with spaces removed
			dacCertDERHex := "308201E930820" +
				"18EA003020102020823" +
				"8A647BBC4C30DD300A06082A8648CE3D04030230" +
				"3D3125302306035504030C1C4D617474657220446576205041492030" +
				"784646463120" +
				"6E6F205049443114301206" +
				"0A2B0601040182A27C02010C044646463130201" +
				"70D3232303230353030303030305A180F393939" +
				"39313233313233353935395A30533125302306" +
				"035504030C1C4D617474657220446576204441" +
				"43203078464646312F30783830303031143012" +
				"060A2B0601040182A27C02010C044646463131" +
				"1430" +
				"12060A2B0601040182A27C02020C0438303030" +
				"3059301306072A8648CE3D020106082A8648CE" +
				"3D0301070342000462DB16BADEA326A6DB8481" +
				"4A063FC6C7E9E2B101B721648EBA4E5AC840F5" +
				"DA301EE618124EB4180E2FC3A2047A564BA9BC" +
				"FA0BF71F60CE8930F1E7F66EC8D728A360305E" +
				"300C0603551D130101FF04023000300E060355" +
				"1D0F0101FF040403020780301D0603551D0E04" +
				"160414BCF7B0074970636" +
				"06A26BE4E087C5956877" +
				"45A5A301F0603551D23041830168014" +
				"63540E47F64B1C38D13884A462D16C195D8FFB" +
				"3C300A06082A8648CE3D040302034900304602" +
				"2100979711EC9E7618CE41801132C250DB7076" +
				"74630CD58C12C6E2315F08D01EE17802210" +
				"0ECFC1306BD2A133D122A278610EA3DCA47F05C" +
				"7A8B805FA71C6FF41538A864C8"

			// Decode the test vectors
			nocsrElements, err := hex.DecodeString(nocsrElementsHex)
			Expect(err).To(BeNil())

			dacCertDER, err := hex.DecodeString(dacCertDERHex)
			Expect(err).To(BeNil())

			// Parse NOCSRElements to extract vendor_reserved1 (the nodeID)
			fields, err := group.ParseNOCSRElements(nocsrElements)
			Expect(err).To(BeNil())
			Expect(fields.VendorReserved1).NotTo(BeNil())

			// The nodeID is the vendor_reserved1 field as a string
			nodeID := string(fields.VendorReserved1)

			// Convert DAC DER certificate to PEM format
			dacCertPEM := "-----BEGIN CERTIFICATE-----\n" +
				base64EncodeWithLineBreaks(dacCertDER) +
				"\n-----END CERTIFICATE-----"

			// Set up the mock: create thing and register certificate
			// 1. Create the thing in IoT Core mock
			_, err = iotClientMock.CreateThing(ctx, &iot.CreateThingInput{
				ThingName: aws.String(nodeID),
			})
			Expect(err).To(BeNil())

			// 2. Register the DAC certificate
			certOutput, err := iotClientMock.RegisterCertificateWithoutCA(ctx, &iot.RegisterCertificateWithoutCAInput{
				CertificatePem: aws.String(dacCertPEM),
				Status:         "ACTIVE",
			})
			Expect(err).To(BeNil())

			// 3. Attach certificate to the thing
			_, err = iotClientMock.AttachThingPrincipal(ctx, &iot.AttachThingPrincipalInput{
				ThingName: aws.String(nodeID),
				Principal: certOutput.CertificateArn,
			})
			Expect(err).To(BeNil())

			// 4. Create a Matter group
			opts := &group.CreateGroupOptions{
				Capabilities: []string{"matter"},
			}
			matterGroup, err := group.CreateGroupForUserWithOptions(rmng_context, "Test Known-Good Attestation Group", opts)
			Expect(err).To(BeNil())

			// 5. Store assoc request in DynamoDB
			// The CSRNonce from the nocsrElementsHex is at tag 0x02: 3D54C231AF36C1979E120D257038A83B07584A6B2EC3652BED70FFE969658929
			csrNonceHex := "3D54C231AF36C1979E120D257038A83B07584A6B2EC3652BED70FFE969658929"
			storeInDynamoDBMatter(ctx, "test-known-good-req", csrNonceHex, userID, matterGroup.GroupID)

			// 6. Build request and call handleVerify (instead of handleMatterVerify directly)
			requestBody := map[string]string{
				"nocsr_elements":        nocsrElementsHex,
				"attestation_challenge": attestationChallengeHex,
				"attestation_signature": csrSignatureHex,
				// NO challenge_response or node_id - using nocsr_elements flow
			}
			requestBodyJSON, err := json.Marshal(requestBody)
			Expect(err).To(BeNil())

			verifyRequest := events.APIGatewayProxyRequest{
				PathParameters: map[string]string{
					"groupId":   matterGroup.GroupID,
					"requestId": "test-known-good-req",
				},
				Resource: "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
				RequestContext: events.APIGatewayProxyRequestContext{
					Identity: events.APIGatewayRequestIdentity{
						CognitoIdentityID:             userID,
						CognitoAuthenticationProvider: "https://issuer.example:" + userID,
					},
				},
				Body: string(requestBodyJSON),
			}

			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusOK), "Expected 200 OK but got %d: %s", response.StatusCode, response.Body)

			// Verify the response contains the NOC
			var responseBody map[string]string
			err = json.Unmarshal([]byte(response.Body), &responseBody)
			Expect(err).To(BeNil())
			Expect(responseBody["message"]).To(Equal("success"))
			Expect(responseBody["noc"]).To(ContainSubstring("-----BEGIN CERTIFICATE-----"))
			Expect(responseBody["matter_node_id"]).NotTo(BeEmpty())
		})

		It("should successfully verify attestation with matching certificate", func() {
			// Generate test CSR
			csrDER, _, err := generateTestCSR()
			Expect(err).To(BeNil())

			// Create test node with certificate
			testNodeID := "TestAttestationNode123"
			certPEM, dacPrivateKey, err := generateTestCertificate(testNodeID)
			Expect(err).To(BeNil())

			// Register the node with this certificate
			_, err = node.RegisterNodeInRmng(rmng_context, certPEM, "", []string{}, []string{}, userID, node.Registration{})
			Expect(err).To(BeNil())

			// Build NOCSRElements TLV with vendor_reserved1 containing nodeID
			csrNonce := make([]byte, 32)
			rand.Read(csrNonce)
			nocsrElements := buildTestNOCSRElementsTLV(csrDER, csrNonce, []byte(testNodeID))

			// Generate attestation challenge (16 bytes)
			attestationChallenge := make([]byte, 16)
			rand.Read(attestationChallenge)

			// Sign with DAC private key
			attestationSignature, err := signAttestationData(nocsrElements, attestationChallenge, dacPrivateKey)
			Expect(err).To(BeNil())

			// Verify attestation
			input := &MatterAttestationInput{
				NOCSRElements:        nocsrElements,
				AttestationChallenge: attestationChallenge,
				AttestationSignature: attestationSignature,
			}

			result, err := verifyMatterAttestation(ctx, input)
			Expect(err).To(BeNil())
			Expect(result).NotTo(BeNil())
			Expect(result.CSR).To(Equal(csrDER))
			Expect(result.NodeID).To(Equal(testNodeID))
		})

		It("should fail verification with wrong signature", func() {
			// Generate test CSR
			csrDER, _, err := generateTestCSR()
			Expect(err).To(BeNil())

			// Create test node with certificate
			testNodeID := "TestWrongSigNode456"
			certPEM, _, err := generateTestCertificate(testNodeID)
			Expect(err).To(BeNil())

			// Register the node with this certificate
			_, err = node.RegisterNodeInRmng(rmng_context, certPEM, "", []string{}, []string{}, userID, node.Registration{})
			Expect(err).To(BeNil())

			// Build NOCSRElements TLV with vendor_reserved1 containing nodeID
			csrNonce := make([]byte, 32)
			rand.Read(csrNonce)
			nocsrElements := buildTestNOCSRElementsTLV(csrDER, csrNonce, []byte(testNodeID))

			// Generate attestation challenge
			attestationChallenge := make([]byte, 16)
			rand.Read(attestationChallenge)

			// Create WRONG signature (sign with a different key)
			wrongKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			wrongSignature, err := signAttestationData(nocsrElements, attestationChallenge, wrongKey)
			Expect(err).To(BeNil())

			// Verify attestation - should fail
			input := &MatterAttestationInput{
				NOCSRElements:        nocsrElements,
				AttestationChallenge: attestationChallenge,
				AttestationSignature: wrongSignature,
			}

			_, err = verifyMatterAttestation(ctx, input)
			Expect(err).NotTo(BeNil())
			Expect(err.Error()).To(ContainSubstring("attestation signature verification failed"))
		})

		It("should pass for pure Matter node (no vendor_reserved1)", func() {
			// Generate test CSR
			csrDER, _, err := generateTestCSR()
			Expect(err).To(BeNil())

			// Build NOCSRElements TLV WITHOUT vendor_reserved1
			csrNonce := make([]byte, 32)
			rand.Read(csrNonce)
			nocsrElements := buildTestNOCSRElementsTLV(csrDER, csrNonce, nil) // No vendor_reserved1

			// Generate attestation challenge
			attestationChallenge := make([]byte, 16)
			rand.Read(attestationChallenge)

			// Generate any signature (doesn't matter since verification is skipped)
			anyKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			anySignature, err := signAttestationData(nocsrElements, attestationChallenge, anyKey)
			Expect(err).To(BeNil())

			// Verify attestation - should pass without verification
			input := &MatterAttestationInput{
				NOCSRElements:        nocsrElements,
				AttestationChallenge: attestationChallenge,
				AttestationSignature: anySignature,
			}

			result, err := verifyMatterAttestation(ctx, input)
			Expect(err).To(BeNil())
			Expect(result).NotTo(BeNil())
			Expect(result.CSR).To(Equal(csrDER))
			Expect(result.NodeID).To(BeEmpty()) // No nodeID extracted
		})

		It("should pass for node without registered certificates (pure Matter node)", func() {
			// Generate test CSR
			csrDER, _, err := generateTestCSR()
			Expect(err).To(BeNil())

			// Build NOCSRElements TLV with a nodeID that has NO registered certificates
			unregisteredNodeID := "UnregisteredPureMatterNode789"
			csrNonce := make([]byte, 32)
			rand.Read(csrNonce)
			nocsrElements := buildTestNOCSRElementsTLV(csrDER, csrNonce, []byte(unregisteredNodeID))

			// Generate attestation challenge
			attestationChallenge := make([]byte, 16)
			rand.Read(attestationChallenge)

			// Generate any signature (doesn't matter since node has no certs)
			anyKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			anySignature, err := signAttestationData(nocsrElements, attestationChallenge, anyKey)
			Expect(err).To(BeNil())

			// Verify attestation - should pass (treated as pure Matter node)
			input := &MatterAttestationInput{
				NOCSRElements:        nocsrElements,
				AttestationChallenge: attestationChallenge,
				AttestationSignature: anySignature,
			}

			result, err := verifyMatterAttestation(ctx, input)
			Expect(err).To(BeNil())
			Expect(result).NotTo(BeNil())
			Expect(result.CSR).To(Equal(csrDER))
			Expect(result.NodeID).To(Equal(unregisteredNodeID))
		})

		It("should fail with invalid NOCSRElements TLV", func() {
			// Invalid TLV data
			invalidTLV := []byte{0x00, 0x01, 0x02, 0x03}

			input := &MatterAttestationInput{
				NOCSRElements:        invalidTLV,
				AttestationChallenge: make([]byte, 16),
				AttestationSignature: make([]byte, 64),
			}

			_, err := verifyMatterAttestation(ctx, input)
			Expect(err).NotTo(BeNil())
			Expect(err.Error()).To(ContainSubstring("failed to parse NOCSRElements"))
		})
	})

	Describe("handleVerify with Matter attestation", func() {
		var (
			matterGroupID string
		)

		BeforeEach(func() {
			// Create a Matter group
			opts := &group.CreateGroupOptions{
				Capabilities: []string{"matter"},
			}
			matterGroup, err := group.CreateGroupForUserWithOptions(rmng_context, "Test Matter Attestation Group", opts)
			Expect(err).To(BeNil())
			matterGroupID = matterGroup.GroupID
		})

		It("should return error when nocsr_elements provided without attestation_challenge", func() {
			// Store Matter assoc request
			storeInDynamoDBMatter(ctx, "test-attest-req-1", "challenge123", userID, matterGroupID)

			// Generate test CSR
			csrDER, _, _ := generateTestCSR()
			csrNonce := make([]byte, 32)
			nocsrElements := buildTestNOCSRElementsTLV(csrDER, csrNonce, nil)

			// Build request with nocsr_elements but missing attestation fields
			requestBody := map[string]string{
				"nocsr_elements": hex.EncodeToString(nocsrElements),
				// Missing attestation_challenge and attestation_signature
			}
			requestBodyJSON, _ := json.Marshal(requestBody)

			verifyRequest := events.APIGatewayProxyRequest{
				PathParameters: map[string]string{
					"groupId":   matterGroupID,
					"requestId": "test-attest-req-1",
				},
				Resource: "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
				RequestContext: events.APIGatewayProxyRequestContext{
					Identity: events.APIGatewayRequestIdentity{
						CognitoIdentityID:             userID,
						CognitoAuthenticationProvider: "https://issuer.example:" + userID,
					},
				},
				Body: string(requestBodyJSON),
			}

			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("attestation_challenge and attestation_signature are required"))
		})

		It("should return error for invalid nocsr_elements hex encoding", func() {
			storeInDynamoDBMatter(ctx, "test-attest-req-2", "challenge123", userID, matterGroupID)

			// Build request with invalid hex
			requestBody := map[string]string{
				"nocsr_elements":        "ZZZZ", // Invalid hex
				"attestation_challenge": "0102030405060708090a0b0c0d0e0f10",
				"attestation_signature": "0102030405060708090a0b0c0d0e0f100102030405060708090a0b0c0d0e0f100102030405060708090a0b0c0d0e0f100102030405060708090a0b0c0d0e0f10",
			}
			requestBodyJSON, _ := json.Marshal(requestBody)

			verifyRequest := events.APIGatewayProxyRequest{
				PathParameters: map[string]string{
					"groupId":   matterGroupID,
					"requestId": "test-attest-req-2",
				},
				Resource: "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
				RequestContext: events.APIGatewayProxyRequestContext{
					Identity: events.APIGatewayRequestIdentity{
						CognitoIdentityID:             userID,
						CognitoAuthenticationProvider: "https://issuer.example:" + userID,
					},
				},
				Body: string(requestBodyJSON),
			}

			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("Invalid nocsr_elements hex encoding"))
		})

		It("should return error when CSRNonce does not match challenge", func() {
			// Use a proper 64-char hex challenge (32 bytes)
			matterChallenge := "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
			storeInDynamoDBMatter(ctx, "test-attest-req-nonce", matterChallenge, userID, matterGroupID)

			// Generate test CSR
			csrDER, _, err := generateTestCSR()
			Expect(err).To(BeNil())

			// Build NOCSRElements with WRONG CSRNonce (doesn't match challenge)
			wrongNonce := make([]byte, 32)
			rand.Read(wrongNonce) // Random nonce that won't match
			nocsrElements := buildTestNOCSRElementsTLV(csrDER, wrongNonce, nil)

			attestationChallenge := make([]byte, 16)
			rand.Read(attestationChallenge)

			anyKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			attestationSignature, _ := signAttestationData(nocsrElements, attestationChallenge, anyKey)

			// Build request
			requestBody := map[string]string{
				"nocsr_elements":        hex.EncodeToString(nocsrElements),
				"attestation_challenge": hex.EncodeToString(attestationChallenge),
				"attestation_signature": hex.EncodeToString(attestationSignature),
			}
			requestBodyJSON, _ := json.Marshal(requestBody)

			verifyRequest := events.APIGatewayProxyRequest{
				PathParameters: map[string]string{
					"groupId":   matterGroupID,
					"requestId": "test-attest-req-nonce",
				},
				Resource: "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
				RequestContext: events.APIGatewayProxyRequestContext{
					Identity: events.APIGatewayRequestIdentity{
						CognitoIdentityID:             userID,
						CognitoAuthenticationProvider: "https://issuer.example:" + userID,
					},
				},
				Body: string(requestBodyJSON),
			}

			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("CSRNonce does not match the challenge from initiate"))
		})

		It("should generate NOC successfully with attestation for pure Matter node", func() {
			// Use a proper 64-char hex challenge (32 bytes)
			matterChallenge := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
			storeInDynamoDBMatter(ctx, "test-attest-req-3", matterChallenge, userID, matterGroupID)

			// Generate test CSR
			csrDER, _, err := generateTestCSR()
			Expect(err).To(BeNil())

			// Build NOCSRElements TLV with CSRNonce matching the challenge
			csrNonce, _ := hex.DecodeString(matterChallenge)
			nocsrElements := buildTestNOCSRElementsTLV(csrDER, csrNonce, nil)

			attestationChallenge := make([]byte, 16)
			rand.Read(attestationChallenge)

			anyKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			attestationSignature, _ := signAttestationData(nocsrElements, attestationChallenge, anyKey)

			// Build request
			requestBody := map[string]string{
				"nocsr_elements":        hex.EncodeToString(nocsrElements),
				"attestation_challenge": hex.EncodeToString(attestationChallenge),
				"attestation_signature": hex.EncodeToString(attestationSignature),
			}
			requestBodyJSON, _ := json.Marshal(requestBody)

			verifyRequest := events.APIGatewayProxyRequest{
				PathParameters: map[string]string{
					"groupId":   matterGroupID,
					"requestId": "test-attest-req-3",
				},
				Resource: "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
				RequestContext: events.APIGatewayProxyRequestContext{
					Identity: events.APIGatewayRequestIdentity{
						CognitoIdentityID:             userID,
						CognitoAuthenticationProvider: "https://issuer.example:" + userID,
					},
				},
				Body: string(requestBodyJSON),
			}

			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			var responseBody map[string]string
			json.Unmarshal([]byte(response.Body), &responseBody)
			Expect(responseBody["message"]).To(Equal("success"))
			Expect(responseBody["noc"]).To(ContainSubstring("-----BEGIN CERTIFICATE-----"))
			Expect(responseBody["matter_node_id"]).NotTo(BeEmpty())
		})

		It("should reject a second verify on the same request", func() {
			matterChallenge := "c1c2c3c4c5c6c7c8c9cacbcccdcecfd0d1d2d3d4d5d6d7d8d9dadbdcdddedfe0"
			storeInDynamoDBMatter(ctx, "test-attest-replay", matterChallenge, userID, matterGroupID)

			csrDER, _, err := generateTestCSR()
			Expect(err).To(BeNil())
			csrNonce, _ := hex.DecodeString(matterChallenge)
			nocsrElements := buildTestNOCSRElementsTLV(csrDER, csrNonce, nil)

			attestationChallenge := make([]byte, 16)
			rand.Read(attestationChallenge)
			anyKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			attestationSignature, _ := signAttestationData(nocsrElements, attestationChallenge, anyKey)

			verifyRequest := matterVerifyRequest(matterGroupID, "test-attest-replay", userID, map[string]string{
				"nocsr_elements":        hex.EncodeToString(nocsrElements),
				"attestation_challenge": hex.EncodeToString(attestationChallenge),
				"attestation_signature": hex.EncodeToString(attestationSignature),
			})

			response, err := handleVerify(ctx, verifyRequest)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			// The row survives until confirm, so replay protection has to come from the status check.
			response, err = handleVerify(ctx, verifyRequest)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("expired or already used"))
		})

		It("should reject a request whose expiry has passed", func() {
			matterChallenge := "d1d2d3d4d5d6d7d8d9dadbdcdddedfe0e1e2e3e4e5e6e7e8e9eaebecedeeeff0"
			storeInDynamoDBMatter(ctx, "test-attest-expired", matterChallenge, userID, matterGroupID)
			Expect(expireAssocRequest(ctx, "test-attest-expired")).To(BeNil())

			csrDER, _, err := generateTestCSR()
			Expect(err).To(BeNil())
			csrNonce, _ := hex.DecodeString(matterChallenge)
			nocsrElements := buildTestNOCSRElementsTLV(csrDER, csrNonce, nil)

			attestationChallenge := make([]byte, 16)
			rand.Read(attestationChallenge)
			anyKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			attestationSignature, _ := signAttestationData(nocsrElements, attestationChallenge, anyKey)

			response, err := handleVerify(ctx, matterVerifyRequest(matterGroupID, "test-attest-expired", userID, map[string]string{
				"nocsr_elements":        hex.EncodeToString(nocsrElements),
				"attestation_challenge": hex.EncodeToString(attestationChallenge),
				"attestation_signature": hex.EncodeToString(attestationSignature),
			}))

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(response.Body).To(ContainSubstring("expired or already used"))
		})

		It("should reject a CSR on a curve Matter forbids without panicking", func() {
			matterChallenge := "e1e2e3e4e5e6e7e8e9eaebecedeeeff0f1f2f3f4f5f6f7f8f9fafbfcfdfeff00"
			storeInDynamoDBMatter(ctx, "test-attest-p224", matterChallenge, userID, matterGroupID)

			// P-224 parses and self-verifies fine but crypto/ecdh rejects it, which used to nil-deref in the subject key ID derivation.
			csrDER, err := generateTestCSRWithCurve(elliptic.P224())
			Expect(err).To(BeNil())
			csrNonce, _ := hex.DecodeString(matterChallenge)
			nocsrElements := buildTestNOCSRElementsTLV(csrDER, csrNonce, nil)

			attestationChallenge := make([]byte, 16)
			rand.Read(attestationChallenge)
			anyKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			attestationSignature, _ := signAttestationData(nocsrElements, attestationChallenge, anyKey)

			response, err := handleVerify(ctx, matterVerifyRequest(matterGroupID, "test-attest-p224", userID, map[string]string{
				"nocsr_elements":        hex.EncodeToString(nocsrElements),
				"attestation_challenge": hex.EncodeToString(attestationChallenge),
				"attestation_signature": hex.EncodeToString(attestationSignature),
			}))

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(response.Body).To(ContainSubstring("Failed to generate device NOC"))
		})

		It("should generate random node_id for pure Matter node via handleVerify", func() {
			// Use a proper 64-char hex challenge (32 bytes)
			matterChallenge := "b1b2b3b4b5b6b7b8b9babbbcbdbebfc0c1c2c3c4c5c6c7c8c9cacbcccdcecfd0"
			storeInDynamoDBMatter(ctx, "test-attest-req-4", matterChallenge, userID, matterGroupID)

			// Generate test CSR
			csrDER, _, err := generateTestCSR()
			Expect(err).To(BeNil())

			// Build NOCSRElements TLV with CSRNonce matching the challenge
			csrNonce, _ := hex.DecodeString(matterChallenge)
			nocsrElements := buildTestNOCSRElementsTLV(csrDER, csrNonce, nil)

			attestationChallenge := make([]byte, 16)
			rand.Read(attestationChallenge)

			anyKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			attestationSignature, _ := signAttestationData(nocsrElements, attestationChallenge, anyKey)

			// Build request and call handleVerify
			requestBody := map[string]string{
				"nocsr_elements":        hex.EncodeToString(nocsrElements),
				"attestation_challenge": hex.EncodeToString(attestationChallenge),
				"attestation_signature": hex.EncodeToString(attestationSignature),
				// NO node_id - should be auto-generated
			}
			requestBodyJSON, err := json.Marshal(requestBody)
			Expect(err).To(BeNil())

			verifyRequest := events.APIGatewayProxyRequest{
				PathParameters: map[string]string{
					"groupId":   matterGroupID,
					"requestId": "test-attest-req-4",
				},
				Resource: "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
				RequestContext: events.APIGatewayProxyRequestContext{
					Identity: events.APIGatewayRequestIdentity{
						CognitoIdentityID:             userID,
						CognitoAuthenticationProvider: "https://issuer.example:" + userID,
					},
				},
				Body: string(requestBodyJSON),
			}

			response, err := handleVerify(ctx, verifyRequest)

			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusOK))

			var responseBody map[string]string
			json.Unmarshal([]byte(response.Body), &responseBody)
			Expect(responseBody["message"]).To(Equal("success"))
			Expect(responseBody["noc"]).To(ContainSubstring("-----BEGIN CERTIFICATE-----"))
			Expect(responseBody["matter_node_id"]).NotTo(BeEmpty())

			// Verify that the generated node_id is 16 hex characters (8 bytes)
			// For pure Matter nodes, we generate a random 64-bit hex string as node_id
			dbMock := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
			getItemInput := &dynamodb.GetItemInput{
				TableName: aws.String(assoc_request_db.AssocRequestsTable),
				Key: map[string]types.AttributeValue{
					"request_id": &types.AttributeValueMemberS{Value: "test-attest-req-4"},
				},
			}
			result, err := dbMock.GetItem(ctx, getItemInput)
			Expect(err).To(BeNil())
			Expect(result.Item).NotTo(BeNil())

			// Check that a node_id was stored (auto-generated for pure Matter node)
			nodeIDAttr, ok := result.Item["node_id"]
			Expect(ok).To(BeTrue(), "node_id should be stored in assoc-request")
			storedNodeID := nodeIDAttr.(*types.AttributeValueMemberS).Value
			Expect(len(storedNodeID)).To(Equal(16), "Generated node_id should be 16 hex characters")
		})

		// The device NOC is handed out at verify, while the permission to add a node to the
		// group was only ever checked at confirm. Each spec drives the real handler with a
		// fully valid Matter payload and varies only the caller's standing in the group.
		Context("device NOC permission", func() {
			joinAsSubgroupMember := func(memberID string) {
				subGroup, err := group.CreateSubGroup(rmng_context, matterGroupID, "Kitchen", nil)
				Expect(err).To(BeNil())
				_, err = group.ShareSubGroupWithTarget(rmng_context, matterGroupID, subGroup.SubGroupID, group.ShareTarget{UserID: memberID}, auth.UserInfo{})
				Expect(err).To(BeNil())
				u, _ := test_utils.SetupTestUser(ctx, memberID, memberID+"@example.com")
				uCtx := rmngctx.NewRmngContext(u)
				reqs, err := group.GetMySharingRequests(uCtx)
				Expect(err).To(BeNil())
				Expect(reqs).To(HaveLen(1))
				Expect(group.ApproveSharingRequest(uCtx, reqs[0].SharingRequestID)).To(BeNil())
			}

			joinAsSecondary := func(memberID string) {
				_, err := group.ShareGroupWithTarget(rmng_context, matterGroupID, group.ShareTarget{UserID: memberID}, utils.GroupSecondaryAccess, auth.UserInfo{})
				Expect(err).To(BeNil())
				u, _ := test_utils.SetupTestUser(ctx, memberID, memberID+"@example.com")
				uCtx := rmngctx.NewRmngContext(u)
				reqs, err := group.GetMySharingRequests(uCtx)
				Expect(err).To(BeNil())
				Expect(reqs).To(HaveLen(1))
				Expect(group.ApproveSharingRequest(uCtx, reqs[0].SharingRequestID)).To(BeNil())
			}

			// A complete, valid device-NOC verify: real CSR, nonce matching the stored challenge, well-formed attestation. Only the caller changes.
			verifyAs := func(callerID, requestID string) events.APIGatewayProxyResponse {
				const matterChallenge = "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
				storeInDynamoDBMatter(ctx, requestID, matterChallenge, callerID, matterGroupID)

				csrDER, _, err := generateTestCSR()
				Expect(err).To(BeNil())
				csrNonce, err := hex.DecodeString(matterChallenge)
				Expect(err).To(BeNil())
				nocsrElements := buildTestNOCSRElementsTLV(csrDER, csrNonce, nil)

				attestationChallenge := make([]byte, 16)
				_, err = rand.Read(attestationChallenge)
				Expect(err).To(BeNil())
				anyKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
				Expect(err).To(BeNil())
				attestationSignature, err := signAttestationData(nocsrElements, attestationChallenge, anyKey)
				Expect(err).To(BeNil())

				body, err := json.Marshal(map[string]string{
					"nocsr_elements":        hex.EncodeToString(nocsrElements),
					"attestation_challenge": hex.EncodeToString(attestationChallenge),
					"attestation_signature": hex.EncodeToString(attestationSignature),
				})
				Expect(err).To(BeNil())

				resp, err := handleVerify(ctx, events.APIGatewayProxyRequest{
					PathParameters: map[string]string{"groupId": matterGroupID, "requestId": requestID},
					Resource:       "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
					RequestContext: events.APIGatewayProxyRequestContext{
						Identity: events.APIGatewayRequestIdentity{
							CognitoIdentityID:             callerID,
							CognitoAuthenticationProvider: "https://issuer.example:" + callerID,
						},
					},
					Body: string(body),
				})
				Expect(err).To(BeNil())
				return resp
			}

			It("should refuse a device NOC to a subgroup-scoped member", func() {
				joinAsSubgroupMember("noc-sub-member")
				resp := verifyAs("noc-sub-member", "noc-req-sub")
				Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
				Expect(resp.Body).ToNot(ContainSubstring("BEGIN CERTIFICATE"))
			})

			It("should refuse a device NOC to a non-member", func() {
				test_utils.SetupTestUser(ctx, "noc-stranger", "noc-stranger@example.com")
				resp := verifyAs("noc-stranger", "noc-req-stranger")
				Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
				Expect(resp.Body).ToNot(ContainSubstring("BEGIN CERTIFICATE"))
			})

			// Deliberate: adding a node needs GroupEditNodes, which secondary access does not carry, so confirm would already have rejected this. Verify now fails at the same boundary instead of handing out a certificate that cannot be used.
			It("should refuse a device NOC to a secondary member, matching confirm", func() {
				joinAsSecondary("noc-secondary")
				resp := verifyAs("noc-secondary", "noc-req-secondary")
				Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
				Expect(resp.Body).ToNot(ContainSubstring("BEGIN CERTIFICATE"))
			})

			// The specs above seed the association request directly. This one drives both calls, so
			// the guard is exercised through the real entry point rather than a pre-seeded row.
			It("should refuse a device NOC to a stranger walking the full initiate and verify flow", func() {
				test_utils.SetupTestUser(ctx, "noc-walkin", "noc-walkin@example.com")
				identity := events.APIGatewayProxyRequestContext{
					Identity: events.APIGatewayRequestIdentity{
						CognitoIdentityID:             "noc-walkin",
						CognitoAuthenticationProvider: "https://issuer.example:noc-walkin",
					},
				}

				initResp, err := handleInitiate(ctx, events.APIGatewayProxyRequest{
					PathParameters: map[string]string{"groupId": matterGroupID},
					Resource:       "/v1/groups/{groupId}/node-assoc-requests",
					RequestContext: identity,
				})
				Expect(err).To(BeNil())
				// initiate only records the request; the standing check under test is on verify.
				Expect(initResp.StatusCode).To(Equal(http.StatusCreated), initResp.Body)

				var initBody map[string]string
				Expect(json.Unmarshal([]byte(initResp.Body), &initBody)).To(BeNil())
				Expect(initBody["challenge"]).ToNot(BeEmpty())

				csrDER, _, err := generateTestCSR()
				Expect(err).To(BeNil())
				csrNonce, err := hex.DecodeString(initBody["challenge"])
				Expect(err).To(BeNil())
				nocsrElements := buildTestNOCSRElementsTLV(csrDER, csrNonce, nil)

				attestationChallenge := make([]byte, 16)
				_, err = rand.Read(attestationChallenge)
				Expect(err).To(BeNil())
				anyKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
				Expect(err).To(BeNil())
				attestationSignature, err := signAttestationData(nocsrElements, attestationChallenge, anyKey)
				Expect(err).To(BeNil())

				body, err := json.Marshal(map[string]string{
					"nocsr_elements":        hex.EncodeToString(nocsrElements),
					"attestation_challenge": hex.EncodeToString(attestationChallenge),
					"attestation_signature": hex.EncodeToString(attestationSignature),
				})
				Expect(err).To(BeNil())

				verifyResp, err := handleVerify(ctx, events.APIGatewayProxyRequest{
					PathParameters: map[string]string{"groupId": matterGroupID, "requestId": initBody["request_id"]},
					Resource:       "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
					RequestContext: identity,
					Body:           string(body),
				})
				Expect(err).To(BeNil())
				Expect(verifyResp.StatusCode).To(Equal(http.StatusForbidden), verifyResp.Body)
				Expect(verifyResp.Body).ToNot(ContainSubstring("BEGIN CERTIFICATE"))
			})

			It("should still issue a device NOC to the primary owner", func() {
				resp := verifyAs(userID, "noc-req-owner")
				Expect(resp.StatusCode).To(Equal(http.StatusOK), resp.Body)

				var body map[string]string
				Expect(json.Unmarshal([]byte(resp.Body), &body)).To(BeNil())
				Expect(body["noc"]).To(ContainSubstring("-----BEGIN CERTIFICATE-----"))
				Expect(body["matter_node_id"]).ToNot(BeEmpty())
			})
		})

	})
})

var _ = AfterSuite(func() {
	if profile != nil {
		fmt.Fprintf(timingFile, "\n--- User Node Association (Verify) ---\n")
		profile.Print(timingFile)
		fmt.Fprintf(timingFile, "-----------------------------\n\n")
	}
	timingFile.Close()
})

var _ = Describe("handleVerify reads the transport from the certificate that verified", func() {
	const (
		userID    = "typed-cert-user"
		nodeID    = "typed-cert-node"
		requestID = "typed-cert-request"
		challenge = "0011223344556677"
	)
	var (
		ctx      context.Context
		groupID  string
		ownerCtx *rmngctx.RmngContext
	)

	// attachCert registers a self-signed certificate carrying extra in its subject on the node's thing and returns the key to answer a challenge with.
	attachCert := func(extra ...pkix.AttributeTypeAndValue) *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: nodeID, ExtraNames: extra}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		Expect(err).NotTo(HaveOccurred())
		iotMock := awscommon.GetIoTClient().(*mock.IoTClientMock)
		_, _ = iotMock.CreateThing(ctx, &iot.CreateThingInput{ThingName: aws.String(nodeID)})
		out, err := iotMock.RegisterCertificateWithoutCA(ctx, &iot.RegisterCertificateWithoutCAInput{CertificatePem: aws.String(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))), Status: "ACTIVE"})
		Expect(err).NotTo(HaveOccurred())
		_, err = iotMock.AttachThingPrincipal(ctx, &iot.AttachThingPrincipalInput{ThingName: aws.String(nodeID), Principal: out.CertificateArn})
		Expect(err).NotTo(HaveOccurred())
		return key
	}
	verify := func(key *ecdsa.PrivateKey) events.APIGatewayProxyResponse {
		hash := sha256.Sum256([]byte(challenge))
		signature, err := ecdsa.SignASN1(rand.Reader, key, hash[:])
		Expect(err).NotTo(HaveOccurred())
		Expect(storeInDynamoDB(ctx, requestID, challenge, userID, groupID)).To(Succeed())
		response, err := handleVerify(ctx, events.APIGatewayProxyRequest{
			PathParameters: map[string]string{"groupId": groupID, "requestId": requestID},
			Resource:       "/v1/groups/{groupId}/node-assoc-requests/{requestId}/verify",
			RequestContext: events.APIGatewayProxyRequestContext{Identity: events.APIGatewayRequestIdentity{CognitoIdentityID: userID, CognitoAuthenticationProvider: "https://issuer.example:" + userID}},
			Body:           `{"challenge_response":"` + hex.EncodeToString(signature) + `","node_id":"` + nodeID + `"}`,
		})
		Expect(err).NotTo(HaveOccurred())
		return response
	}
	nodeTransports := func() group_node_db.NodeTransports {
		row, err := group_node_db.NewGroupNodeDB(ownerCtx).GetGroupNode(groupID, nodeID)
		Expect(err).NotTo(HaveOccurred())
		Expect(row).NotTo(BeNil())
		return row.ToNodeTransports()
	}

	BeforeEach(func() {
		test_utils.TestSetup()
		ctx = context.Background()
		owner, _ := test_utils.SetupTestUser(ctx, userID, "typed-cert@example.com")
		ownerCtx = rmngctx.NewRmngContext(owner)
		grp, err := group.CreateGroupForUserWithOptions(ownerCtx, "Typed Cert Group", nil)
		Expect(err).NotTo(HaveOccurred())
		groupID = grp.GroupID
		DeferCleanup(test_utils.UseTransports(test_utils.FakeTransport{NoFromCloud: true}))
	})

	It("places a node whose certificate names a plugin on that plugin's transport", func() {
		key := attachCert(node.TransportAttribute("fake"))
		response := verify(key)
		Expect(response.StatusCode).To(Equal(http.StatusOK), response.Body)
		Expect(nodeTransports()).To(Equal(group_node_db.PluginNode("fake", false)))
	})

	It("answers 400 for a certificate that names two plugins", func() {
		DeferCleanup(test_utils.UseTransports(test_utils.FakeTransport{NoFromCloud: true}, test_utils.FakeTransport{TransportName: "other", NoFromCloud: true}))
		key := attachCert(node.TransportAttribute("fake"), node.TransportAttribute("other"))
		Expect(verify(key).StatusCode).To(Equal(http.StatusBadRequest))
		test_utils.AssertNodeNotInGroup(groupID, nodeID)
	})

	It("places a node with a plain certificate on its own session", func() {
		key := attachCert()
		response := verify(key)
		Expect(response.StatusCode).To(Equal(http.StatusOK), response.Body)
		Expect(nodeTransports()).To(Equal(group_node_db.MQTTNode))
	})
})

var _ = Describe("handleConfirm types a node for the plugin that pairs it", func() {
	const (
		userID       = "confirm-typing-user"
		requestID    = "confirm-typing-request"
		matterNodeID = "0123456789abcdef"
	)
	var (
		ctx      context.Context
		ownerCtx *rmngctx.RmngContext
		groupID  string
	)

	store := func(nodeID string) {
		Expect(assoc_request_db.NewAssocRequestDB(ownerCtx).StoreAssocRequest(&assoc_request_db.AssocRequestEntry{
			RequestID: requestID, UserID: userID, GroupID: groupID, IsMatterGroup: true, NodeID: nodeID, MatterNodeID: matterNodeID,
			Status: assoc_request_db.AssocStatusVerified, ExpirationTime: time.Now().Add(time.Minute).Unix(),
		})).To(Succeed())
	}
	confirm := func(body string) events.APIGatewayProxyResponse {
		response, err := handleConfirm(ctx, events.APIGatewayProxyRequest{
			PathParameters: map[string]string{"groupId": groupID, "requestId": requestID},
			Resource:       "/v1/groups/{groupId}/node-assoc-requests/{requestId}/confirm",
			RequestContext: events.APIGatewayProxyRequestContext{Identity: events.APIGatewayRequestIdentity{CognitoIdentityID: userID, CognitoAuthenticationProvider: "https://issuer.example:" + userID}},
			Body:           body,
		})
		Expect(err).NotTo(HaveOccurred())
		return response
	}
	row := func(nodeID string) *group_node_db.GroupNode {
		row, err := group_node_db.NewGroupNodeDB(ownerCtx).GetGroupNode(groupID, nodeID)
		Expect(err).NotTo(HaveOccurred())
		return row
	}
	recordTransport := func(nodeID string) string {
		sys := rmngctx.NewRmngContext(utils.NewSystemActor())
		details, err := node_details_db.NewNodeDetailsDB(sys).GetNodeDetails(nodeID)
		Expect(err).NotTo(HaveOccurred())
		if details == nil {
			return ""
		}
		return details.CloudTransport()
	}
	associatedEvents := func() []hooks.NodeAssociatedEvent {
		var out []hooks.NodeAssociatedEvent
		for _, call := range awscommon.GetLambdaClient().(*mock.LambdaMock).InvokeCalls {
			if *call.FunctionName == "rmng-fake-node-associated-hook" && call.InvocationType == lambdatypes.InvocationTypeEvent {
				var event hooks.NodeAssociatedEvent
				Expect(json.Unmarshal(call.Payload, &event)).To(Succeed())
				out = append(out, event)
			}
		}
		return out
	}

	BeforeEach(func() {
		test_utils.TestSetup()
		ctx = context.Background()
		owner, _ := test_utils.SetupTestUser(ctx, userID, "confirm-typing@example.com")
		ownerCtx = rmngctx.NewRmngContext(owner)
		grp, err := group.CreateGroupForUserWithOptions(ownerCtx, "Confirm Typing Group", nil)
		Expect(err).NotTo(HaveOccurred())
		groupID = grp.GroupID
		DeferCleanup(test_utils.UseTransports(
			test_utils.FakeTransport{Subscribed: []transport.Hook{transport.HookNodeAssociated, transport.HookNodeLeftGroup}},
			test_utils.FakeTransport{TransportName: "radio", NoFromCloud: true},
		))
		awscommon.GetLambdaClient().(*mock.LambdaMock).InvokeCalls = nil
		for _, functionName := range []string{"rmng-fake-node-associated-hook", "rmng-addon-node-associated-hook"} {
			mock.LambdaHandlerMap[functionName] = func(context.Context, []byte) ([]byte, error) { return nil, nil }
			DeferCleanup(func() { delete(mock.LambdaHandlerMap, functionName) })
		}
	})

	It("types a pure Matter node for the module named in cloud_transport and tells the module", func() {
		store(matterNodeID)
		response := confirm(`{"cloud_transport":"fake"}`)
		Expect(response.StatusCode).To(Equal(http.StatusOK), response.Body)
		Expect(recordTransport(matterNodeID)).To(Equal("fake"))
		Expect(row(matterNodeID).ToNodeTransports()).To(Equal(group_node_db.PluginNode("fake", true)))
		events := associatedEvents()
		Expect(events).To(HaveLen(1))
		Expect(events[0].MatterNodeID).To(Equal(matterNodeID))
		Expect(events[0].GroupID).To(Equal(groupID))
	})

	It("ignores the capabilities list an app sends, as main did", func() {
		store(matterNodeID)
		response := confirm(`{"capabilities":["matter","fake"]}`)
		Expect(response.StatusCode).To(Equal(http.StatusOK), response.Body)
		Expect(recordTransport(matterNodeID)).To(Equal("matter_bridge"))
		Expect(row(matterNodeID).ToNodeTransports()).To(Equal(group_node_db.PureMatterNode))
	})

	DescribeTable("refuses a cloud_transport that names no module confirm can set, with 400, and places nothing",
		func(name string) {
			store(matterNodeID)
			response := confirm(`{"cloud_transport":"` + name + `"}`)
			Expect(response.StatusCode).To(Equal(http.StatusBadRequest), response.Body)
			test_utils.AssertNodeNotInGroup(groupID, matterNodeID)
		},
		Entry("no deployed hook", "light"),
		Entry("a built-in transport", "mqtt"),
		Entry("matter, which confirm always adds", "matter"),
		Entry("a misspelt module", "customm"),
		Entry("a name no plugin may have", "Not-A-Name"),
		Entry("a registered plugin with no deployed hook", "radio"),
	)

	It("leaves a pure Matter node that names no plugin as none", func() {
		store(matterNodeID)
		Expect(confirm(`{}`).StatusCode).To(Equal(http.StatusOK))
		Expect(recordTransport(matterNodeID)).To(Equal("matter_bridge"))
		Expect(row(matterNodeID).ToNodeTransports()).To(Equal(group_node_db.PureMatterNode))
	})

	It("types a pure Matter node that was confirmed earlier without a plugin", func() {
		store(matterNodeID)
		Expect(confirm(`{}`).StatusCode).To(Equal(http.StatusOK))
		store(matterNodeID)
		response := confirm(`{"cloud_transport":"fake"}`)
		Expect(response.StatusCode).To(Equal(http.StatusOK), response.Body)
		Expect(recordTransport(matterNodeID)).To(Equal("fake"))
		Expect(row(matterNodeID).ToNodeTransports()).To(Equal(group_node_db.PluginNode("fake", true)))
	})

	It("takes a plugin core does not link, as an add-on's, by its deployed hook", func() {
		store(matterNodeID)
		response := confirm(`{"cloud_transport":"addon"}`)
		Expect(response.StatusCode).To(Equal(http.StatusOK), response.Body)
		Expect(recordTransport(matterNodeID)).To(Equal("addon"))
		Expect(row(matterNodeID).ToNodeTransports()).To(Equal(group_node_db.PluginNode("addon", true)))
	})

	It("refuses a node already on another plugin's transport with 403 and keeps the request", func() {
		sys := rmngctx.NewRmngContext(utils.NewSystemActor())
		sys.SetAllow(utils.NodeAdminAdd, matterNodeID)
		Expect(node_details_db.NewNodeDetailsDB(sys).ClaimForCloudTransportAsRead(matterNodeID, "radio", nil)).To(Succeed())
		store(matterNodeID)
		Expect(confirm(`{"cloud_transport":"fake"}`).StatusCode).To(Equal(http.StatusForbidden))
		entry, err := assoc_request_db.NewAssocRequestDB(ownerCtx).GetAssocRequestByID(requestID)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry).NotTo(BeNil())
		test_utils.AssertNodeNotInGroup(groupID, matterNodeID)
		Expect(recordTransport(matterNodeID)).To(Equal("radio"))
	})

	It("types a registered device on the fabric for the module named in cloud_transport, its verify having proved it holds the device", func() {
		store("registered-node")
		sys := rmngctx.NewRmngContext(utils.NewSystemActor())
		Expect(node_details_db.NewNodeDetailsDB(sys).AddNode(node_details_db.NewNodeDetails("registered-node", transport.TransportMQTT, nil, nil))).To(Succeed())
		response := confirm(`{"cloud_transport":"fake"}`)
		Expect(response.StatusCode).To(Equal(http.StatusOK), response.Body)
		Expect(recordTransport("registered-node")).To(Equal("fake"))
		Expect(row("registered-node").ToNodeTransports()).To(Equal(group_node_db.PluginNode("fake", true)))
		Expect(associatedEvents()).To(HaveLen(1))
	})

	It("refuses a registered device that a register hook gave a role with 403 and keeps the request", func() {
		store("registered-node")
		sys := rmngctx.NewRmngContext(utils.NewSystemActor())
		Expect(node_details_db.NewNodeDetailsDB(sys).AddNode(node_details_db.NewNodeDetails("registered-node", transport.TransportMQTT, []string{"bridge"}, nil))).To(Succeed())
		Expect(confirm(`{"cloud_transport":"fake"}`).StatusCode).To(Equal(http.StatusForbidden))
		Expect(recordTransport("registered-node")).To(Equal("mqtt"))
		Expect(associatedEvents()).To(BeEmpty())
	})

	It("confirms a registered device on the fabric that names no module", func() {
		store("registered-node")
		response := confirm(`{}`)
		Expect(response.StatusCode).To(Equal(http.StatusOK), response.Body)
		Expect(row("registered-node").ToNodeTransports()).To(Equal(group_node_db.MQTTMatterNode))
	})

	It("refuses a body that is not JSON with 400 and places nothing", func() {
		store(matterNodeID)
		Expect(confirm(`{"cloud_transport":`).StatusCode).To(Equal(http.StatusBadRequest))
		test_utils.AssertNodeNotInGroup(groupID, matterNodeID)
	})
})
