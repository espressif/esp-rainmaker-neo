// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package sidewalk_test

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/codec"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

var _ = Describe("LoadNodeConfig", func() {
	const nodeID = "a1b2c3d4-e5f6-4a1b-8c2d-3e4f5a6b7c8d"

	light := func(params ...map[string]interface{}) map[string]interface{} {
		list := make([]interface{}, len(params))
		for i, paramDoc := range params {
			list[i] = paramDoc
		}
		return map[string]interface{}{"devices": []interface{}{map[string]interface{}{"id": "Light", "params": list}}}
	}
	power := map[string]interface{}{"id": "Power", "type": "esp.param.power", "data_type": "bool", codec.CodeField: 1}

	// Stored as the upload route stores it: decoded JSON.
	store := func(doc map[string]interface{}) {
		testNode := node.NewNode(nodeID)
		_, err := config.NewConfigService().SetNodeConfig(rmngctx.NewRmngContextWithNode(context.Background(), testNode, nodeID), doc)
		Expect(err).NotTo(HaveOccurred())
	}
	load := func() (*config.NodeCfg, codec.KeyTable, error) {
		_, cfg, keys, err := sidewalk.LoadNodeConfig(rmngctx.NewRmngContextWithCtx(context.Background(), utils.NewSystemActor()), nodeID)
		return cfg, keys, err
	}

	BeforeEach(func() {
		test_utils.TestSetup()
	})

	It("should return the stored config and its key table", func() {
		store(light(power))
		cfg, keys, err := load()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Devices).To(HaveLen(1))
		_, ok := keys.Lookup("Light", "Power")
		Expect(ok).To(BeTrue())
	})

	It("should accept a config that gives every parameter a code, as firmware does", func() {
		store(light(power,
			map[string]interface{}{"id": "Name", "type": "esp.param.name", "data_type": "string", codec.CodeField: 2},
			map[string]interface{}{"id": "Effect", "data_type": "string", codec.CodeField: 3},
			map[string]interface{}{"id": "Schedules", "data_type": "array", codec.CodeField: 4},
			map[string]interface{}{"id": "Mode", "data_type": "string", "valid_strs": []interface{}{"off", "heat"}, codec.CodeField: 5},
		))
		_, keys, err := load()
		Expect(err).NotTo(HaveOccurred())
		_, ok := keys.Lookup("Light", "Effect")
		Expect(ok).To(BeFalse())
		mode, ok := keys.Lookup("Light", "Mode")
		Expect(ok).To(BeTrue())
		Expect(mode.Type).To(Equal(codec.TypeEnum))
		Expect(mode.Strs).To(Equal([]string{"off", "heat"}))
	})

	It("should ignore a malformed valid_strs on a parameter that never travels, and refuse it on one that does", func() {
		store(light(power, map[string]interface{}{"id": "Name", "type": "esp.param.name", "data_type": "String", "valid_strs": "off"}))
		cfg, keys, err := load()
		Expect(err).NotTo(HaveOccurred())
		Expect(keys.StaysInCloud("Light", "Name")).To(BeTrue())
		name, ok := cfg.FindParam("Light", "Name")
		Expect(ok).To(BeTrue())
		Expect(name.DataType).To(Equal(config.DataTypeString))
		Expect(name.ValidStrs).To(BeNil())

		store(light(map[string]interface{}{"id": "Mode", "data_type": "string", "valid_strs": "off", codec.CodeField: 5}))
		_, _, err = load()
		Expect(errors.Is(err, sidewalk.ErrInvalidConfig)).To(BeTrue())
	})

	DescribeTable("should keep a node usable when a bound is not an integer core can hold", func(bounds, want map[string]interface{}) {
		store(light(power, map[string]interface{}{"id": "Level", "data_type": "float", "bounds": bounds, codec.CodeField: 2}))
		cfg, keys, err := load()
		Expect(err).NotTo(HaveOccurred())
		for _, id := range []string{"Power", "Level"} {
			_, ok := keys.Lookup("Light", id)
			Expect(ok).To(BeTrue(), id)
		}
		level, ok := cfg.FindParam("Light", "Level")
		Expect(ok).To(BeTrue())
		var got map[string]interface{}
		Expect(utils.ConvertAnyToAny(level.Bounds, &got)).To(Succeed())
		Expect(got).To(Equal(want))
	},
		Entry("a fractional step", map[string]interface{}{"min": 0, "max": 1, "step": 0.1}, map[string]interface{}{"min": 0.0, "max": 1.0}),
		Entry("a fractional minimum", map[string]interface{}{"min": -0.5, "max": 10}, map[string]interface{}{"max": 10.0}),
		Entry("a bound past the integers", map[string]interface{}{"min": 0, "max": 1e30}, map[string]interface{}{"min": 0.0}),
		Entry("a string", map[string]interface{}{"min": "0", "max": 5}, map[string]interface{}{"max": 5.0}),
	)

	It("should mark a node with no stored config as unusable, which no retry fixes", func() {
		_, _, err := load()
		Expect(errors.Is(err, sidewalk.ErrNoUsableConfig)).To(BeTrue())
		Expect(errors.Is(err, sidewalk.ErrInvalidConfig)).To(BeFalse())
	})

	It("should return the record it read alongside an unusable config", func() {
		store(map[string]interface{}{"devices": "not a list"})
		details, _, _, err := sidewalk.LoadNodeConfig(rmngctx.NewRmngContextWithCtx(context.Background(), utils.NewSystemActor()), nodeID)
		Expect(errors.Is(err, sidewalk.ErrNoUsableConfig)).To(BeTrue())
		Expect(details).NotTo(BeNil())
		Expect(details.GetServiceData("config")).NotTo(BeNil())
	})

	It("should return a failed read unmarked, so it is retried", func() {
		store(light(power))
		awscommon.GetDynamoDBClient().(*mock.DynamoDBMock).NextGetItemError = errors.New("ProvisionedThroughputExceededException")
		_, _, err := load()
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, sidewalk.ErrNoUsableConfig)).To(BeFalse())
	})

	It("should mark a config that does not decode as unusable, not as invalid", func() {
		store(map[string]interface{}{"devices": "not a list"})
		_, _, err := load()
		Expect(errors.Is(err, sidewalk.ErrNoUsableConfig)).To(BeTrue())
		Expect(errors.Is(err, sidewalk.ErrInvalidConfig)).To(BeFalse())
	})

	It("should mark a config that builds no key table as invalid, which is also unusable", func() {
		store(light(power, map[string]interface{}{"id": "On", "data_type": "bool", codec.CodeField: 1}))
		_, _, err := load()
		Expect(errors.Is(err, sidewalk.ErrInvalidConfig)).To(BeTrue())
		Expect(errors.Is(err, sidewalk.ErrNoUsableConfig)).To(BeTrue())
	})
})
