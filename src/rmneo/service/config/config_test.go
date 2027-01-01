// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodb_types "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/espressif/esp-rainmaker-neo/src/espuser/auth"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/timeseries_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/user_group_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestConfig(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Config Service Suite")
}

var _ = Describe("ConfigService", func() {
	var (
		configService *config.ConfigService
		testUser      *user.User
		rmngCtx       *rmngctx.RmngContext
		testNodeID    string
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		service.Initialize()
		configService = config.NewConfigService()
		testNodeID = "test-node-id"

		testUser = user.NewUser("test-user-id")
		testUser.Permissions.SetAllow(utils.NodeGet.String(), testNodeID)
		testUser.Permissions.SetAllow(utils.NodePutConfig.String(), testNodeID)
		testUser.Permissions.SetAllow(utils.NodeDeleteConfig.String(), testNodeID)
		rmngCtx = rmngctx.NewRmngContext(testUser)
	})

	Describe("Get", func() {
		It("should return error when node config doesn't exist", func() {
			_, err := configService.Get(rmngCtx, testNodeID)
			Expect(err).ToNot(BeNil())
			Expect(err.Error()).To(ContainSubstring("Node has no config"))
		})

		It("should return config data when node config exists", func() {
			// Create test config data
			testConfig := map[string]interface{}{
				"devices": []interface{}{
					map[string]interface{}{
						"id":   "Test Device",
						"type": "switch",
						"params": []interface{}{
							map[string]interface{}{
								"id":        "power",
								"type":      "bool",
								"data_type": "bool",
							},
						},
					},
				},
				"info": map[string]interface{}{
					"fw_version": "1.0.0",
				},
			}

			// Store test config in DB using node context
			nodeCtx := rmngctx.NewRmngContext(node.NewNode(testNodeID))
			nodeDetailsDB := node_details_db.NewNodeDetailsDB(nodeCtx)
			err := nodeDetailsDB.UpdateServiceData("config", testConfig)
			Expect(err).To(BeNil())

			// Get config data using user context
			data, err := configService.Get(rmngCtx, testNodeID)
			Expect(err).To(BeNil())

			// Verify data
			retrievedMap, ok := data.(map[string]interface{})
			Expect(ok).To(BeTrue(), "Retrieved data should be a map")
			Expect(retrievedMap).To(HaveKey("devices"))
			Expect(retrievedMap).To(HaveKey("info"))

			devicesArray, ok := retrievedMap["devices"].([]interface{})
			Expect(ok).To(BeTrue())
			Expect(devicesArray).To(HaveLen(1))

			deviceMap, ok := devicesArray[0].(map[string]interface{})
			Expect(ok).To(BeTrue())
			Expect(deviceMap["id"]).To(Equal("Test Device"))
			Expect(deviceMap["type"]).To(Equal("switch"))

			paramsArray, ok := deviceMap["params"].([]interface{})
			Expect(ok).To(BeTrue())
			Expect(paramsArray).To(HaveLen(1))
			paramMap, ok := paramsArray[0].(map[string]interface{})
			Expect(ok).To(BeTrue())
			Expect(paramMap["id"]).To(Equal("power"))
			Expect(paramMap["type"]).To(Equal("bool"))

			// Verify ToNodeCfg conversion
			nodeCfg, convErr := config.ToNodeCfg(data)
			Expect(convErr).To(BeNil())
			Expect(nodeCfg.Devices).To(HaveLen(1))
			Expect(nodeCfg.Devices[0].ID).To(Equal("Test Device"))
			Expect(nodeCfg.Devices[0].Type).To(Equal("switch"))
			Expect(nodeCfg.Devices[0].Params).To(HaveLen(1))
			Expect(nodeCfg.Devices[0].Params[0].ID).To(Equal("power"))
			Expect(nodeCfg.Devices[0].Params[0].Type).To(Equal("bool"))
			Expect(nodeCfg.Devices[0].Params[0].DataType).To(Equal("bool"))
			Expect(nodeCfg.Info.FWVersion).To(Equal("1.0.0"))

			// Verify ToMap conversion
			Expect(nodeCfg.ToMap()).To(Equal(testConfig))
		})

		It("should return error when user is not authorized", func() {
			// Create user without permissions
			unauthorizedUser := user.NewUser("unauthorized-user")
			unauthorizedCtx := rmngctx.NewRmngContext(unauthorizedUser)

			_, err := configService.Get(unauthorizedCtx, testNodeID)
			Expect(err).ToNot(BeNil())
			Expect(err.Error()).To(ContainSubstring("unauthorized access to node config"))
		})

		It("should allow primary access via group ownership", func() {
			testConfig := map[string]interface{}{
				"device_type": "thermostat",
			}
			nodeCtx := rmngctx.NewRmngContext(node.NewNode(testNodeID))
			nodeDetailsDB := node_details_db.NewNodeDetailsDB(nodeCtx)
			err := nodeDetailsDB.UpdateServiceData("config", testConfig)
			Expect(err).To(BeNil())

			ownerUser := user.NewUser("owner-user")
			ownerUser.Permissions.SetAllow(utils.GroupCreate.String(), "*")
			ownerCtx := rmngctx.NewRmngContext(ownerUser)

			createdGroup, err := group.CreateGroupForUserWithOptions(ownerCtx, "Test Group", nil)
			Expect(err).To(BeNil())
			groupID := createdGroup.GroupID

			test_utils.ManuallyAddNodeToGroup(context.Background(), groupID, testNodeID)

			err = user.LoadNodePermissions(ownerCtx, groupID, testNodeID)
			Expect(err).To(BeNil())

			data, err := configService.Get(ownerCtx, testNodeID)
			Expect(err).To(BeNil())
			Expect(data).To(Equal(testConfig))
		})

		It("should allow access after group is shared and remove after unshared", func() {
			// Create test config data
			testConfig := map[string]interface{}{
				"device_type": "air-conditioner",
			}

			// Store test config in DB using node context
			nodeCtx := rmngctx.NewRmngContext(node.NewNode(testNodeID))
			nodeDetailsDB := node_details_db.NewNodeDetailsDB(nodeCtx)
			err := nodeDetailsDB.UpdateServiceData("config", testConfig)
			Expect(err).To(BeNil())

			// Create users
			ownerUser := user.NewUser("owner-user")
			ownerUser.Permissions.SetAllow(utils.NodeGet.String(), testNodeID)
			ownerUser.Permissions.SetAllow(utils.GroupCreate.String(), "*")
			ownerCtx := rmngctx.NewRmngContext(ownerUser)

			sharedUser := user.NewUser("shared-user")
			sharedCtx := rmngctx.NewRmngContext(sharedUser)

			// Initially, shared user should not have access
			_, err = configService.Get(sharedCtx, testNodeID)
			Expect(err).ToNot(BeNil())
			Expect(err.Error()).To(ContainSubstring("unauthorized access to node config"))

			// Create a group first
			createdGroup, err := group.CreateGroupForUserWithOptions(ownerCtx, "Test Group", nil)
			Expect(err).To(BeNil())
			Expect(createdGroup).ToNot(BeNil())
			groupID := createdGroup.GroupID

			// Add node to group
			test_utils.ManuallyAddNodeToGroup(context.Background(), groupID, testNodeID)

			// Share group with shared user
			ownerUser.Permissions.SetAllow(utils.GroupShare.String(), groupID)
			_, err = group.ShareGroupWithTarget(ownerCtx, groupID, group.ShareTarget{UserID: "shared-user"}, utils.GroupSecondaryAccess, auth.UserInfo{})
			Expect(err).To(BeNil())

			// Accept sharing request
			sharingRequests, err := group.GetMySharingRequests(sharedCtx)
			Expect(err).To(BeNil())
			Expect(sharingRequests).To(HaveLen(1))
			err = group.ApproveSharingRequest(sharedCtx, sharingRequests[0].SharingRequestID)
			Expect(err).To(BeNil())

			// Load node permissions for shared user
			err = user.LoadNodePermissions(sharedCtx, groupID, testNodeID)
			Expect(err).To(BeNil())

			// Now shared user should have access
			data, err := configService.Get(sharedCtx, testNodeID)
			Expect(err).To(BeNil())
			Expect(data).To(Equal(testConfig))

			// Unshare group
			err = group.UnshareGroup(ownerCtx, groupID, "shared-user")
			Expect(err).To(BeNil())

			// Create a new context for the shared user to ensure permissions are reloaded
			sharedUser = user.NewUser("shared-user")
			sharedCtx = rmngctx.NewRmngContext(sharedUser)

			// Verify access is removed
			_, err = configService.Get(sharedCtx, testNodeID)
			Expect(err).ToNot(BeNil())
			Expect(err.Error()).To(ContainSubstring("unauthorized access to node config"))
		})

		It("should allow access after subgroup is shared and remove after unshared", func() {
			// Create test config data
			testConfig := map[string]interface{}{
				"device_type": "air-conditioner",
			}

			// Store test config in DB using node context
			nodeCtx := rmngctx.NewRmngContext(node.NewNode(testNodeID))
			nodeDetailsDB := node_details_db.NewNodeDetailsDB(nodeCtx)
			err := nodeDetailsDB.UpdateServiceData("config", testConfig)
			Expect(err).To(BeNil())

			// Create users
			ownerUser := user.NewUser("owner-user")
			ownerUser.Permissions.SetAllow(utils.NodeGet.String(), testNodeID)
			ownerUser.Permissions.SetAllow(utils.GroupCreate.String(), "*")
			ownerCtx := rmngctx.NewRmngContext(ownerUser)

			sharedUser := user.NewUser("shared-user")
			sharedCtx := rmngctx.NewRmngContext(sharedUser)

			// Initially, shared user should not have access
			_, err = configService.Get(sharedCtx, testNodeID)
			Expect(err).ToNot(BeNil())
			Expect(err.Error()).To(ContainSubstring("unauthorized access to node config"))

			// Create a group first
			createdGroup, err := group.CreateGroupForUserWithOptions(ownerCtx, "Test Group", nil)
			Expect(err).To(BeNil())
			Expect(createdGroup).ToNot(BeNil())
			groupID := createdGroup.GroupID

			// Create a subgroup
			createdSubgroup, err := group.CreateSubGroup(ownerCtx, groupID, "Test Subgroup", nil)
			Expect(err).To(BeNil())
			Expect(createdSubgroup).ToNot(BeNil())
			subgroupID := createdSubgroup.SubGroupID

			// Add node to subgroup
			test_utils.ManuallyAddNodeToGroup(context.Background(), groupID, testNodeID)
			_, err = group.UpdateNodeAndSubgroup(ownerCtx, groupID, testNodeID, subgroupID, group_node_db.SubGroupOperationTypeAdd)
			Expect(err).To(BeNil())

			// Share subgroup with shared user
			ownerUser.Permissions.SetAllow(utils.GroupShare.String(), groupID)
			_, err = group.ShareSubGroupWithTarget(ownerCtx, groupID, subgroupID, group.ShareTarget{UserID: "shared-user"}, auth.UserInfo{})
			Expect(err).To(BeNil())

			// Accept sharing request
			sharingRequests, err := group.GetMySharingRequests(sharedCtx)
			Expect(err).To(BeNil())
			Expect(sharingRequests).To(HaveLen(1))
			err = group.ApproveSharingRequest(sharedCtx, sharingRequests[0].SharingRequestID)
			Expect(err).To(BeNil())

			// Load node permissions for shared user
			err = user.LoadNodePermissions(sharedCtx, groupID, testNodeID)
			Expect(err).To(BeNil())

			// Set up permissions for the shared user
			// sharedUser.Permissions.SetAllow(utils.NodeGet.String(), testNodeID)

			// Now shared user should have access
			data, err := configService.Get(sharedCtx, testNodeID)
			Expect(err).To(BeNil())
			Expect(data).To(Equal(testConfig))

			// Unshare subgroup
			err = group.UnshareSubGroup(ownerCtx, groupID, subgroupID, "shared-user")
			Expect(err).To(BeNil())

			// Create a new context for the shared user to ensure permissions are reloaded
			sharedUser = user.NewUser("shared-user")
			sharedCtx = rmngctx.NewRmngContext(sharedUser)

			// Verify access is removed
			_, err = configService.Get(sharedCtx, testNodeID)
			Expect(err).ToNot(BeNil())
			Expect(err.Error()).To(ContainSubstring("unauthorized access to node config"))
		})

		Context("when dealing with missing or incomplete configurations", func() {
			var (
				nodeWithoutConfig   string
				nodeWithEmptyConfig string
			)

			BeforeEach(func() {
				nodeWithoutConfig = "node-without-config"
				nodeWithEmptyConfig = "node-with-empty-config"

				// Set up permissions for test user
				testUser.Permissions.SetAllow(utils.NodeGet.String(), nodeWithoutConfig)
				testUser.Permissions.SetAllow(utils.NodeGet.String(), nodeWithEmptyConfig)

				// Create empty config for one node
				nodeCtx := rmngctx.NewRmngContext(node.NewNode(nodeWithEmptyConfig))
				nodeDetailsDB := node_details_db.NewNodeDetailsDB(nodeCtx)
				err := nodeDetailsDB.UpdateServiceData("config", map[string]interface{}{})
				Expect(err).To(BeNil())
			})

			It("should return error when node has no configuration", func() {
				_, err := configService.Get(rmngCtx, nodeWithoutConfig)
				Expect(err).ToNot(BeNil())
				Expect(err.Error()).To(ContainSubstring("Node has no config"))
			})

			It("should return empty map when node has empty configuration", func() {
				data, err := configService.Get(rmngCtx, nodeWithEmptyConfig)
				Expect(err).To(BeNil())
				Expect(data).To(BeEmpty())
			})

			It("should return error for non-existent node", func() {
				nonExistentNode := "non-existent-node"
				testUser.Permissions.SetAllow(utils.NodeGet.String(), nonExistentNode)

				_, err := configService.Get(rmngCtx, nonExistentNode)
				Expect(err).ToNot(BeNil())
				Expect(err.Error()).To(ContainSubstring("Node has no config"))
			})

			// A node writes its own config over MQTT, so its field types are not under cloud
			// control. A mistyped field decodes to a zero value, and dropping the error left the
			// caller unable to tell "the node declared nothing" from "we could not read it".
			It("should surface a decode error rather than returning a zero-valued config", func() {
				mistyped := map[string]interface{}{
					"data_model": "default",
					// devices must be a list; a node that serialises it as an object is an
					// ordinary slip for a C JSON writer.
					"devices": map[string]interface{}{"unexpected": "object"},
				}

				cfg, err := config.ToNodeCfg(mistyped)

				Expect(err).ToNot(BeNil())
				Expect(err.Error()).To(ContainSubstring("failed to decode node config"))
				Expect(cfg.Devices).To(BeEmpty())
			})

			It("should still decode a well-formed config without error", func() {
				cfg, err := config.ToNodeCfg(map[string]interface{}{
					"data_model": "default",
					"devices": []interface{}{map[string]interface{}{
						"id":     "Light",
						"type":   "esp.device.lightbulb",
						"params": []interface{}{},
					}},
				})

				Expect(err).To(BeNil())
				Expect(cfg.Devices).To(HaveLen(1))
				Expect(cfg.Devices[0].ID).To(Equal("Light"))
			})

			It("should treat a nil config as an empty one without erroring", func() {
				cfg, err := config.ToNodeCfg(nil)
				Expect(err).To(BeNil())
				Expect(cfg.Devices).To(BeEmpty())
			})
		})
	})

	Describe("Put", func() {
		const testGroupID = "test-group-id"

		// The derived config an app writes for a pure Matter node: the default data model,
		// with devices and params mapped from the node's Matter endpoints.
		validMatterConfig := func() map[string]interface{} {
			return map[string]interface{}{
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
			}
		}

		It("should write config for a pure Matter node and read it back", func() {
			test_utils.ManuallyAddLegacyNodeToGroup(rmngCtx.Context, testGroupID, testNodeID, transport.TransportMatter)

			cfg := validMatterConfig()
			err := configService.Put(rmngCtx, testNodeID, cfg, onRow(rmngCtx, testGroupID, testNodeID))
			Expect(err).To(BeNil())

			data, err := configService.Get(rmngCtx, testNodeID)
			Expect(err).To(BeNil())
			Expect(data).To(Equal(cfg))
		})

		It("should reject a hybrid rmng+matter node", func() {
			test_utils.ManuallyAddLegacyNodeToGroup(rmngCtx.Context, testGroupID, testNodeID, transport.TransportMatter, "rmng")

			err := configService.Put(rmngCtx, testNodeID, validMatterConfig(), onRow(rmngCtx, testGroupID, testNodeID))
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, config.ErrConfigNotWritable)).To(BeTrue())
		})

		It("should write config for an untagged row whose id looks like a Matter node id, as GET groups reads it", func() {
			const untagged = "0123456789abcdef"
			test_utils.ManuallyAddLegacyNodeToGroup(rmngCtx.Context, testGroupID, untagged)
			rmngCtx.SetAllow(utils.NodeAll, untagged)

			Expect(configService.Put(rmngCtx, untagged, validMatterConfig(), onRow(rmngCtx, testGroupID, untagged))).To(Succeed())
		})

		It("should reject a node that is not in any group", func() {
			Expect(configService.Put(rmngCtx, testNodeID, validMatterConfig(), onRow(rmngCtx, testGroupID, testNodeID))).To(HaveOccurred())
			_, err := configService.Get(rmngCtx, testNodeID)
			Expect(err).To(HaveOccurred())
		})

	})

	Describe("Delete", func() {
		It("should always return error as DELETE is not allowed", func() {
			err := configService.Delete(rmngCtx, testNodeID)
			Expect(err).ToNot(BeNil())
			Expect(err.Error()).To(ContainSubstring("DELETE operation not allowed for config service"))
		})
	})

	Describe("SetNodeConfig", func() {
		It("should allow node to set its own config", func() {
			nodeCtx := rmngctx.NewRmngContext(node.NewNode(testNodeID))
			configService := config.NewConfigService()

			testConfig := map[string]interface{}{
				"device": map[string]interface{}{
					"name": "Test Device",
					"type": "switch",
				},
			}

			_, err := configService.SetNodeConfig(nodeCtx, testConfig)
			Expect(err).To(BeNil())

			// Verify the config was set
			data, err := configService.Get(rmngCtx, testNodeID)
			Expect(err).To(BeNil())
			Expect(data).To(Equal(testConfig))
		})

		It("should not allow user to set node config", func() {
			userCtx := rmngctx.NewRmngContext(user.NewUser("test-user"))
			configService := config.NewConfigService()

			testConfig := map[string]interface{}{
				"device": map[string]interface{}{
					"name": "Test Device",
					"type": "switch",
				},
			}

			_, err := configService.SetNodeConfig(userCtx, testConfig)
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("Param metadata (unit, valid_values, valid_strs)", func() {
		// Optional, additive param fields (generic data model section 1a). The typed view must
		// carry them, and the storage path must stay opaque to them.
		paramDoc := map[string]interface{}{
			"id":         "Lock State",
			"type":       "esp.param.lockstate",
			"data_type":  "int",
			"properties": []interface{}{"read"},
			"bounds":     map[string]interface{}{"min": float64(0), "max": float64(2), "step": float64(1)},
			"valid_values": []interface{}{
				map[string]interface{}{"value": float64(0), "label": "Locked"},
				map[string]interface{}{"value": float64(1), "label": "Unlocked"},
				map[string]interface{}{"value": float64(2), "label": "Jammed"},
			},
		}
		modeDoc := map[string]interface{}{
			"id":         "AC Mode",
			"type":       "esp.param.ac-mode",
			"data_type":  "string",
			"properties": []interface{}{"read", "write"},
			"valid_strs": []interface{}{"Off", "Auto", "Cool"},
		}
		tempDoc := map[string]interface{}{
			"id":         "Temperature",
			"type":       "esp.param.temperature",
			"data_type":  "float",
			"properties": []interface{}{"read"},
			"unit":       "celsius",
		}
		cfgDoc := func() map[string]interface{} {
			return map[string]interface{}{
				"data_model": "default",
				"info":       map[string]interface{}{"fw_version": "1.0"},
				"devices": []interface{}{
					map[string]interface{}{
						"id":     "Thermostat",
						"type":   "esp.device.thermostat",
						"params": []interface{}{tempDoc, modeDoc, paramDoc},
					},
				},
			}
		}

		It("should decode unit, valid_values and valid_strs into the typed view", func() {
			nodeCfg, err := config.ToNodeCfg(cfgDoc())
			Expect(err).To(BeNil())
			params := nodeCfg.Devices[0].Params
			Expect(params).To(HaveLen(3))

			Expect(params[0].Unit).To(Equal("celsius"))
			Expect(params[1].ValidStrs).To(Equal([]string{"Off", "Auto", "Cool"}))
			Expect(params[2].ValidValues).To(Equal([]config.NodeCfgParamValueLabel{
				{Value: float64(0), Label: "Locked"},
				{Value: float64(1), Label: "Unlocked"},
				{Value: float64(2), Label: "Jammed"},
			}))
			// bounds declares the numeric domain, valid_values labels the members: both stand.
			Expect(params[2].Bounds).NotTo(BeNil())
			Expect(*params[2].Bounds.Max).To(Equal(2.0))
			// A param declaring neither field is unchanged.
			Expect(params[1].Unit).To(BeEmpty())
			Expect(params[0].ValidValues).To(BeNil())
		})

		It("should round-trip the typed view without dropping the fields", func() {
			nodeCfg, err := config.ToNodeCfg(cfgDoc())
			Expect(err).To(BeNil())
			Expect(nodeCfg.ToMap()).To(Equal(cfgDoc()))
		})

		It("should store and serve the document opaquely", func() {
			nodeCtx := rmngctx.NewRmngContext(node.NewNode(testNodeID))
			configService := config.NewConfigService()

			_, err := configService.SetNodeConfig(nodeCtx, cfgDoc())
			Expect(err).To(BeNil())

			data, err := configService.Get(rmngCtx, testNodeID)
			Expect(err).To(BeNil())
			Expect(data).To(Equal(cfgDoc()))
		})
	})
})

var _ = Describe("ConfigService.Put on the request's group", func() {
	const (
		testGroupID  = "test-group-id"
		testNodeID   = "test-node-id"
		pluginNodeID = "plugin-node-c3d4e5"
	)
	var (
		configService *config.ConfigService
		testUser      *user.User
		rmngCtx       *rmngctx.RmngContext
		lambdaMock    *mock.LambdaMock
	)
	doc := func() map[string]interface{} {
		return map[string]interface{}{"devices": []interface{}{}, "info": map[string]interface{}{"fw_version": "1.0"}}
	}
	// swapDynamoDB routes DynamoDB calls through wrap until the spec ends.
	swapDynamoDB := func(wrap func(awscommon.DynamoDBClientInterface) awscommon.DynamoDBClientInterface) {
		original := awscommon.GetDynamoDBClient()
		awscommon.SetDynamoDBClient(wrap(original))
		DeferCleanup(func() { awscommon.SetDynamoDBClient(original) })
	}
	pluginNode := func(nodeID string) {
		sys := rmngctx.NewRmngContext(utils.NewSystemActor())
		Expect(node_details_db.NewNodeDetailsDB(sys).ClaimForCloudTransportAsRead(nodeID, "fake", nil)).To(Succeed())
		Expect(group_node_db.NewGroupNodeDB(sys).AddNode(testGroupID, nodeID, group_node_db.PluginNode("fake", false), nil)).To(Succeed())
		testUser.Permissions.SetAllow(utils.NodeGet.String(), nodeID)
		testUser.Permissions.SetAllow(utils.NodePutConfig.String(), nodeID)
		testUser.Permissions.SetAllow(utils.GroupWriteNodeConfigParams.String(), testGroupID)
	}

	BeforeEach(func() {
		test_utils.TestSetup()
		service.Initialize()
		DeferCleanup(test_utils.UseTransports(test_utils.FakeTransport{NoFromCloud: true, UserWrites: transport.UserDirectWrite{Config: true, Params: true}, Subscribed: []transport.Hook{transport.HookNodeConfigUploaded}}))
		configService = config.NewConfigService()
		testUser = user.NewUser("test-user-id")
		testUser.Permissions.SetAllow(utils.NodeGet.String(), testNodeID)
		testUser.Permissions.SetAllow(utils.NodePutConfig.String(), testNodeID)
		testUser.Permissions.SetAllow(utils.GroupGet.String(), testGroupID)
		rmngCtx = rmngctx.NewRmngContext(testUser)
		lambdaMock = awscommon.GetLambdaClient().(*mock.LambdaMock)
		lambdaMock.InvokeCalls = nil
	})

	It("writes a pure Matter node's config on the attached row, reading nothing", func() {
		test_utils.ManuallyAddNodeToGroupWithTransports(rmngCtx.Context, testGroupID, testNodeID, transport.TransportMatter)
		row := onRow(rmngCtx, testGroupID, testNodeID)
		db := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		db.ProfileReset()

		Expect(configService.Put(rmngCtx, testNodeID, doc(), row)).To(Succeed())

		profile := db.ProfileGet()
		reads, writes := profile.TotalCounts()
		Expect(reads).To(BeZero())
		Expect(writes).To(Equal(1))
		data, err := configService.Get(rmngCtx, testNodeID)
		Expect(err).To(BeNil())
		Expect(data).To(Equal(doc()))
		Expect(lambdaMock.InvokeCalls).To(BeEmpty(), "a pure Matter node has no owner to hook")
	})

	It("writes a plugin node's config and fires its plugin's hook, reading nothing", func() {
		pluginNode(pluginNodeID)
		row := onRow(rmngCtx, testGroupID, pluginNodeID)
		db := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		db.ProfileReset()

		Expect(configService.Put(rmngCtx, pluginNodeID, doc(), row)).To(Succeed())

		profile := db.ProfileGet()
		reads, writes := profile.TotalCounts()
		Expect(reads).To(BeZero())
		Expect(writes).To(Equal(1))
		Expect(lambdaMock.InvokeCalls).To(HaveLen(1))
		Expect(*lambdaMock.InvokeCalls[0].FunctionName).To(Equal("rmng-fake-node-config-uploaded-hook"))
	})

	DescribeTable("refuses a config that does not decode with 400, storing nothing and firing no hook", func(data interface{}) {
		pluginNode(pluginNodeID)

		err := configService.Put(rmngCtx, pluginNodeID, data, onRow(rmngCtx, testGroupID, pluginNodeID))

		Expect(errors.Is(err, config.ErrConfigInvalid)).To(BeTrue())
		Expect(utils.APIErrorRespJSON(err).StatusCode).To(Equal(http.StatusBadRequest))
		_, err = configService.Get(rmngCtx, pluginNodeID)
		Expect(err).To(HaveOccurred())
		Expect(lambdaMock.InvokeCalls).To(BeEmpty())
	},
		Entry("not a JSON object", []interface{}{"devices"}),
		Entry("a field of the wrong type", map[string]interface{}{"devices": "not a list"}),
		Entry("bounds that are not numbers", map[string]interface{}{"devices": []interface{}{map[string]interface{}{
			"id": "Light", "params": []interface{}{map[string]interface{}{"id": "Level", "data_type": "int", "bounds": map[string]interface{}{"min": "0"}}}}}}),
	)

	It("refuses a RainMaker row, storing nothing", func() {
		test_utils.ManuallyAddNodeToGroup(rmngCtx.Context, testGroupID, testNodeID)

		err := configService.Put(rmngCtx, testNodeID, doc(), onRow(rmngCtx, testGroupID, testNodeID))
		Expect(errors.Is(err, config.ErrConfigNotWritable)).To(BeTrue())
		_, err = configService.Get(rmngCtx, testNodeID)
		Expect(err).To(HaveOccurred())
	})

	It("refuses a row attached for another node", func() {
		test_utils.ManuallyAddNodeToGroupWithTransports(rmngCtx.Context, testGroupID, testNodeID, transport.TransportMatter)
		pluginNode(pluginNodeID)

		Expect(configService.Put(rmngCtx, testNodeID, doc(), onRow(rmngCtx, testGroupID, pluginNodeID))).To(HaveOccurred())
		_, err := configService.Get(rmngCtx, testNodeID)
		Expect(err).To(HaveOccurred())
	})

	It("fails, rather than refusing, when the config cannot be stored", func() {
		test_utils.ManuallyAddNodeToGroupWithTransports(rmngCtx.Context, testGroupID, testNodeID, transport.TransportMatter)
		row := onRow(rmngCtx, testGroupID, testNodeID)
		swapDynamoDB(func(client awscommon.DynamoDBClientInterface) awscommon.DynamoDBClientInterface {
			return mock.TableUpdateFailure{DynamoDBClientInterface: client, Table: node_details_db.NodeDetailsTable, Err: errors.New("ProvisionedThroughputExceededException")}
		})

		err := configService.Put(rmngCtx, testNodeID, doc(), row)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, config.ErrConfigNotWritable)).To(BeFalse())
	})

	It("rejects a user without node access", func() {
		test_utils.ManuallyAddLegacyNodeToGroup(rmngCtx.Context, testGroupID, testNodeID, transport.TransportMatter)

		other := rmngctx.NewRmngContext(user.NewUser("other-user-id"))
		Expect(configService.Put(other, testNodeID, doc(), onRow(rmngCtx, testGroupID, testNodeID))).To(HaveOccurred())
		_, err := configService.Get(rmngCtx, testNodeID)
		Expect(err).To(HaveOccurred())
	})

	It("fails without a row in the context, storing nothing", func() {
		test_utils.ManuallyAddNodeToGroupWithTransports(rmngCtx.Context, testGroupID, testNodeID, transport.TransportMatter)

		Expect(configService.Put(rmngctx.NewRmngContext(testUser), testNodeID, doc(), nil)).To(HaveOccurred())
		_, err := configService.Get(rmngCtx, testNodeID)
		Expect(err).To(HaveOccurred())
	})
})

