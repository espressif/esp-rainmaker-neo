// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	mcpserver "mcp-server"

	mcptools "github.com/espressif/esp-rainmaker-neo/src/mcp/tools"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/jwtutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils/oidc"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	"github.com/aws/aws-lambda-go/events"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var (
	timingFile *os.File
)

var _ = BeforeSuite(func() {
	var err error
	timingFile, err = test_utils.CreateCommonSummaryFile("mcp_tests.txt")
	Expect(err).NotTo(HaveOccurred(), "Failed to create timing summary file")
})

// httpReq builds an APIGatewayV2HTTPRequest with the given method and path.
func httpReq(method, path string) events.APIGatewayV2HTTPRequest {
	return events.APIGatewayV2HTTPRequest{
		RawPath: path,
		RequestContext: events.APIGatewayV2HTTPRequestContext{
			HTTP: events.APIGatewayV2HTTPRequestContextHTTPDescription{
				Method: method,
			},
		},
	}
}

func makeJSONRPCRequest(method string, params interface{}) string {
	req := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
	}
	if params != nil {
		paramsBytes, _ := json.Marshal(params)
		req["params"] = json.RawMessage(paramsBytes)
	}
	body, _ := json.Marshal(req)
	return string(body)
}

func mockAuthSuccess(userID string) func() {
	original := createServerAuth
	createServerAuth = func() mcpserver.Authenticator {
		return func(ctx context.Context, request events.APIGatewayV2HTTPRequest) (mcpserver.UserContext, error) {
			newUser := user.NewUser(userID)
			rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, newUser)
			return &rmngUserContext{rmngCtx}, nil
		}
	}
	return func() { createServerAuth = original }
}

// callTool invokes a tool over the full JSON-RPC path and returns the tool result. A tool
// failure is a successful JSON-RPC response carrying isError, so this asserts only that the
// transport worked; whether the tool itself succeeded is the caller's assertion.
func callTool(server *mcpserver.Server, ctx context.Context, toolName string, args map[string]interface{}, token string) mcpserver.ToolCallResult {
	params := map[string]interface{}{
		"name":      toolName,
		"arguments": args,
	}
	request := httpReq("POST", "/v1/mcp")
	request.Body = makeJSONRPCRequest("tools/call", params)
	request.Headers = map[string]string{"Authorization": "Bearer " + token}

	response, err := server.HandleRequest(ctx, request)
	Expect(err).To(BeNil())
	Expect(response.StatusCode).To(Equal(http.StatusOK))

	var rpcResp mcpserver.JSONRPCResponse
	err = json.Unmarshal([]byte(response.Body), &rpcResp)
	Expect(err).To(BeNil())
	Expect(rpcResp.Error).To(BeNil(), "Unexpected JSON-RPC error: %v", rpcResp.Error)

	resultBytes, _ := json.Marshal(rpcResp.Result)
	var toolResult mcpserver.ToolCallResult
	err = json.Unmarshal(resultBytes, &toolResult)
	Expect(err).To(BeNil())
	Expect(toolResult.Content).To(HaveLen(1))

	return toolResult
}

// callToolSuccess calls a tool and returns its text content, asserting the tool succeeded.
func callToolSuccess(server *mcpserver.Server, ctx context.Context, toolName string, args map[string]interface{}, token string) string {
	result := callTool(server, ctx, toolName, args, token)
	Expect(result.IsError).To(BeFalse(), "Unexpected tool error: %s", result.Content[0].Text)
	return result.Content[0].Text
}

// callToolError calls a tool and returns the message the model would see, asserting the tool
// reported a failure rather than a protocol error.
func callToolError(server *mcpserver.Server, ctx context.Context, toolName string, args map[string]interface{}, token string) string {
	result := callTool(server, ctx, toolName, args, token)
	Expect(result.IsError).To(BeTrue(), "Expected a tool error, got: %s", result.Content[0].Text)
	return result.Content[0].Text
}

// deviceRows unmarshals a list_devices response into its device rows.
func deviceRows(text string) []map[string]interface{} {
	var payload struct {
		Count   int                      `json:"count"`
		Devices []map[string]interface{} `json:"devices"`
	}
	Expect(json.Unmarshal([]byte(text), &payload)).To(Succeed())
	Expect(payload.Count).To(Equal(len(payload.Devices)))
	return payload.Devices
}

// devicePageResult is a list_devices response with its paging fields.
type devicePageResult struct {
	Total   *int                     `json:"total"`
	Count   int                      `json:"count"`
	NextKey string                   `json:"next_key"`
	Devices []map[string]interface{} `json:"devices"`
}

// devicePage unmarshals a whole list_devices response, paging fields included.
func devicePage(text string) devicePageResult {
	var page devicePageResult
	Expect(json.Unmarshal([]byte(text), &page)).To(Succeed())
	Expect(page.Count).To(Equal(len(page.Devices)))
	return page
}

// nodeIDsOf lists the node ids of device rows in the order they were returned.
func nodeIDsOf(devices []map[string]interface{}) []string {
	ids := make([]string, 0, len(devices))
	for _, device := range devices {
		ids = append(ids, device["node_id"].(string))
	}
	return ids
}

// groupRows unmarshals a list_groups response into its group rows.
func groupRows(text string) []mcptools.GroupInfo {
	var payload struct {
		Count  int                  `json:"count"`
		Groups []mcptools.GroupInfo `json:"groups"`
	}
	Expect(json.Unmarshal([]byte(text), &payload)).To(Succeed())
	Expect(payload.Count).To(Equal(len(payload.Groups)))
	return payload.Groups
}

// scheduleRows unmarshals a list_schedules response into its schedule entries.
func scheduleRows(text string) []map[string]interface{} {
	var payload struct {
		Count     int                      `json:"count"`
		Schedules []map[string]interface{} `json:"schedules"`
	}
	Expect(json.Unmarshal([]byte(text), &payload)).To(Succeed())
	Expect(payload.Count).To(Equal(len(payload.Schedules)))
	return payload.Schedules
}

func mockAuthFailure(errMsg string) func() {
	original := createServerAuth
	createServerAuth = func() mcpserver.Authenticator {
		return func(ctx context.Context, request events.APIGatewayV2HTTPRequest) (mcpserver.UserContext, error) {
			return nil, fmt.Errorf("%s", errMsg)
		}
	}
	return func() { createServerAuth = original }
}

// expectUnauthorized asserts a tools/list call with the given bearer token is rejected as 401.
func expectUnauthorized(server *mcpserver.Server, ctx context.Context, token string) {
	request := httpReq("POST", "/v1/mcp")
	request.Body = makeJSONRPCRequest("tools/list", nil)
	request.Headers = map[string]string{"Authorization": "Bearer " + token}

	response, err := server.HandleRequest(ctx, request)
	Expect(err).To(BeNil())
	Expect(response.StatusCode).To(Equal(http.StatusUnauthorized))

	var rpcResp mcpserver.JSONRPCResponse
	err = json.Unmarshal([]byte(response.Body), &rpcResp)
	Expect(err).To(BeNil())
	Expect(rpcResp.Error).ToNot(BeNil())
	Expect(rpcResp.Error.Code).To(Equal(-32001))
}

