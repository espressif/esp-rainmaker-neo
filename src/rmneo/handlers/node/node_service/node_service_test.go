// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodb_types "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/user_group_db"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/schedule"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/timeseries"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	"github.com/aws/aws-lambda-go/events"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestNodeService(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Node Service Suite")
}

var _ = Describe("NodeService", func() {
	var (
		testUser   *user.User
		testNodeID string
		testCtx    context.Context
		request    events.APIGatewayProxyRequest
		groupID    string
	)

	lightConfig := map[string]interface{}{
		"devices": []interface{}{map[string]interface{}{
			"id": "Light",
			"params": []interface{}{
				map[string]interface{}{"id": "Power", "type": "esp.param.power", "data_type": "bool"},
				map[string]interface{}{"id": "Name", "type": "esp.param.name", "data_type": "string"},
			},
		}},
		"services": []interface{}{map[string]interface{}{
			"id":     "Time",
			"params": []interface{}{map[string]interface{}{"id": "TZ", "type": "esp.param.tz", "data_type": "string"}},
		}},
		"info": map[string]interface{}{"fw_version": "1.0"},
	}
	storedConfigOf := func(nodeID string) interface{} {
		details, err := node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor())).GetNodeDetails(nodeID)
		Expect(err).To(BeNil())
		if details == nil {
			return nil
		}
		data, err := details.GetServiceData("config")
		Expect(err).To(BeNil())
		return data
	}
	storedConfig := func() interface{} { return storedConfigOf(testNodeID) }
	// swapDynamoDB routes DynamoDB calls through wrap until the spec ends.
	swapDynamoDB := func(wrap func(awscommon.DynamoDBClientInterface) awscommon.DynamoDBClientInterface) {
		original := awscommon.GetDynamoDBClient()
		awscommon.SetDynamoDBClient(wrap(original))
		DeferCleanup(func() { awscommon.SetDynamoDBClient(original) })
	}
	// seedPluginNodeIn places a plugin node: its record typed, its row in the group.
	seedPluginNodeIn := func(group, nodeID, transport string) {
		sysCtx := rmngctx.NewRmngContext(utils.NewSystemActor())
		Expect(node_details_db.NewNodeDetailsDB(sysCtx).ClaimForCloudTransportAsRead(nodeID, transport, nil)).To(Succeed())
		Expect(group_node_db.NewGroupNodeDB(sysCtx).AddNode(group, nodeID, group_node_db.PluginNode(transport, false), nil)).To(Succeed())
	}

	BeforeEach(func() {
		// Initialize service registry and register services
		service.Initialize()
		schedule.Register()
		config.Register()

		// Setup test environment
		test_utils.TestSetup()
		DeferCleanup(test_utils.UseTransports(test_utils.FakeTransport{NoFromCloud: true, UserWrites: transport.UserDirectWrite{Config: true, Params: true}, Subscribed: []transport.Hook{transport.HookNodeConfigUploaded}}))

		testNodeID = "test-node-id"
		groupID = "test-group-id"
		testCtx = context.Background()

		// Set up user using helper function
		testUser, _ = test_utils.SetupTestUser(testCtx, "test-user-id", "test-user@example.com")
		testUser.Permissions.SetAllow(utils.NodeGet.String(), testNodeID)
		testUser.Permissions.SetAllow(utils.NodePutConfig.String(), testNodeID)
		testUser.Permissions.SetAllow(utils.NodeDeleteConfig.String(), testNodeID)

		// Setup API Gateway request
		request = events.APIGatewayProxyRequest{
			HTTPMethod: "GET",
			Resource:   "/v1/groups/{groupId}/nodes/{nodeId}/{serviceName}",
			PathParameters: map[string]string{
				"groupId":     groupID,
				"nodeId":      testNodeID,
				"serviceName": "schedule",
			},
			RequestContext: events.APIGatewayProxyRequestContext{
				Identity: events.APIGatewayRequestIdentity{
					CognitoIdentityID:             testUser.GetID(),
					CognitoAuthenticationProvider: "https://issuer.example:" + testUser.GetID(),
				},
			},
		}

		// Setup group access
		groupData := &group.GroupInDB{
			GroupID:    groupID,
			GroupName:  "Test Group",
			SubGroupID: "NONE",
		}
		groupDB := group_db.NewGroupDB(rmngctx.NewRmngContext(testUser))
		err := groupDB.CreateGroupWithCapabilities(groupID, groupData.GroupName, nil, nil)
		Expect(err).To(BeNil())

		// Map user to group
		userGroupDB := user_group_db.NewUserGroupDB(rmngctx.NewRmngContext(testUser))
		err = userGroupDB.CreateUserGroup(groupID)
		Expect(err).To(BeNil())

		// Map node to group
		test_utils.ManuallyAddNodeToGroup(testCtx, groupID, testNodeID)
	})

	It("should successfully get schedule data", func() {
		// Setup test data
		scheduleData := map[string]interface{}{
			"schedule": map[string]interface{}{
				"Schedules": []interface{}{
					map[string]interface{}{
						"id":      "schedule-1",
						"name":    "Morning Schedule",
						"enabled": true,
					},
				},
			},
		}

		// Store test data
		rmngCtx := rmngctx.NewRmngContext(testUser)
		nodeDetailsDB := node_details_db.NewNodeDetailsDB(rmngCtx)
		_, err := nodeDetailsDB.UpdateServiceDataWithVersion(testNodeID, "schedule", scheduleData)
		Expect(err).To(BeNil())

		// Make request
		response, err := HandleRequest(testCtx, request)
		Expect(err).To(BeNil())
		Expect(response.StatusCode).To(Equal(http.StatusOK))

		// Verify response
		var responseData map[string]interface{}
		err = json.Unmarshal([]byte(response.Body), &responseData)
		Expect(err).To(BeNil())
		Expect(responseData).To(HaveKey("schedules"))
	})

	It("should fail when user doesn't have access to the group", func() {
		// Setup test data with a different group
		request.PathParameters["groupId"] = "unauthorized-group-id"

		// Make request
		response, err := HandleRequest(testCtx, request)
		Expect(err).To(BeNil())
		Expect(response.StatusCode).To(Equal(http.StatusForbidden))

		// Verify response
		var responseData map[string]interface{}
		err = json.Unmarshal([]byte(response.Body), &responseData)
		Expect(err).To(BeNil())
		Expect(responseData).To(HaveKey("message"))
		Expect(responseData["message"]).To(Equal("You don't have access to this group"))
	})

	Context("as a controller signing with its credential-provider credentials", func() {
		const controllerID = "node-service-controller"
		var deviceRequest events.APIGatewayProxyRequest

		BeforeEach(func() {
			test_utils.ManuallyAddNodeToGroup(testCtx, groupID, controllerID)
			Expect(node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(testUser)).UpdateServiceDataWithVersion(testNodeID, "schedule", map[string]interface{}{"schedule": map[string]interface{}{}})).Error().To(Succeed())

			deviceRequest = request
			deviceRequest.RequestContext.Identity = test_utils.DeviceIdentity(controllerID)
		})

		It("reads a node of the group it belongs to", func() {
			response, err := HandleRequest(testCtx, deviceRequest)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusOK))
		})

		It("is refused once moved to another group, with the same credentials", func() {
			mover := rmngctx.NewRmngContext(user.NewUser("mover"))
			mover.SetAllow(utils.NodeEditGroups, controllerID)
			mover.SetAllow(utils.GroupEditNodes, "another-group-id")
			mover.SetAllow(utils.NodeGet, controllerID)
			_, err := group.AddNode(mover, "another-group-id", controllerID, group_node_db.MQTTNode)
			Expect(err).To(BeNil())

			response, err := HandleRequest(testCtx, deviceRequest)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
		})

		It("keeps access when the group's users change, as on an ownership transfer", func() {
			owner := rmngctx.NewRmngContext(testUser)
			owner.SetAllow(utils.GroupDelete, groupID)
			Expect(user_group_db.NewUserGroupDB(owner).DeleteUserGroupByGroupID(groupID)).To(Succeed())
			Expect(user_group_db.NewUserGroupDB(rmngctx.NewRmngContext(user.NewUser("new-owner"))).CreateUserGroup(groupID)).To(Succeed())

			response, err := HandleRequest(testCtx, deviceRequest)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusOK))
		})
	})

	It("should successfully update schedule data", func() {
		// API contract uses snake_case "schedules". The schedule service translates this to the firmware key "Schedules" before storage.
		scheduleData := map[string]interface{}{
			"schedules": []interface{}{
				map[string]interface{}{
					"id":      "schedule-1",
					"name":    "Morning Schedule",
					"enabled": true,
				},
			},
		}

		// Convert schedule data to JSON
		scheduleJSON, err := json.Marshal(scheduleData)
		Expect(err).To(BeNil())

		// Setup PUT request
		putRequest := request
		putRequest.HTTPMethod = "PUT"
		putRequest.Body = string(scheduleJSON)

		// Make request
		response, err := HandleRequest(testCtx, putRequest)
		Expect(err).To(BeNil())
		Expect(response.StatusCode).To(Equal(http.StatusOK))

		// Verify response
		var responseData map[string]interface{}
		err = json.Unmarshal([]byte(response.Body), &responseData)
		Expect(err).To(BeNil())
		Expect(responseData).To(HaveKey("message"))
		Expect(responseData["message"]).To(Equal("success"))

		// Verify data was stored
		nodeDetailsDB := node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(testUser))
		nd, err := nodeDetailsDB.GetNodeDetails(testNodeID)
		Expect(err).To(BeNil())
		Expect(nd).ToNot(BeNil())
		// Storage uses the firmware-shape key "Schedules"; the schedule service translates from the API "schedules" key on the way in.
		storedScheduleData, err := nd.GetServiceData("schedule")
		Expect(err).To(BeNil())
		Expect(storedScheduleData).To(Equal(map[string]interface{}{
			"Schedules": scheduleData["schedules"],
		}))
	})

	It("should fail to update schedule data with invalid JSON", func() {
		// Setup PUT request with invalid JSON
		putRequest := request
		putRequest.HTTPMethod = "PUT"
		putRequest.Body = "invalid json"

		// Make request
		response, err := HandleRequest(testCtx, putRequest)
		Expect(err).To(BeNil())
		Expect(response.StatusCode).To(Equal(http.StatusBadRequest))

		// Verify response
		var responseData map[string]interface{}
		err = json.Unmarshal([]byte(response.Body), &responseData)
		Expect(err).To(BeNil())
		Expect(responseData).To(HaveKey("message"))
		Expect(responseData["message"]).To(Equal("Invalid request payload"))
	})

	It("should successfully delete schedule data", func() {
		// Setup DELETE request
		deleteRequest := request
		deleteRequest.HTTPMethod = "DELETE"

		// Make request
		response, err := HandleRequest(testCtx, deleteRequest)
		Expect(err).To(BeNil())
		Expect(response.StatusCode).To(Equal(http.StatusOK))

		// Verify response
		var responseData map[string]interface{}
		err = json.Unmarshal([]byte(response.Body), &responseData)
		Expect(err).To(BeNil())
		Expect(responseData).To(HaveKey("message"))
		Expect(responseData["message"]).To(Equal("success"))

		// Verify data was deleted
		nodeDetailsDB := node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(testUser))
		nd, err := nodeDetailsDB.GetNodeDetails(testNodeID)
		Expect(err).To(BeNil())
		Expect(nd).ToNot(BeNil())
		deletedScheduleData, err := nd.GetServiceData("schedule")
		Expect(err).To(BeNil())
		Expect(deletedScheduleData).To(BeNil())
	})

	Context("generic service route with serviceName timeseries", func() {
		BeforeEach(func() {
			// Registered so a 404 proves the route rejects timeseries, not that the registry lacks it.
			timeseries.Register()
			request.PathParameters["serviceName"] = "timeseries"
		})

		DescribeTable("returns 404 like an unknown service",
			func(method string) {
				request.HTTPMethod = method
				request.Body = "{}"

				response, err := HandleRequest(testCtx, request)
				Expect(err).To(BeNil())
				Expect(response.StatusCode).To(Equal(http.StatusNotFound))

				var responseData map[string]interface{}
				Expect(json.Unmarshal([]byte(response.Body), &responseData)).To(Succeed())
				Expect(responseData["message"]).To(Equal("service not found: timeseries"))
			},
			Entry("GET", "GET"),
			Entry("PUT", "PUT"),
			Entry("DELETE", "DELETE"),
		)
	})

	Context("config service PUT", func() {
		var putConfigRequest events.APIGatewayProxyRequest

		validMatterConfigJSON := func() string {
			body, err := json.Marshal(map[string]interface{}{
				"data_model": "default",
				"info": map[string]interface{}{
					"name":       "Living Room Light",
					"type":       "pure_matter",
					"fw_version": "1.0",
					"model":      "Matter",
				},
				"devices": []interface{}{
					map[string]interface{}{
						"id":      "Light-EP1",
						"type":    "esp.device.lightbulb",
						"primary": "Power",
						"params": []interface{}{
							map[string]interface{}{
								"id":         "Power",
								"type":       "esp.param.power",
								"data_type":  "bool",
								"properties": []interface{}{"read", "write"},
								"ui_type":    "esp.ui.toggle",
							},
						},
					},
				},
			})
			Expect(err).To(BeNil())
			return string(body)
		}

		BeforeEach(func() {
			putConfigRequest = request
			putConfigRequest.HTTPMethod = "PUT"
			putConfigRequest.PathParameters["serviceName"] = "config"
			putConfigRequest.Body = validMatterConfigJSON()
		})

		It("returns 200 when writing config for a pure Matter node", func() {
			test_utils.ManuallyAddLegacyNodeToGroup(testCtx, groupID, testNodeID, transport.TransportMatter)

			response, err := HandleRequest(testCtx, putConfigRequest)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusOK))
		})

		It("returns 403 for a RainMaker (non-pure-matter) node", func() {
			test_utils.ManuallyAddLegacyNodeToGroup(testCtx, groupID, testNodeID, "rmng")

			response, err := HandleRequest(testCtx, putConfigRequest)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
		})

		It("gates on the node's row in the caller's group, not on the by-node-id index", func() {
			test_utils.ManuallyAddLegacyNodeToGroup(testCtx, groupID, testNodeID, transport.TransportMatter)
			db := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
			db.ProfileReset()
			index := &nodeIndexQueries{}
			swapDynamoDB(func(client awscommon.DynamoDBClientInterface) awscommon.DynamoDBClientInterface {
				index.DynamoDBClientInterface = client
				return index
			})

			response, err := HandleRequest(testCtx, putConfigRequest)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusOK), response.Body)
			Expect(storedConfig()).NotTo(BeNil())
			Expect(index.count).To(BeZero())
			Expect(db.ProfileGet().Accesses[group_node_db.GroupDeviceMappingTable].ReadCount).To(Equal(1), "the access check's read of the node's row")
		})

		It("refuses a node the listing still shows once its row has left the group, storing nothing", func() {
			test_utils.ManuallyAddLegacyNodeToGroup(testCtx, groupID, testNodeID, transport.TransportMatter)
			swapDynamoDB(func(client awscommon.DynamoDBClientInterface) awscommon.DynamoDBClientInterface {
				return rowGone{DynamoDBClientInterface: client}
			})

			response, err := HandleRequest(testCtx, putConfigRequest)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusForbidden), response.Body)
			Expect(storedConfig()).To(BeNil())
		})

		Context("for a plugin node", func() {
			var lambdaMock *mock.LambdaMock

			putLightConfig := func() events.APIGatewayProxyResponse {
				raw, err := json.Marshal(lightConfig)
				Expect(err).To(BeNil())
				putConfigRequest.Body = string(raw)
				response, err := HandleRequest(testCtx, putConfigRequest)
				Expect(err).To(BeNil())
				return response
			}

			BeforeEach(func() {
				lambdaMock = awscommon.GetLambdaClient().(*mock.LambdaMock)
				lambdaMock.InvokeCalls = nil
			})

			It("returns 403 for a plugin node of another group, storing nothing", func() {
				otherGroupID, otherNodeID := "other-group-id", "node-in-other-group"
				seedPluginNodeIn(otherGroupID, otherNodeID, "fake")
				putConfigRequest.PathParameters["nodeId"] = otherNodeID

				response := putLightConfig()
				Expect(response.StatusCode).To(Equal(http.StatusForbidden), response.Body)
				Expect(storedConfigOf(otherNodeID)).To(BeNil())
			})

			Context("in the caller's group", func() {
				BeforeEach(func() { seedPluginNodeIn(groupID, testNodeID, "fake") })

				It("stores the body exactly as sent and fires the hook", func() {
					db := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
					db.ProfileReset()

					response := putLightConfig()
					Expect(response.StatusCode).To(Equal(http.StatusOK), response.Body)
					profile := db.ProfileGet()
					Expect(profile.Accesses[group_node_db.GroupDeviceMappingTable].ReadCount).To(Equal(1), "the access check's read of the node's row")
					Expect(profile.Accesses[node_details_db.NodeDetailsTable].ReadCount).To(BeZero())
					Expect(storedConfig()).To(Equal(lightConfig))
					Expect(lambdaMock.InvokeCalls).To(HaveLen(1))
				})

				DescribeTable("returns 403 and stores nothing for a member who is not the group's primary user",
					func(accessType utils.GroupAccessType) {
						member, _ := test_utils.SetupTestUser(testCtx, "member-user-id", "member@example.com")
						member.Permissions.SetAllow(utils.NodeGet.String(), testNodeID)
						member.Permissions.SetAllow(utils.NodePutConfig.String(), testNodeID)
						_, err := awscommon.GetDynamoDBClient().PutItem(testCtx, &dynamodb.PutItemInput{
							TableName: aws.String(user_group_db.UserGroupMappingTable),
							Item: map[string]dynamodb_types.AttributeValue{
								"user_id":     &dynamodb_types.AttributeValueMemberS{Value: member.GetID()},
								"group_id":    &dynamodb_types.AttributeValueMemberS{Value: groupID},
								"access_type": &dynamodb_types.AttributeValueMemberS{Value: string(accessType)},
							},
						})
						Expect(err).To(BeNil())
						memberCtx := rmngctx.NewRmngContext(member)
						row, err := group.GetUserNodeAccess(memberCtx, groupID, testNodeID)
						Expect(err).To(BeNil())

						response := utils.APIErrorRespJSON(config.NewConfigService().Put(memberCtx, testNodeID, lightConfig, row))
						Expect(response.StatusCode).To(Equal(http.StatusForbidden))
						Expect(response.Body).To(ContainSubstring("Only the group's primary user can write this node's config"))
						Expect(storedConfig()).To(BeNil())
					},
					Entry("secondary user of the whole group", utils.GroupSecondaryAccess),
				)

				It("returns 500 with the config stored when the hook cannot be invoked, so the app repeats the PUT", func() {
					lambdaMock.InvokeError = errors.New("TooManyRequestsException")
					DeferCleanup(func() { lambdaMock.InvokeError = nil })

					response := putLightConfig()
					Expect(response.StatusCode).To(Equal(http.StatusInternalServerError), response.Body)
					Expect(storedConfig()).To(Equal(lightConfig))
				})
			})
		})
	})

	It("serves no PUT .../params", func() {
		putParamsRequest := request
		putParamsRequest.HTTPMethod = "PUT"
		putParamsRequest.PathParameters["serviceName"] = "params"
		putParamsRequest.Body = `{"Light": {"Power": false}}`
		response, err := HandleRequest(testCtx, putParamsRequest)
		Expect(err).To(BeNil())
		Expect(response.StatusCode).NotTo(Equal(http.StatusOK), response.Body)
		Expect(awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock).Shadows[testNodeID]).To(BeEmpty())
	})
})

// nodeIndexQueries counts the Queries on the group rows' by-node-id index and answers each with no items, as an index that has not caught up with an association.
type nodeIndexQueries struct {
	awscommon.DynamoDBClientInterface
	count int
}

func (n *nodeIndexQueries) Query(ctx context.Context, params *dynamodb.QueryInput, optFns ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if aws.ToString(params.IndexName) == group_node_db.GroupDeviceMappingByNodeIDIndex {
		n.count++
		return &dynamodb.QueryOutput{}, nil
	}
	return n.DynamoDBClientInterface.Query(ctx, params, optFns...)
}

// rowGone answers every consistent GetItem on the group rows with no item, as after the node moved out while the group's listing still showed it.
type rowGone struct {
	awscommon.DynamoDBClientInterface
}

func (r rowGone) GetItem(ctx context.Context, params *dynamodb.GetItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if aws.ToString(params.TableName) == group_node_db.GroupDeviceMappingTable {
		return &dynamodb.GetItemOutput{}, nil
	}
	return r.DynamoDBClientInterface.GetItem(ctx, params, optFns...)
}