// onRow makes ctx's user the group's primary user and returns the row the node-service handler would pass to Put.
func onRow(ctx *rmngctx.RmngContext, groupID, nodeID string) *group_node_db.GroupNode {
	_, err := awscommon.GetDynamoDBClient().PutItem(ctx.Context, &dynamodb.PutItemInput{
		TableName: aws.String(user_group_db.UserGroupMappingTable),
		Item: map[string]dynamodb_types.AttributeValue{
			"user_id":     &dynamodb_types.AttributeValueMemberS{Value: ctx.GetID()},
			"group_id":    &dynamodb_types.AttributeValueMemberS{Value: groupID},
			"access_type": &dynamodb_types.AttributeValueMemberS{Value: string(utils.GroupPrimaryAccess)},
		},
	})
	Expect(err).To(BeNil())
	row, _ := group.GetUserNodeAccess(ctx, groupID, nodeID)
	return row
}

var _ = Describe("NodeCfg.GetTimeSeriesParams", func() {
	param := func(id string, props ...string) config.NodeCfgDeviceParam {
		return config.NodeCfgDeviceParam{ID: id, DataType: "float", Properties: props}
	}
	DescribeTable("names every key a time_series param's points may be stored under",
		func(cfg config.NodeCfg, want []timeseries_db.ParamKey) {
			Expect(cfg.GetTimeSeriesParams()).To(Equal(want))
		},
		Entry("one device: the qualified key and the bare one",
			config.NodeCfg{Devices: []config.NodeCfgDevice{{ID: "Sensor", Params: []config.NodeCfgDeviceParam{param("Temperature", "read", "time_series"), param("Name", "read")}}}},
			[]timeseries_db.ParamKey{{Name: "Sensor.Temperature", DataType: "float"}, {Name: "Temperature", DataType: "float"}}),
		Entry("two devices sharing a param name: one qualified key each, the bare key once",
			config.NodeCfg{Devices: []config.NodeCfgDevice{
				{ID: "Light1", Params: []config.NodeCfgDeviceParam{param("Power", "time_series")}},
				{ID: "Light2", Params: []config.NodeCfgDeviceParam{param("Power", "time_series")}},
			}},
			[]timeseries_db.ParamKey{{Name: "Light1.Power", DataType: "float"}, {Name: "Light2.Power", DataType: "float"}, {Name: "Power", DataType: "float"}}),
		Entry("service param: the qualified key only",
			config.NodeCfg{Services: []config.NodeCfgService{{ID: "Meter", Params: []config.NodeCfgDeviceParam{param("Energy", "time_series")}}}},
			[]timeseries_db.ParamKey{{Name: "Meter.Energy", DataType: "float"}}),
		Entry("no time_series param: nothing",
			config.NodeCfg{Devices: []config.NodeCfgDevice{{ID: "Light", Params: []config.NodeCfgDeviceParam{param("Power", "read", "write")}}}},
			[]timeseries_db.ParamKey(nil)),
	)
})