var _ = Describe("MCP Main", func() {
	var (
		ctx    context.Context
		userID string
		server *mcpserver.Server
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		userID = "test-user-id"
		ctx = context.Background()
		test_utils.SetupTestUser(ctx, userID, "test-user@example.com")

		server = createServer()
	})

	Describe("GET /v1/mcp - Authentication Required", func() {
		It("returns 401", func() {
			request := httpReq("GET", "/v1/mcp")

			response, err := server.HandleRequest(ctx, request)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusUnauthorized))
		})
	})

	Describe("POST /v1/mcp - MCP JSON-RPC", func() {
		Describe("initialize", func() {
			It("returns 401 without Bearer token to trigger OAuth discovery", func() {
				request := httpReq("POST", "/v1/mcp")
				request.Body = makeJSONRPCRequest("initialize", nil)

				response, err := server.HandleRequest(ctx, request)
				Expect(err).To(BeNil())
				Expect(response.StatusCode).To(Equal(http.StatusUnauthorized))

				var rpcResp mcpserver.JSONRPCResponse
				err = json.Unmarshal([]byte(response.Body), &rpcResp)
				Expect(err).To(BeNil())
				Expect(rpcResp.Error).ToNot(BeNil())
				Expect(rpcResp.Error.Code).To(Equal(-32001))
			})

			It("returns server info and capabilities with Bearer token", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				request := httpReq("POST", "/v1/mcp")
				request.Body = makeJSONRPCRequest("initialize", nil)
				request.Headers = map[string]string{"Authorization": "Bearer test-token"}

				response, err := server.HandleRequest(ctx, request)
				Expect(err).To(BeNil())
				Expect(response.StatusCode).To(Equal(http.StatusOK))

				var rpcResp mcpserver.JSONRPCResponse
				err = json.Unmarshal([]byte(response.Body), &rpcResp)
				Expect(err).To(BeNil())
				Expect(rpcResp.Error).To(BeNil())
				Expect(rpcResp.JSONRPC).To(Equal("2.0"))

				resultBytes, _ := json.Marshal(rpcResp.Result)
				var initResult mcpserver.InitializeResult
				err = json.Unmarshal(resultBytes, &initResult)
				Expect(err).To(BeNil())
				Expect(initResult.ProtocolVersion).To(Equal("2025-03-26"))
				Expect(initResult.ServerInfo.Name).To(Equal("rainmaker-mcp"))
				Expect(initResult.ServerInfo.Version).To(Equal("1.0.0"))
				Expect(initResult.Capabilities.Tools).ToNot(BeNil())
			})
		})

		Describe("notifications/initialized", func() {
			It("returns 200 with Bearer token", func() {
				request := httpReq("POST", "/v1/mcp")
				request.Body = makeJSONRPCRequest("notifications/initialized", nil)
				request.Headers = map[string]string{"Authorization": "Bearer test-token"}

				response, err := server.HandleRequest(ctx, request)
				Expect(err).To(BeNil())
				Expect(response.StatusCode).To(Equal(http.StatusOK))
			})
		})

		Describe("tools/list", func() {
			It("returns the whole tool surface when authenticated", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				request := httpReq("POST", "/v1/mcp")
				request.Body = makeJSONRPCRequest("tools/list", nil)
				request.Headers = map[string]string{"Authorization": "Bearer test-token"}

				response, err := server.HandleRequest(ctx, request)
				Expect(err).To(BeNil())
				Expect(response.StatusCode).To(Equal(http.StatusOK))

				var rpcResp mcpserver.JSONRPCResponse
				err = json.Unmarshal([]byte(response.Body), &rpcResp)
				Expect(err).To(BeNil())
				Expect(rpcResp.Error).To(BeNil())

				resultBytes, _ := json.Marshal(rpcResp.Result)
				var toolsList struct {
					Tools []mcpserver.Tool `json:"tools"`
				}
				err = json.Unmarshal(resultBytes, &toolsList)
				Expect(err).To(BeNil())
				toolNames := make([]string, len(toolsList.Tools))
				for i, t := range toolsList.Tools {
					toolNames[i] = t.Name
					// A tool the model cannot tell apart from its siblings is worse than no tool,
					// and an empty schema type breaks strict MCP clients.
					Expect(t.Description).NotTo(BeEmpty(), "tool %s has no description", t.Name)
					Expect(t.InputSchema.Type).To(Equal("object"))
				}
				Expect(toolNames).To(ConsistOf("list_devices", "list_groups", "list_schedules", "set_params", "set_schedule"))
			})

			It("returns 401 when unauthenticated", func() {
				restore := mockAuthFailure("missing Authorization header")
				defer restore()
				server = createServer()

				request := httpReq("POST", "/v1/mcp")
				request.Body = makeJSONRPCRequest("tools/list", nil)

				response, err := server.HandleRequest(ctx, request)
				Expect(err).To(BeNil())
				Expect(response.StatusCode).To(Equal(http.StatusUnauthorized))

				var rpcResp mcpserver.JSONRPCResponse
				err = json.Unmarshal([]byte(response.Body), &rpcResp)
				Expect(err).To(BeNil())
				Expect(rpcResp.Error).ToNot(BeNil())
				Expect(rpcResp.Error.Code).To(Equal(-32001))
			})
		})

		Describe("tools/call list_groups", func() {
			It("returns the caller's groups with device counts", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				testUser := user.NewUser(userID)
				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, testUser)

				group1, err := group.CreateGroupForUserWithOptions(rmngCtx, "Test Group 1", nil)
				Expect(err).To(BeNil())
				group2, err := group.CreateGroupForUserWithOptions(rmngCtx, "Test Group 2", nil)
				Expect(err).To(BeNil())

				groups := groupRows(callToolSuccess(server, ctx, "list_groups", map[string]interface{}{}, "test-token"))
				Expect(groups).To(HaveLen(2))
				Expect([]string{groups[0].GroupID, groups[1].GroupID}).To(ConsistOf(group1.GroupID, group2.GroupID))
			})

			It("counts devices and lists node ids only when asked", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Counting Group", nil)
				Expect(err).To(BeNil())
				nodeID := "counted-node"
				Expect(rmngCtx.SetAllow(utils.NodeAll, nodeID)).To(Succeed())
				_, err = group.AddNode(rmngCtx, grp.GroupID, nodeID, group_node_db.MQTTNode)
				Expect(err).To(BeNil())

				groups := groupRows(callToolSuccess(server, ctx, "list_groups", map[string]interface{}{}, "test-token"))
				Expect(groups).To(HaveLen(1))
				Expect(groups[0].DeviceCount).To(Equal(1))
				Expect(groups[0].NodeIDs).To(BeEmpty(), "node ids must stay opt-in")

				withDevices := groupRows(callToolSuccess(server, ctx, "list_groups",
					map[string]interface{}{"include_devices": true}, "test-token"))
				Expect(withDevices[0].NodeIDs).To(ConsistOf(nodeID))
			})

			It("always reports subgroups, empty included", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				_, err := group.CreateGroupForUserWithOptions(rmngCtx, "Roomless Home", nil)
				Expect(err).To(BeNil())

				text := callToolSuccess(server, ctx, "list_groups", map[string]interface{}{}, "test-token")

				// Asserted on the wire, not the decoded struct: an omitted key and an empty array
				// decode alike, and the whole point is that the key reaches the model.
				var payload struct {
					Groups []map[string]interface{} `json:"groups"`
				}
				Expect(json.Unmarshal([]byte(text), &payload)).To(Succeed())
				Expect(payload.Groups).To(HaveLen(1))
				Expect(payload.Groups[0]).To(HaveKey("subgroups"), "a home with no rooms must still say so")
				Expect(payload.Groups[0]["subgroups"]).To(BeEmpty())
			})

			It("filters by group name, ignoring case", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				wanted, err := group.CreateGroupForUserWithOptions(rmngCtx, "Beach House", nil)
				Expect(err).To(BeNil())
				_, err = group.CreateGroupForUserWithOptions(rmngCtx, "City Flat", nil)
				Expect(err).To(BeNil())

				groups := groupRows(callToolSuccess(server, ctx, "list_groups",
					map[string]interface{}{"group_name": "beach house"}, "test-token"))
				Expect(groups).To(HaveLen(1))
				Expect(groups[0].GroupID).To(Equal(wanted.GroupID))
			})

			It("reports an unknown group name as a tool error", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				message := callToolError(server, ctx, "list_groups",
					map[string]interface{}{"group_name": "No Such Home"}, "test-token")
				Expect(message).To(ContainSubstring("No Such Home"))
			})

			It("refuses group_id and group_name together", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				message := callToolError(server, ctx, "list_groups",
					map[string]interface{}{"group_id": "g1", "group_name": "Home"}, "test-token")
				Expect(message).To(ContainSubstring("not both"))
			})
		})

		Describe("tools/call list_devices", func() {
			It("returns placement and live state in one row", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Devices Group", nil)
				Expect(err).To(BeNil())

				nodeID := "test-node-devices"
				Expect(rmngCtx.SetAllow(utils.NodeAll, nodeID)).To(Succeed())
				_, err = group.AddNode(rmngCtx, grp.GroupID, nodeID, group_node_db.MQTTNode)
				Expect(err).To(BeNil())

				online := true
				test_utils.SetupShadow(nodeID, node.IoTNodeShadow{
					State: &node.ShadowState{
						Reported: &node.ReportedOrDesiredShadow{
							Online: &online,
							Params: map[string]interface{}{
								"Light":  map[string]interface{}{"Name": "Reading Lamp", "Power": true, "Brightness": 75},
								"Switch": map[string]interface{}{"Power": false},
							},
						},
					},
				}, group_node_db.NodesGroups{Group: grp.GroupID, SubGroups: []string{}})

				devices := deviceRows(callToolSuccess(server, ctx, "list_devices", map[string]interface{}{}, "test-token"))
				Expect(devices).To(HaveLen(1))
				Expect(devices[0]["node_id"]).To(Equal(nodeID))
				Expect(devices[0]["group_id"]).To(Equal(grp.GroupID))
				Expect(devices[0]["group_name"]).To(Equal("Devices Group"))
				Expect(devices[0]["connected"]).To(BeTrue())
				Expect(devices[0]["params"]).To(HaveKey("Light"))
			})

			It("lists a node that has never reported, rather than failing the call", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Silent Node Group", nil)
				Expect(err).To(BeNil())
				nodeID := "test-node-no-shadow"
				Expect(rmngCtx.SetAllow(utils.NodeAll, nodeID)).To(Succeed())
				_, err = group.AddNode(rmngCtx, grp.GroupID, nodeID, group_node_db.MQTTNode)
				Expect(err).To(BeNil())

				devices := deviceRows(callToolSuccess(server, ctx, "list_devices", map[string]interface{}{}, "test-token"))
				Expect(devices).To(HaveLen(1))
				Expect(devices[0]["node_id"]).To(Equal(nodeID))
				Expect(devices[0]["connected"]).To(BeFalse())
			})

			It("matches a device by the Name parameter its user sees", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Named Devices Group", nil)
				Expect(err).To(BeNil())

				for nodeID, deviceName := range map[string]string{"node-lamp": "Reading Lamp", "node-fan": "Ceiling Fan"} {
					Expect(rmngCtx.SetAllow(utils.NodeAll, nodeID)).To(Succeed())
					_, err = group.AddNode(rmngCtx, grp.GroupID, nodeID, group_node_db.MQTTNode)
					Expect(err).To(BeNil())
					test_utils.SetupShadow(nodeID, node.IoTNodeShadow{
						State: &node.ShadowState{Reported: &node.ReportedOrDesiredShadow{
							Params: map[string]interface{}{"Light": map[string]interface{}{"Name": deviceName}},
						}},
					}, group_node_db.NodesGroups{Group: grp.GroupID, SubGroups: []string{}})
				}

				devices := deviceRows(callToolSuccess(server, ctx, "list_devices",
					map[string]interface{}{"name": "reading"}, "test-token"))
				Expect(devices).To(HaveLen(1))
				Expect(devices[0]["node_id"]).To(Equal("node-lamp"))
			})

			It("returns an empty list, not an error, when nothing matches", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Empty Match Group", nil)
				Expect(err).To(BeNil())
				nodeID := "unmatched-node"
				Expect(rmngCtx.SetAllow(utils.NodeAll, nodeID)).To(Succeed())
				_, err = group.AddNode(rmngCtx, grp.GroupID, nodeID, group_node_db.MQTTNode)
				Expect(err).To(BeNil())

				devices := deviceRows(callToolSuccess(server, ctx, "list_devices",
					map[string]interface{}{"name": "nothing-like-this"}, "test-token"))
				Expect(devices).To(BeEmpty())
			})

			It("returns only the requested fields", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Projection Group", nil)
				Expect(err).To(BeNil())
				nodeID := "projected-node"
				Expect(rmngCtx.SetAllow(utils.NodeAll, nodeID)).To(Succeed())
				_, err = group.AddNode(rmngCtx, grp.GroupID, nodeID, group_node_db.MQTTNode)
				Expect(err).To(BeNil())
				test_utils.SetupShadow(nodeID, node.IoTNodeShadow{
					State: &node.ShadowState{Reported: &node.ReportedOrDesiredShadow{
						Params: map[string]interface{}{"Light": map[string]interface{}{"Power": true, "Brightness": 40}},
					}},
				}, group_node_db.NodesGroups{Group: grp.GroupID, SubGroups: []string{}})

				devices := deviceRows(callToolSuccess(server, ctx, "list_devices",
					map[string]interface{}{"fields": "node_id,params.Light.Power"}, "test-token"))
				Expect(devices).To(HaveLen(1))
				Expect(devices[0]).To(HaveLen(2))
				Expect(devices[0]["node_id"]).To(Equal(nodeID))
				Expect(devices[0]["params.Light.Power"]).To(BeTrue())
			})

			Describe("paging", func() {
				var (
					rmngCtx       *rmngctx.RmngContext
					iotDataClient *mock.IoTDataPlaneMock
				)

				// addDevices puts reporting nodes in one group. Each reports its user-visible name
				// plus padding bytes, so a test can make rows as large as it needs.
				addDevices := func(groupID string, padding int, nameByNode map[string]string) {
					for nodeID, deviceName := range nameByNode {
						Expect(rmngCtx.SetAllow(utils.NodeAll, nodeID)).To(Succeed())
						_, err := group.AddNode(rmngCtx, groupID, nodeID, group_node_db.MQTTNode)
						Expect(err).To(BeNil())
						test_utils.SetupShadow(nodeID, node.IoTNodeShadow{
							State: &node.ShadowState{Reported: &node.ReportedOrDesiredShadow{
								Params: map[string]interface{}{"Light": map[string]interface{}{
									"Name": deviceName, "Notes": strings.Repeat("x", padding),
								}},
							}},
						}, group_node_db.NodesGroups{Group: groupID, SubGroups: []string{}})
					}
				}

				// listPage calls list_devices and records the shadows it read, which is the per-device
				// cost a page is meant to bound.
				listPage := func(args map[string]interface{}) (devicePageResult, []string) {
					iotDataClient.GetThingShadowCalls = nil
					page := devicePage(callToolSuccess(server, ctx, "list_devices", args, "test-token"))
					return page, iotDataClient.GetThingShadowCalls
				}

				BeforeEach(func() {
					restore := mockAuthSuccess(userID)
					DeferCleanup(restore)
					server = createServer()
					rmngCtx = rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
					iotDataClient = awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
				})

				It("walks every device in node id order, reading only the devices each page returns", func() {
					grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Paged Home", nil)
					Expect(err).To(BeNil())
					addDevices(grp.GroupID, 0, map[string]string{
						"node-p1": "Lamp 1", "node-p2": "Lamp 2", "node-p3": "Fan", "node-p4": "Lamp 4", "node-p5": "Heater",
					})

					first, reads := listPage(map[string]interface{}{"page_size": 2})
					Expect(nodeIDsOf(first.Devices)).To(Equal([]string{"node-p1", "node-p2"}))
					Expect(first.Total).To(HaveValue(Equal(5)))
					Expect(first.NextKey).To(Equal("node-p3"))
					Expect(reads).To(ConsistOf("node-p1", "node-p2"))

					second, reads := listPage(map[string]interface{}{"page_size": 2, "start_key": first.NextKey})
					Expect(nodeIDsOf(second.Devices)).To(Equal([]string{"node-p3", "node-p4"}))
					Expect(second.NextKey).To(Equal("node-p5"))
					Expect(reads).To(ConsistOf("node-p3", "node-p4"))

					last, reads := listPage(map[string]interface{}{"page_size": 2, "start_key": second.NextKey})
					Expect(nodeIDsOf(last.Devices)).To(Equal([]string{"node-p5"}))
					Expect(last.NextKey).To(BeEmpty())
					Expect(last.Total).To(HaveValue(Equal(5)))
					Expect(reads).To(ConsistOf("node-p5"))
				})

				It("puts the paging fields before the rows, so a truncated reply still carries them", func() {
					grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Ordered Home", nil)
					Expect(err).To(BeNil())
					addDevices(grp.GroupID, 0, map[string]string{"node-o1": "One", "node-o2": "Two"})

					text := callToolSuccess(server, ctx, "list_devices", map[string]interface{}{"page_size": 1}, "test-token")
					Expect(strings.Index(text, `"next_key"`)).To(BeNumerically("<", strings.Index(text, `"devices"`)))
					Expect(strings.Index(text, `"total"`)).To(BeNumerically("<", strings.Index(text, `"devices"`)))
				})

				It("resumes from the next device when the start_key device has gone", func() {
					grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Shrinking Home", nil)
					Expect(err).To(BeNil())
					addDevices(grp.GroupID, 0, map[string]string{"node-s1": "One", "node-s3": "Three"})

					page, _ := listPage(map[string]interface{}{"start_key": "node-s2"})
					Expect(nodeIDsOf(page.Devices)).To(Equal([]string{"node-s3"}))
				})

				It("accepts page_size as a quoted number and clamps one above the maximum", func() {
					grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Quoted Home", nil)
					Expect(err).To(BeNil())
					addDevices(grp.GroupID, 0, map[string]string{"node-q1": "One", "node-q2": "Two", "node-q3": "Three"})

					page, _ := listPage(map[string]interface{}{"page_size": "2"})
					Expect(page.Devices).To(HaveLen(2))

					page, _ = listPage(map[string]interface{}{"page_size": 500})
					Expect(page.Devices).To(HaveLen(3))
					Expect(page.NextKey).To(BeEmpty())

					message := callToolError(server, ctx, "list_devices", map[string]interface{}{"page_size": "lots"}, "test-token")
					Expect(message).To(ContainSubstring("whole number"))
				})

				It("ends a page at the byte budget but always returns at least one device", func() {
					grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Large Rows Home", nil)
					Expect(err).To(BeNil())
					addDevices(grp.GroupID, 30<<10, map[string]string{"node-l1": "One", "node-l2": "Two"})

					first, _ := listPage(map[string]interface{}{})
					Expect(nodeIDsOf(first.Devices)).To(Equal([]string{"node-l1"}))
					Expect(first.NextKey).To(Equal("node-l2"))

					second, _ := listPage(map[string]interface{}{"start_key": first.NextKey})
					Expect(nodeIDsOf(second.Devices)).To(Equal([]string{"node-l2"}))
					Expect(second.NextKey).To(BeEmpty())
				})

				It("stops reading once a filtered page is full, and leaves out a total it does not know", func() {
					grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Filtered Home", nil)
					Expect(err).To(BeNil())
					addDevices(grp.GroupID, 0, map[string]string{
						"node-f1": "Lamp 1", "node-f2": "Fan", "node-f3": "Lamp 3", "node-f4": "Lamp 4", "node-f5": "Lamp 5",
					})

					page, reads := listPage(map[string]interface{}{"name": "lamp", "page_size": 2})
					Expect(nodeIDsOf(page.Devices)).To(Equal([]string{"node-f1", "node-f3"}))
					Expect(page.Total).To(BeNil())
					Expect(page.NextKey).To(Equal("node-f4"))
					Expect(reads).To(ConsistOf("node-f1", "node-f2", "node-f3"))

					whole, _ := listPage(map[string]interface{}{"name": "lamp"})
					Expect(whole.Devices).To(HaveLen(4))
					Expect(whole.Total).To(HaveValue(Equal(4)))
				})

				It("returns compact summary rows that still carry the ids and the set_params key", func() {
					grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Summary Home", nil)
					Expect(err).To(BeNil())
					nodeID := "node-summary"
					Expect(rmngCtx.SetAllow(utils.NodeAll, nodeID)).To(Succeed())
					_, err = group.AddNode(rmngCtx, grp.GroupID, nodeID, group_node_db.MQTTNode)
					Expect(err).To(BeNil())
					seedNodeConfig(ctx, nodeID)
					test_utils.SetupShadow(nodeID, node.IoTNodeShadow{
						State: &node.ShadowState{Reported: &node.ReportedOrDesiredShadow{
							Params: map[string]interface{}{"Colour Light": map[string]interface{}{"Name": "Desk Lamp", "Power": true}},
						}},
					}, group_node_db.NodesGroups{Group: grp.GroupID, SubGroups: []string{}})

					page, _ := listPage(map[string]interface{}{"detail": "summary"})
					Expect(page.Devices).To(HaveLen(1))
					Expect(page.Devices[0]).To(Equal(map[string]interface{}{
						"node_id":   nodeID,
						"group_id":  grp.GroupID,
						"name":      "Desk Lamp",
						"device":    "Colour Light",
						"connected": false,
					}))
				})

				It("rejects an unknown detail with the values it accepts", func() {
					message := callToolError(server, ctx, "list_devices", map[string]interface{}{"detail": "everything"}, "test-token")
					Expect(message).To(ContainSubstring(`"full"`))
					Expect(message).To(ContainSubstring(`"summary"`))
				})
			})

			It("does not reveal another user's device", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				otherCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser("other-user-id"))
				test_utils.SetupTestUser(ctx, "other-user-id", "other-user@example.com")
				otherGroup, err := group.CreateGroupForUserWithOptions(otherCtx, "Someone Else's Home", nil)
				Expect(err).To(BeNil())
				Expect(otherCtx.SetAllow(utils.NodeAll, "foreign-node")).To(Succeed())
				_, err = group.AddNode(otherCtx, otherGroup.GroupID, "foreign-node", group_node_db.MQTTNode)
				Expect(err).To(BeNil())

				devices := deviceRows(callToolSuccess(server, ctx, "list_devices", map[string]interface{}{}, "test-token"))
				Expect(devices).To(BeEmpty())

				message := callToolError(server, ctx, "list_devices",
					map[string]interface{}{"node_id": "foreign-node"}, "test-token")
				Expect(message).To(ContainSubstring("foreign-node"))
			})

			It("reports an inaccessible group as a tool error", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				message := callToolError(server, ctx, "list_devices",
					map[string]interface{}{"group_id": "nonexistent-group"}, "test-token")
				Expect(message).To(ContainSubstring("nonexistent-group"))
			})
		})

		Describe("tools/call set_params", func() {
			It("publishes params to the node's desired shadow", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Set Params Group", nil)
				Expect(err).To(BeNil())

				nodeID := "test-node-set-params"
				Expect(rmngCtx.SetAllow(utils.NodeAll, nodeID)).To(Succeed())
				_, err = group.AddNode(rmngCtx, grp.GroupID, nodeID, group_node_db.MQTTNode)
				Expect(err).To(BeNil())

				setParams := map[string]interface{}{
					"Light": map[string]interface{}{"Power": true, "Brightness": 100},
				}
				text := callToolSuccess(server, ctx, "set_params", map[string]interface{}{
					"group_id": grp.GroupID,
					"node_id":  nodeID,
					"params":   setParams,
				}, "test-token")

				var result mcptools.SetParamsResult
				Expect(json.Unmarshal([]byte(text), &result)).To(Succeed())
				Expect(result).To(Equal(mcptools.SetParamsResult{
					Requested: 1, Succeeded: 1, Failed: 0,
					Results: []mcptools.NodeResult{{NodeID: nodeID, Success: true}},
				}))

				iotDataClient := awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
				Expect(iotDataClient.PublishCalls).To(HaveLen(1))
				Expect(*iotDataClient.PublishCalls[0].Topic).To(ContainSubstring(nodeID))
				Expect(iotDataClient.PublishCalls[0].Payload).To(MatchJSON(`{
					"Light": {"Power": true, "Brightness": 100}
				}`))
			})

			It("applies the same params to every node in a comma-separated list", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Multi Node Group", nil)
				Expect(err).To(BeNil())
				for _, nodeID := range []string{"multi-node-a", "multi-node-b"} {
					Expect(rmngCtx.SetAllow(utils.NodeAll, nodeID)).To(Succeed())
					_, err = group.AddNode(rmngCtx, grp.GroupID, nodeID, group_node_db.MQTTNode)
					Expect(err).To(BeNil())
				}

				text := callToolSuccess(server, ctx, "set_params", map[string]interface{}{
					"group_id": grp.GroupID,
					"node_id":  "multi-node-a, multi-node-b",
					"params":   map[string]interface{}{"Light": map[string]interface{}{"Power": false}},
				}, "test-token")

				var result mcptools.SetParamsResult
				Expect(json.Unmarshal([]byte(text), &result)).To(Succeed())
				Expect(result.Requested).To(Equal(2))
				Expect(result.Succeeded).To(Equal(2))
				Expect(result.Failed).To(BeZero())
				// The writes run concurrently, so the report has to be re-ordered back to the
				// caller's list or the model cannot line results up with what it asked for.
				Expect(result.Results).To(Equal([]mcptools.NodeResult{
					{NodeID: "multi-node-a", Success: true},
					{NodeID: "multi-node-b", Success: true},
				}))

				iotDataClient := awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
				Expect(iotDataClient.PublishCalls).To(HaveLen(2))
			})

			It("reports the foreign node and still writes the caller's own", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Partial Failure Group", nil)
				Expect(err).To(BeNil())
				ownNode := "own-node"
				Expect(rmngCtx.SetAllow(utils.NodeAll, ownNode)).To(Succeed())
				_, err = group.AddNode(rmngCtx, grp.GroupID, ownNode, group_node_db.MQTTNode)
				Expect(err).To(BeNil())

				text := callToolSuccess(server, ctx, "set_params", map[string]interface{}{
					"group_id": grp.GroupID,
					"node_id":  ownNode + ",someone-elses-node",
					"params":   map[string]interface{}{"Light": map[string]interface{}{"Power": true}},
				}, "test-token")

				var result mcptools.SetParamsResult
				Expect(json.Unmarshal([]byte(text), &result)).To(Succeed())
				Expect(result.Succeeded).To(Equal(1))
				Expect(result.Failed).To(Equal(1))

				// The foreign node must not be published to, whatever the summary says.
				iotDataClient := awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
				Expect(iotDataClient.PublishCalls).To(HaveLen(1))
				Expect(*iotDataClient.PublishCalls[0].Topic).To(ContainSubstring(ownNode))
			})

			It("tells the caller which identifier is missing", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				withoutGroup := callToolError(server, ctx, "set_params", map[string]interface{}{
					"node_id": "some-node",
					"params":  map[string]interface{}{"Light": map[string]interface{}{"Power": true}},
				}, "test-token")
				Expect(withoutGroup).To(ContainSubstring("group_id is required"))

				withoutParams := callToolError(server, ctx, "set_params", map[string]interface{}{
					"group_id": "some-group",
					"node_id":  "some-node",
				}, "test-token")
				Expect(withoutParams).To(ContainSubstring("params is required"))
			})

			It("refuses a parameter the device never declared, and publishes nothing", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Validated Group", nil)
				Expect(err).To(BeNil())
				configuredNode := "configured-node"
				Expect(rmngCtx.SetAllow(utils.NodeAll, configuredNode)).To(Succeed())
				_, err = group.AddNode(rmngCtx, grp.GroupID, configuredNode, group_node_db.MQTTNode)
				Expect(err).To(BeNil())
				seedNodeConfig(ctx, configuredNode)

				// The hallucination the tool description was written to prevent and could not:
				// before this was validated the cloud published it and reported success.
				message := callToolError(server, ctx, "set_params", map[string]interface{}{
					"group_id": grp.GroupID,
					"node_id":  configuredNode,
					"params":   map[string]interface{}{"OTA": map[string]interface{}{"Trigger": true}},
				}, "test-token")
				Expect(message).To(ContainSubstring("no device or service named"))
				Expect(message).To(ContainSubstring("Colour Light"))
				Expect(message).To(ContainSubstring("Nothing was changed"))

				iotDataClient := awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
				Expect(iotDataClient.PublishCalls).To(BeEmpty())
			})

			It("names the parameter the device actually has when the model guesses", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Hue Group", nil)
				Expect(err).To(BeNil())
				configuredNode := "hue-node"
				Expect(rmngCtx.SetAllow(utils.NodeAll, configuredNode)).To(Succeed())
				_, err = group.AddNode(rmngCtx, grp.GroupID, configuredNode, group_node_db.MQTTNode)
				Expect(err).To(BeNil())
				seedNodeConfig(ctx, configuredNode)

				// "Hue" is the obvious name and the wrong one: this device calls it "H".
				message := callToolError(server, ctx, "set_params", map[string]interface{}{
					"group_id": grp.GroupID,
					"node_id":  configuredNode,
					"params":   map[string]interface{}{"Colour Light": map[string]interface{}{"Hue": 120}},
				}, "test-token")
				Expect(message).To(ContainSubstring(`"Hue" is not a parameter`))
				Expect(message).To(ContainSubstring("H (int 0-360, hue)"))

				iotDataClient := awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
				Expect(iotDataClient.PublishCalls).To(BeEmpty())
			})

			It("still writes a device whose config declares the parameter", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Valid Write Group", nil)
				Expect(err).To(BeNil())
				configuredNode := "valid-write-node"
				Expect(rmngCtx.SetAllow(utils.NodeAll, configuredNode)).To(Succeed())
				_, err = group.AddNode(rmngCtx, grp.GroupID, configuredNode, group_node_db.MQTTNode)
				Expect(err).To(BeNil())
				seedNodeConfig(ctx, configuredNode)

				text := callToolSuccess(server, ctx, "set_params", map[string]interface{}{
					"group_id": grp.GroupID,
					"node_id":  configuredNode,
					"params": map[string]interface{}{
						"Colour Light": map[string]interface{}{"Power": true, "H": 120},
					},
				}, "test-token")

				var result mcptools.SetParamsResult
				Expect(json.Unmarshal([]byte(text), &result)).To(Succeed())
				Expect(result.Succeeded).To(Equal(1))

				iotDataClient := awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
				Expect(iotDataClient.PublishCalls).To(HaveLen(1))
			})

			It("costs a known number of DynamoDB reads and exactly one publish", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Access Count Group", nil)
				Expect(err).To(BeNil())
				countedNode := "counted-node"
				Expect(rmngCtx.SetAllow(utils.NodeAll, countedNode)).To(Succeed())
				_, err = group.AddNode(rmngCtx, grp.GroupID, countedNode, group_node_db.MQTTNode)
				Expect(err).To(BeNil())
				seedNodeConfig(ctx, countedNode)

				dbMock := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
				iotDataClient := awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
				// Reset after the setup above, so only the tool call itself is measured.
				dbMock.ProfileReset()
				iotDataClient.PublishCalls = nil

				text := callToolSuccess(server, ctx, "set_params", map[string]interface{}{
					"group_id": grp.GroupID,
					"node_id":  countedNode,
					"params":   map[string]interface{}{"Colour Light": map[string]interface{}{"Power": true}},
				}, "test-token")
				var result mcptools.SetParamsResult
				Expect(json.Unmarshal([]byte(text), &result)).To(Succeed())
				Expect(result.Succeeded).To(Equal(1))

				// One accepted write on one node, in one group with no subgroups. The shape is
				// 2 + 2N reads for N nodes:
				//
				//   once per call, whatever the node count
				//     1  Query   rmng-user-group-assoc   caller's access, and the permission grant
				//     2  Query   rmng-groups             the group itself, read by ListGroupForUser
				//   once per node
				//     3  GetItem rmng-group-node-assoc   is this node in the group, and where it sits
				//     4  GetItem rmng-nodes              the config the write is checked against
				//
				// Asserted rather than described because the per-call and per-node halves are easy
				// to confuse: moving read 1 or 2 back inside the fan-out would still pass every
				// other test in this file while costing 2N reads instead of 2.
				profile := dbMock.ProfileGet()
				readCnt, writeCnt := profile.TotalCounts()
				Expect(readCnt).To(Equal(4))
				Expect(writeCnt).To(BeZero(), "setting params must not write to DynamoDB")
				Expect(iotDataClient.PublishCalls).To(HaveLen(1))
			})

			It("resolves the group once however many nodes the call names", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Fanout Count Group", nil)
				Expect(err).To(BeNil())
				nodes := []string{"fanout-node-a", "fanout-node-b"}
				for _, nodeID := range nodes {
					Expect(rmngCtx.SetAllow(utils.NodeAll, nodeID)).To(Succeed())
					_, err = group.AddNode(rmngCtx, grp.GroupID, nodeID, group_node_db.MQTTNode)
					Expect(err).To(BeNil())
					seedNodeConfig(ctx, nodeID)
				}

				dbMock := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
				iotDataClient := awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
				dbMock.ProfileReset()
				iotDataClient.PublishCalls = nil

				text := callToolSuccess(server, ctx, "set_params", map[string]interface{}{
					"group_id": grp.GroupID,
					"node_id":  strings.Join(nodes, ","),
					"params":   map[string]interface{}{"Colour Light": map[string]interface{}{"Power": true}},
				}, "test-token")
				var result mcptools.SetParamsResult
				Expect(json.Unmarshal([]byte(text), &result)).To(Succeed())
				Expect(result.Succeeded).To(Equal(2))

				// 2 + 2N, so six for two nodes — not eight. This is the assertion that keeps the
				// group resolution out of the fan-out: both nodes are in the same group, and
				// re-reading it per node is invisible in every functional test.
				profile := dbMock.ProfileGet()
				readCnt, writeCnt := profile.TotalCounts()
				Expect(readCnt).To(Equal(6))
				Expect(writeCnt).To(BeZero())
				Expect(iotDataClient.PublishCalls).To(HaveLen(2))
			})

			It("costs one read more than authorization and no publish when it rejects", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Rejected Count Group", nil)
				Expect(err).To(BeNil())
				countedNode := "rejected-count-node"
				Expect(rmngCtx.SetAllow(utils.NodeAll, countedNode)).To(Succeed())
				_, err = group.AddNode(rmngCtx, grp.GroupID, countedNode, group_node_db.MQTTNode)
				Expect(err).To(BeNil())
				seedNodeConfig(ctx, countedNode)

				dbMock := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
				iotDataClient := awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
				dbMock.ProfileReset()
				iotDataClient.PublishCalls = nil

				message := callToolError(server, ctx, "set_params", map[string]interface{}{
					"group_id": grp.GroupID,
					"node_id":  countedNode,
					"params":   map[string]interface{}{"Colour Light": map[string]interface{}{"Hue": 1}},
				}, "test-token")
				Expect(message).To(ContainSubstring("not a parameter"))

				// The same four reads as an accepted write: the config read is what makes the
				// refusal possible, and nothing after it reads anything. Rejecting therefore costs
				// exactly what succeeding costs, minus the publish — so a model that gets the
				// parameter name wrong is no more expensive to serve than one that gets it right.
				profile := dbMock.ProfileGet()
				readCnt, writeCnt := profile.TotalCounts()
				Expect(readCnt).To(Equal(4))
				Expect(writeCnt).To(BeZero())
				Expect(iotDataClient.PublishCalls).To(BeEmpty())
			})

			It("fails the whole call when no node could be written", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				message := callToolError(server, ctx, "set_params", map[string]interface{}{
					"group_id": "nonexistent-group",
					"node_id":  "unknown-node",
					"params":   map[string]interface{}{"Light": map[string]interface{}{"Power": true}},
				}, "test-token")
				Expect(message).To(ContainSubstring("unknown-node"))

				iotDataClient := awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
				Expect(iotDataClient.PublishCalls).To(BeEmpty())
			})
		})

		Describe("tools/call list_schedules and set_schedule", func() {
			var (
				rmngCtx *rmngctx.RmngContext
				groupID string
				nodeID  string
			)

			BeforeEach(func() {
				restore := mockAuthSuccess(userID)
				DeferCleanup(restore)
				server = createServer()

				rmngCtx = rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))
				grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "Schedule Group", nil)
				Expect(err).To(BeNil())
				groupID = grp.GroupID

				nodeID = "test-node-schedules"
				Expect(rmngCtx.SetAllow(utils.NodeAll, nodeID)).To(Succeed())
				_, err = group.AddNode(rmngCtx, groupID, nodeID, group_node_db.MQTTNode)
				Expect(err).To(BeNil())
			})

			addMorningSchedule := func() map[string]interface{} {
				text := callToolSuccess(server, ctx, "set_schedule", map[string]interface{}{
					"group_id":  groupID,
					"node_id":   nodeID,
					"operation": "add",
					"name":      "Morning Lights",
					"triggers":  []interface{}{map[string]interface{}{"time": "07:00", "days": "weekdays"}},
					"action":    map[string]interface{}{"Light": map[string]interface{}{"Power": true}},
				}, "test-token")

				var payload struct {
					Schedule map[string]interface{} `json:"schedule"`
				}
				Expect(json.Unmarshal([]byte(text), &payload)).To(Succeed())
				return payload.Schedule
			}

			It("adds a schedule, converting the trigger to the device's form", func() {
				created := addMorningSchedule()
				Expect(created["name"]).To(Equal("Morning Lights"))
				Expect(created["enabled"]).To(BeTrue())
				Expect(created["id"]).NotTo(BeEmpty())

				triggers, ok := created["triggers"].([]interface{})
				Expect(ok).To(BeTrue())
				Expect(triggers).To(HaveLen(1))
				// 07:00 is 420 minutes past midnight; weekdays is Mon-Fri = 1+2+4+8+16.
				Expect(triggers[0]).To(Equal(map[string]interface{}{"m": float64(420), "d": float64(31)}))
			})

			It("lists the schedules stored on the node", func() {
				created := addMorningSchedule()

				schedules := scheduleRows(callToolSuccess(server, ctx, "list_schedules",
					map[string]interface{}{"group_id": groupID, "node_id": nodeID}, "test-token"))
				Expect(schedules).To(HaveLen(1))
				Expect(schedules[0]["id"]).To(Equal(created["id"]))
				Expect(schedules[0]["name"]).To(Equal("Morning Lights"))
			})

			It("returns an empty list for a node with no schedules", func() {
				schedules := scheduleRows(callToolSuccess(server, ctx, "list_schedules",
					map[string]interface{}{"group_id": groupID, "node_id": nodeID}, "test-token"))
				Expect(schedules).To(BeEmpty())
			})

			It("edits only the fields it is given", func() {
				created := addMorningSchedule()

				callToolSuccess(server, ctx, "set_schedule", map[string]interface{}{
					"group_id":    groupID,
					"node_id":     nodeID,
					"operation":   "edit",
					"schedule_id": created["id"],
					"triggers":    []interface{}{map[string]interface{}{"time": "07:30", "days": "daily"}},
				}, "test-token")

				schedules := scheduleRows(callToolSuccess(server, ctx, "list_schedules",
					map[string]interface{}{"group_id": groupID, "node_id": nodeID}, "test-token"))
				Expect(schedules).To(HaveLen(1))
				Expect(schedules[0]["name"]).To(Equal("Morning Lights"), "an edit must not clear untouched fields")
				Expect(schedules[0]["action"]).To(Equal(map[string]interface{}{"Light": map[string]interface{}{"Power": true}}))
				Expect(schedules[0]["triggers"]).To(Equal([]interface{}{
					map[string]interface{}{"m": float64(450), "d": float64(127)},
				}))
			})

			It("disables and re-enables a schedule", func() {
				created := addMorningSchedule()

				callToolSuccess(server, ctx, "set_schedule", map[string]interface{}{
					"group_id": groupID, "node_id": nodeID,
					"operation": "disable", "schedule_id": created["id"],
				}, "test-token")
				schedules := scheduleRows(callToolSuccess(server, ctx, "list_schedules",
					map[string]interface{}{"group_id": groupID, "node_id": nodeID}, "test-token"))
				Expect(schedules[0]["enabled"]).To(BeFalse())

				callToolSuccess(server, ctx, "set_schedule", map[string]interface{}{
					"group_id": groupID, "node_id": nodeID,
					"operation": "enable", "schedule_id": created["id"],
				}, "test-token")
				schedules = scheduleRows(callToolSuccess(server, ctx, "list_schedules",
					map[string]interface{}{"group_id": groupID, "node_id": nodeID}, "test-token"))
				Expect(schedules[0]["enabled"]).To(BeTrue())
			})

			It("removes a schedule without disturbing the others", func() {
				first := addMorningSchedule()
				callToolSuccess(server, ctx, "set_schedule", map[string]interface{}{
					"group_id": groupID, "node_id": nodeID, "operation": "add",
					"name":     "Evening Lights",
					"triggers": []interface{}{map[string]interface{}{"time": "20:00", "days": "daily"}},
					"action":   map[string]interface{}{"Light": map[string]interface{}{"Power": false}},
				}, "test-token")

				callToolSuccess(server, ctx, "set_schedule", map[string]interface{}{
					"group_id": groupID, "node_id": nodeID,
					"operation": "remove", "schedule_id": first["id"],
				}, "test-token")

				schedules := scheduleRows(callToolSuccess(server, ctx, "list_schedules",
					map[string]interface{}{"group_id": groupID, "node_id": nodeID}, "test-token"))
				Expect(schedules).To(HaveLen(1))
				Expect(schedules[0]["name"]).To(Equal("Evening Lights"))
			})

			It("rejects an edit to a schedule the node does not have", func() {
				message := callToolError(server, ctx, "set_schedule", map[string]interface{}{
					"group_id": groupID, "node_id": nodeID,
					"operation": "edit", "schedule_id": "nope",
				}, "test-token")
				Expect(message).To(ContainSubstring("nope"))
				Expect(message).To(ContainSubstring("list_schedules"))
			})

			It("names the field an add is missing", func() {
				withoutName := callToolError(server, ctx, "set_schedule", map[string]interface{}{
					"group_id": groupID, "node_id": nodeID, "operation": "add",
					"triggers": []interface{}{map[string]interface{}{"time": "07:00", "days": "daily"}},
					"action":   map[string]interface{}{"Light": map[string]interface{}{"Power": true}},
				}, "test-token")
				Expect(withoutName).To(ContainSubstring("name is required"))

				withoutTriggers := callToolError(server, ctx, "set_schedule", map[string]interface{}{
					"group_id": groupID, "node_id": nodeID, "operation": "add",
					"name":   "No Triggers",
					"action": map[string]interface{}{"Light": map[string]interface{}{"Power": true}},
				}, "test-token")
				Expect(withoutTriggers).To(ContainSubstring("trigger"))
			})

			It("rejects an unparseable trigger time", func() {
				message := callToolError(server, ctx, "set_schedule", map[string]interface{}{
					"group_id": groupID, "node_id": nodeID, "operation": "add",
					"name":     "Bad Time",
					"triggers": []interface{}{map[string]interface{}{"time": "25:00", "days": "daily"}},
					"action":   map[string]interface{}{"Light": map[string]interface{}{"Power": true}},
				}, "test-token")
				Expect(message).To(ContainSubstring("hours"))
			})

			It("rejects an unknown operation", func() {
				message := callToolError(server, ctx, "set_schedule", map[string]interface{}{
					"group_id": groupID, "node_id": nodeID, "operation": "reschedule",
				}, "test-token")
				Expect(message).To(ContainSubstring("reschedule"))
			})

			It("refuses a node outside the caller's group", func() {
				message := callToolError(server, ctx, "list_schedules",
					map[string]interface{}{"group_id": groupID, "node_id": "not-my-node"}, "test-token")
				Expect(message).To(ContainSubstring("not-my-node"))
			})
		})

		Describe("Error cases", func() {
			It("returns parse error for invalid JSON body", func() {
				request := httpReq("POST", "/v1/mcp")
				request.Body = "not-json"

				response, err := server.HandleRequest(ctx, request)
				Expect(err).To(BeNil())
				Expect(response.StatusCode).To(Equal(http.StatusOK))

				var rpcResp mcpserver.JSONRPCResponse
				err = json.Unmarshal([]byte(response.Body), &rpcResp)
				Expect(err).To(BeNil())
				Expect(rpcResp.Error).ToNot(BeNil())
				Expect(rpcResp.Error.Code).To(Equal(-32700))
			})

			It("returns method-not-found for unknown method", func() {
				request := httpReq("POST", "/v1/mcp")
				request.Body = makeJSONRPCRequest("unknown/method", nil)
				request.Headers = map[string]string{"Authorization": "Bearer test-token"}

				response, err := server.HandleRequest(ctx, request)
				Expect(err).To(BeNil())
				Expect(response.StatusCode).To(Equal(http.StatusOK))

				var rpcResp mcpserver.JSONRPCResponse
				err = json.Unmarshal([]byte(response.Body), &rpcResp)
				Expect(err).To(BeNil())
				Expect(rpcResp.Error).ToNot(BeNil())
				Expect(rpcResp.Error.Code).To(Equal(-32601))
			})

			It("returns invalid-params for unknown tool", func() {
				restore := mockAuthSuccess(userID)
				defer restore()
				server = createServer()

				params := map[string]interface{}{
					"name":      "nonexistent_tool",
					"arguments": map[string]interface{}{},
				}
				request := httpReq("POST", "/v1/mcp")
				request.Body = makeJSONRPCRequest("tools/call", params)
				request.Headers = map[string]string{"Authorization": "Bearer test-token"}

				response, err := server.HandleRequest(ctx, request)
				Expect(err).To(BeNil())
				Expect(response.StatusCode).To(Equal(http.StatusOK))

				var rpcResp mcpserver.JSONRPCResponse
				err = json.Unmarshal([]byte(response.Body), &rpcResp)
				Expect(err).To(BeNil())
				Expect(rpcResp.Error).ToNot(BeNil())
				Expect(rpcResp.Error.Code).To(Equal(-32602))
			})

			It("returns invalid-request for wrong jsonrpc version", func() {
				request := httpReq("POST", "/v1/mcp")
				request.Body = `{"jsonrpc":"1.0","id":1,"method":"initialize"}`
				request.Headers = map[string]string{"Authorization": "Bearer test-token"}

				response, err := server.HandleRequest(ctx, request)
				Expect(err).To(BeNil())
				Expect(response.StatusCode).To(Equal(http.StatusOK))

				var rpcResp mcpserver.JSONRPCResponse
				err = json.Unmarshal([]byte(response.Body), &rpcResp)
				Expect(err).To(BeNil())
				Expect(rpcResp.Error).ToNot(BeNil())
				Expect(rpcResp.Error.Code).To(Equal(-32600))
			})

			It("returns 401 for invalid bearer token", func() {
				restore := mockAuthFailure("invalid token")
				defer restore()
				server = createServer()

				request := httpReq("POST", "/v1/mcp")
				request.Body = makeJSONRPCRequest("tools/list", nil)
				request.Headers = map[string]string{"Authorization": "Bearer invalid-token"}

				response, err := server.HandleRequest(ctx, request)
				Expect(err).To(BeNil())
				Expect(response.StatusCode).To(Equal(http.StatusUnauthorized))

				var rpcResp mcpserver.JSONRPCResponse
				err = json.Unmarshal([]byte(response.Body), &rpcResp)
				Expect(err).To(BeNil())
				Expect(rpcResp.Error).ToNot(BeNil())
				Expect(rpcResp.Error.Code).To(Equal(-32001))
			})
		})
	})

	Describe("Authentication with real token validation", func() {
		var (
			jwksServer *httptest.Server
			issuer     string
		)

		BeforeEach(func() {
			jwksServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/.well-known/jwks.json" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(test_utils.TestJWKUtil.GetTestJWKS())
			}))
			issuer = jwksServer.URL
			os.Setenv("USER_ISSUER", issuer)
			// Verification reads the JWKS from SSM; seed the same test JWKS there.
			jwksParam := "/espuser/base/user-jwks-test"
			jwksVal := string(test_utils.TestJWKUtil.GetTestJWKS())
			_, err := awscommon.GetSSMClient().PutParameter(context.Background(), &ssm.PutParameterInput{
				Name: &jwksParam, Value: &jwksVal, Type: ssmtypes.ParameterTypeString,
				Overwrite: aws.Bool(true),
			})
			Expect(err).NotTo(HaveOccurred())
			os.Setenv("USER_JWKS_PARA_NAME", jwksParam)
			os.Unsetenv("SSM_" + strings.ToUpper(jwksParam))
			os.Setenv("ACCEPTED_AUDIENCES", mcpResource)
			server = createServer()
		})

		AfterEach(func() {
			jwksServer.Close()
			os.Unsetenv("USER_ISSUER")
			os.Unsetenv("USER_JWKS_PARA_NAME")
			os.Unsetenv("ACCEPTED_AUDIENCES")
		})

		// accessTokenWithScope mints an ESP User access token addressed to this MCP server with the given scope.
		accessTokenWithScope := func(scope string) string {
			token, err := jwtutil.NewMinter(issuer, test_utils.TestJWKUtil.SigningKey(), oidc.SigningKeyID).
				AccessToken(userID, "https://app.example.com/oauth/client.json", scope, mcpResource, jwtutil.UserClaims{Contact: jwtutil.Contact{Email: "test@example.com"}})
			Expect(err).NotTo(HaveOccurred())
			return token
		}
		// mcpAccessToken is the token an agent holds after consent: offline_access and smarthome are always granted.
		mcpAccessToken := func() string { return accessTokenWithScope("openid email offline_access smarthome") }

		It("refuses a token without smarthome with 403 insufficient_scope, so no tool runs on a grant whose consent never said it controls devices (negative)", func() {
			request := httpReq("POST", "/v1/mcp")
			request.Body = makeJSONRPCRequest("tools/call", map[string]interface{}{"name": "list_groups", "arguments": map[string]interface{}{}})
			request.Headers = map[string]string{"Authorization": "Bearer " + accessTokenWithScope("openid email offline_access")}
			request.RequestContext.DomainName = "mcp.example.com"

			response, err := server.HandleRequest(ctx, request)

			Expect(err).NotTo(HaveOccurred())
			Expect(response.StatusCode).To(Equal(http.StatusForbidden))
			Expect(response.Headers["WWW-Authenticate"]).To(ContainSubstring(`error="insufficient_scope", scope="smarthome"`))
		})

		It("resolves the user by sub for a valid ESP User token", func() {
			token := mcpAccessToken()

			testUser := user.NewUser(userID)
			rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, testUser)
			grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "OIDC Auth Group", nil)
			Expect(err).To(BeNil())

			groups := groupRows(callToolSuccess(server, ctx, "list_groups", map[string]interface{}{}, token))
			Expect(groups).To(HaveLen(1))
			Expect(groups[0].GroupID).To(Equal(grp.GroupID))
		})

		It("authenticates and returns node params with a valid ESP User token", func() {
			token := mcpAccessToken()

			testUser := user.NewUser(userID)
			rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, testUser)

			grp, err := group.CreateGroupForUserWithOptions(rmngCtx, "OIDC Params Group", nil)
			Expect(err).To(BeNil())

			nodeID := "auth-test-node"
			rmngCtx.SetAllow(utils.NodeAll, nodeID)
			_, err = group.AddNode(rmngCtx, grp.GroupID, nodeID, group_node_db.MQTTNode)
			Expect(err).To(BeNil())

			shadowState := node.IoTNodeShadow{
				State: &node.ShadowState{
					Reported: &node.ReportedOrDesiredShadow{
						Params: map[string]interface{}{
							"Fan": map[string]interface{}{
								"Speed": 3,
							},
						},
					},
				},
			}
			nodeGroups := group_node_db.NodesGroups{Group: grp.GroupID, SubGroups: []string{}}
			test_utils.SetupShadow(nodeID, shadowState, nodeGroups)

			devices := deviceRows(callToolSuccess(server, ctx, "list_devices",
				map[string]interface{}{"node_id": nodeID, "group_id": grp.GroupID}, token))
			Expect(devices).To(HaveLen(1))
			Expect(devices[0]["params"]).To(Equal(map[string]interface{}{
				"Fan": map[string]interface{}{"Speed": float64(3)},
			}))
		})

		It("rejects an expired ESP User token", func() {
			token := test_utils.TestJWKUtil.GetIdentityToken(userID, issuer, "id", true, false, "test@example.com", "")
			expectUnauthorized(server, ctx, token)
		})

		It("rejects a token with the wrong issuer", func() {
			token := test_utils.TestJWKUtil.GetIdentityToken(userID, "https://wrong-issuer.example.com", "id", false, false, "", "")
			expectUnauthorized(server, ctx, token)
		})

		It("rejects request with no Authorization header", func() {
			request := httpReq("POST", "/v1/mcp")
			request.Body = makeJSONRPCRequest("tools/list", nil)

			response, err := server.HandleRequest(ctx, request)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusUnauthorized))

			var rpcResp mcpserver.JSONRPCResponse
			err = json.Unmarshal([]byte(response.Body), &rpcResp)
			Expect(err).To(BeNil())
			Expect(rpcResp.Error).ToNot(BeNil())
			Expect(rpcResp.Error.Code).To(Equal(-32001))
			Expect(rpcResp.Error.Message).To(ContainSubstring("Unauthorized"))
		})

		It("rejects request with malformed Bearer token", func() {
			request := httpReq("POST", "/v1/mcp")
			request.Body = makeJSONRPCRequest("tools/list", nil)
			request.Headers = map[string]string{"Authorization": "Bearer not-a-valid-jwt"}

			response, err := server.HandleRequest(ctx, request)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusUnauthorized))

			var rpcResp mcpserver.JSONRPCResponse
			err = json.Unmarshal([]byte(response.Body), &rpcResp)
			Expect(err).To(BeNil())
			Expect(rpcResp.Error).ToNot(BeNil())
			Expect(rpcResp.Error.Code).To(Equal(-32001))
		})
	})

	Describe("Unsupported HTTP method", func() {
		It("returns 405 for unsupported methods", func() {
			request := httpReq("PUT", "/v1/mcp")

			response, err := server.HandleRequest(ctx, request)
			Expect(err).To(BeNil())
			Expect(response.StatusCode).To(Equal(http.StatusMethodNotAllowed))
		})
	})

})

