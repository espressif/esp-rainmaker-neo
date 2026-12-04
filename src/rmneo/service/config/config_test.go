// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"context"
	"errors"
	"testing"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"

	"github.com/espressif/esp-rainmaker-neo/src/espuser/auth"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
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

			createdGroup, err := group.CreateGroupForUser(ownerCtx, "Test Group")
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
			createdGroup, err := group.CreateGroupForUser(ownerCtx, "Test Group")
			Expect(err).To(BeNil())
			Expect(createdGroup).ToNot(BeNil())
			groupID := createdGroup.GroupID

			// Add node to group
			test_utils.ManuallyAddNodeToGroup(context.Background(), groupID, testNodeID)

			// Share group with shared user
			ownerUser.Permissions.SetAllow(utils.GroupShare.String(), groupID)
			_, err = group.ShareGroup(ownerCtx, groupID, "shared-user", utils.GroupSecondaryAccess, auth.UserInfo{})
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
			createdGroup, err := group.CreateGroupForUser(ownerCtx, "Test Group")
			Expect(err).To(BeNil())
			Expect(createdGroup).ToNot(BeNil())
			groupID := createdGroup.GroupID

			// Create a subgroup
			createdSubgroup, err := group.CreateSubGroup(ownerCtx, groupID, "Test Subgroup")
			Expect(err).To(BeNil())
			Expect(createdSubgroup).ToNot(BeNil())
			subgroupID := createdSubgroup.SubGroupID

			// Add node to subgroup
			test_utils.ManuallyAddNodeToGroup(context.Background(), groupID, testNodeID)
			_, err = group.UpdateNodeAndSubgroup(ownerCtx, groupID, testNodeID, subgroupID, group_node_db.SubGroupOperationTypeAdd)
			Expect(err).To(BeNil())

			// Share subgroup with shared user
			ownerUser.Permissions.SetAllow(utils.GroupShare.String(), groupID)
			_, err = group.ShareSubGroup(ownerCtx, groupID, subgroupID, "shared-user", auth.UserInfo{})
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
			test_utils.ManuallyAddNodeToGroupWithCapabilities(rmngCtx.Context, testGroupID, testNodeID, group.MatterCapabilityName)

			cfg := validMatterConfig()
			err := configService.Put(rmngCtx, testNodeID, cfg)
			Expect(err).To(BeNil())

			data, err := configService.Get(rmngCtx, testNodeID)
			Expect(err).To(BeNil())
			Expect(data).To(Equal(cfg))
		})

		It("should reject a RainMaker node (rmng capability)", func() {
			test_utils.ManuallyAddNodeToGroupWithCapabilities(rmngCtx.Context, testGroupID, testNodeID, group.NodeCapabilityRMNG)

			err := configService.Put(rmngCtx, testNodeID, validMatterConfig())
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, config.ErrNotPureMatter)).To(BeTrue())
		})

		It("should reject a hybrid rmng+matter node", func() {
			test_utils.ManuallyAddNodeToGroupWithCapabilities(rmngCtx.Context, testGroupID, testNodeID, group.MatterCapabilityName, group.NodeCapabilityRMNG)

			err := configService.Put(rmngCtx, testNodeID, validMatterConfig())
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, config.ErrNotPureMatter)).To(BeTrue())
		})

		It("should reject a node that is not in any group", func() {
			err := configService.Put(rmngCtx, testNodeID, validMatterConfig())
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, config.ErrNotPureMatter)).To(BeTrue())
		})

		It("should reject a user without node access", func() {
			test_utils.ManuallyAddNodeToGroupWithCapabilities(rmngCtx.Context, testGroupID, testNodeID, group.MatterCapabilityName)

			unauthorizedCtx := rmngctx.NewRmngContext(user.NewUser("other-user-id"))
			err := configService.Put(unauthorizedCtx, testNodeID, validMatterConfig())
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
			Expect(err.Error()).To(ContainSubstring("only nodes can set their own config"))
		})
	})

	Describe("DeleteNodeConfig", func() {
		It("should allow node to delete its own config", func() {
			nodeCtx := rmngctx.NewRmngContext(node.NewNode(testNodeID))
			configService := config.NewConfigService()

			// First set some config
			testConfig := map[string]interface{}{
				"device": map[string]interface{}{
					"name": "Test Device",
					"type": "switch",
				},
			}

			_, err := configService.SetNodeConfig(nodeCtx, testConfig)
			Expect(err).To(BeNil())

			// Now delete the config
			err = configService.DeleteNodeConfig(nodeCtx)
			Expect(err).To(BeNil())

			// Verify the config was deleted
			data, err := configService.Get(rmngCtx, testNodeID)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("Node has no config"))
			Expect(data).To(BeNil())
		})

		It("should not allow user to delete node config", func() {
			userCtx := rmngctx.NewRmngContext(user.NewUser("test-user"))
			configService := config.NewConfigService()

			err := configService.DeleteNodeConfig(userCtx)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("only nodes can delete their own config"))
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
			Expect(*params[2].Bounds.Max).To(Equal(2))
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

			Expect(configService.SetNodeConfig(nodeCtx, cfgDoc())).To(BeNil())

			data, err := configService.Get(rmngCtx, testNodeID)
			Expect(err).To(BeNil())
			Expect(data).To(Equal(cfgDoc()))
		})
	})
})