var _ = Describe("NodeCfg.GetTimezone", func() {
	timeService := config.NodeCfg{Services: []config.NodeCfgService{{ID: "Time", Params: []config.NodeCfgDeviceParam{{ID: "TZ", Type: config.TimezoneParamType}}}}}

	It("knows a config whose service declares the timezone param has a timezone", func() {
		Expect(timeService.HasTimezone()).To(BeTrue())
		Expect(config.NodeCfg{}.HasTimezone()).To(BeFalse())
	})

	It("reads the timezone from the reported params", func() {
		Expect(timeService.GetTimezone(map[string]interface{}{"Time": map[string]interface{}{"TZ": "Asia/Kolkata"}})).To(Equal("Asia/Kolkata"))
	})

	DescribeTable("is empty for",
		func(nodeCfg config.NodeCfg, reported map[string]interface{}) {
			Expect(nodeCfg.GetTimezone(reported)).To(BeEmpty())
		},
		Entry("a config without the timezone param", config.NodeCfg{}, map[string]interface{}{"Time": map[string]interface{}{"TZ": "Asia/Kolkata"}}),
		Entry("params without the service", timeService, map[string]interface{}{}),
		Entry("a timezone that is not a string", timeService, map[string]interface{}{"Time": map[string]interface{}{"TZ": 5.5}}),
		Entry("no params", timeService, nil),
	)
})