// mcpResource is the MCP server's RFC 8707 name, the audience its tokens must carry.
const mcpResource = "https://mcp.example.com/v1/mcp"

func TestMCP(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "MCP Suite")
}

// seedNodeConfig gives a node the config a real one would send. It mirrors
// cli/src/esp_morpheus/data/node_config_va_multi.json: a colour light whose hue is named "H", which is what makes
// it worth validating — the obvious guess for that parameter is wrong.
func seedNodeConfig(ctx context.Context, nodeID string) {
	nodeCtx := rmngctx.NewRmngContextWithCtx(ctx, node.NewNode(nodeID))
	Expect(node_details_db.NewNodeDetailsDB(nodeCtx).UpdateServiceData("config", map[string]interface{}{
		"devices": []interface{}{map[string]interface{}{
			"id":      "Colour Light",
			"type":    "esp.device.lightbulb",
			"primary": "Power",
			"params": []interface{}{
				map[string]interface{}{"id": "Power", "type": "esp.param.power",
					"data_type": "bool", "properties": []interface{}{"read", "write"}},
				map[string]interface{}{"id": "H", "type": "esp.param.hue",
					"data_type": "int", "properties": []interface{}{"read", "write"},
					"bounds": map[string]interface{}{"min": 0, "max": 360}},
			},
		}},
		"info": map[string]interface{}{"fw_version": "1.0.0"},
	})).To(Succeed())
}
