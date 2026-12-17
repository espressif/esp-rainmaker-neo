// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("ParamsForControl", func() {
	cfg := config.NodeCfg{Devices: []config.NodeCfgDevice{
		{ID: "Light", Type: "esp.device.light", Params: []config.NodeCfgDeviceParam{
			{ID: "Power", Type: "esp.param.power", DataType: "bool"},
			{ID: "Brightness", Type: "esp.param.brightness", DataType: "int"},
		}},
		{ID: "Lamp", Type: "esp.device.light", Params: []config.NodeCfgDeviceParam{{ID: "On", Type: "esp.param.power", DataType: "bool"}}},
		{ID: "Fan", Type: "esp.device.fan", Params: []config.NodeCfgDeviceParam{{ID: "Speed", Type: "esp.param.speed", DataType: "int"}}},
	}}

	It("writes every device of the addressed type, by each param's own id", func() {
		control := map[string]interface{}{"esp.device.light": map[string]interface{}{"params": map[string]interface{}{"esp.param.power": true, "esp.param.brightness": 75}}}
		Expect(cfg.ParamsForControl(control)).To(Equal(map[string]interface{}{
			"Light": map[string]interface{}{"Power": true, "Brightness": 75},
			"Lamp":  map[string]interface{}{"On": true},
		}))
	})

	It("skips a device type the node lacks, a param type the device lacks, and a sub-key that is not params", func() {
		control := map[string]interface{}{
			"esp.device.heater": map[string]interface{}{"params": map[string]interface{}{"esp.param.power": true}},
			"esp.device.fan":    map[string]interface{}{"params": map[string]interface{}{"esp.param.power": true}, "cmd": map[string]interface{}{"esp.param.speed": 1}},
		}
		Expect(cfg.ParamsForControl(control)).To(BeNil())
	})

	It("is nil for an empty control message", func() {
		Expect(cfg.ParamsForControl(map[string]interface{}{})).To(BeNil())
	})
})