var _ = Describe("NodeCfg.GetLocationConsent", func() {
	location := config.NodeCfg{Services: []config.NodeCfgService{{ID: "Where", Type: config.LocationServiceType, Params: []config.NodeCfgDeviceParam{{ID: "Consent", Type: config.ConsentParamType}}}}}

	DescribeTable("reads the consent params hold",
		func(nodeCfg config.NodeCfg, params map[string]interface{}, wantGiven, wantOK bool) {
			given, ok := nodeCfg.GetLocationConsent(params)
			Expect([]bool{given, ok}).To(Equal([]bool{wantGiven, wantOK}))
		},
		Entry("given", location, map[string]interface{}{"Where": map[string]interface{}{"Consent": true}}, true, true),
		Entry("withheld", location, map[string]interface{}{"Where": map[string]interface{}{"Consent": false}}, false, true),
		Entry("not a bool", location, map[string]interface{}{"Where": map[string]interface{}{"Consent": 1.0}}, false, false),
		Entry("no params", location, nil, false, false),
		Entry("a config without the consent param", config.NodeCfg{}, map[string]interface{}{"Where": map[string]interface{}{"Consent": true}}, false, false),
	)
})

var _ = Describe("NodeCfgDeviceParam bounds", func() {
	It("should decode the float bounds firmware writes, whole or not", func() {
		var raw map[string]interface{}
		Expect(json.Unmarshal([]byte(`{"devices": [{"id": "Sensor", "params": [{"id": "Temperature", "data_type": "float", "bounds": {"min": 0.0, "max": 50.0, "step": 0.5}}]}]}`), &raw)).To(Succeed())
		cfg, err := config.ToNodeCfg(raw)
		Expect(err).NotTo(HaveOccurred())
		temperature, ok := cfg.FindParam("Sensor", "Temperature")
		Expect(ok).To(BeTrue())
		Expect(*temperature.Bounds).To(Equal(config.NodeCfgParamBounds{Min: utils.Ptr(0.0), Max: utils.Ptr(50.0), Step: utils.Ptr(0.5)}))
	})

	DescribeTable("IntBounds should read only whole-number bounds", func(bounds *config.NodeCfgParamBounds, lo, hi, step int, ok bool) {
		gotLo, gotHi, gotStep, gotOK := config.NodeCfgDeviceParam{Bounds: bounds}.IntBounds()
		Expect([]interface{}{gotLo, gotHi, gotStep, gotOK}).To(Equal([]interface{}{lo, hi, step, ok}))
	},
		Entry("whole bounds written as floats", &config.NodeCfgParamBounds{Min: utils.Ptr(1.0), Max: utils.Ptr(5.0), Step: utils.Ptr(2.0)}, 1, 5, 2, true),
		Entry("a missing step, read as 1", &config.NodeCfgParamBounds{Min: utils.Ptr(0.0), Max: utils.Ptr(3.0)}, 0, 3, 1, true),
		Entry("a fractional step", &config.NodeCfgParamBounds{Min: utils.Ptr(0.0), Max: utils.Ptr(1.0), Step: utils.Ptr(0.1)}, 0, 0, 0, false),
		Entry("a fractional minimum", &config.NodeCfgParamBounds{Min: utils.Ptr(-0.5), Max: utils.Ptr(10.0)}, 0, 0, 0, false),
		Entry("a bound past the exact integers", &config.NodeCfgParamBounds{Min: utils.Ptr(0.0), Max: utils.Ptr(1e30)}, 0, 0, 0, false),
		Entry("no maximum", &config.NodeCfgParamBounds{Min: utils.Ptr(0.0)}, 0, 0, 0, false),
		Entry("no bounds", nil, 0, 0, 0, false),
	)
})
