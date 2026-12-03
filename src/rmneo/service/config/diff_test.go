// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("DiffDevices", func() {
	light := func(id string) config.NodeCfgDevice {
		return config.NodeCfgDevice{
			ID: id, Type: "esp.device.lightbulb", Primary: "Power",
			Params: []config.NodeCfgDeviceParam{
				{ID: "Power", Type: "esp.param.power", DataType: "bool", Properties: []string{"write", "read"}},
				{ID: "Name", Type: "esp.param.name", DataType: "string"},
			},
		}
	}

	It("reports no change for identical configs even when param order differs", func() {
		reordered := light("A")
		reordered.Params[0], reordered.Params[1] = reordered.Params[1], reordered.Params[0]

		diff := config.DiffDevices(config.NodeCfg{Devices: []config.NodeCfgDevice{light("A")}}, config.NodeCfg{Devices: []config.NodeCfgDevice{reordered}})
		Expect(diff.HasChanges()).To(BeFalse())
	})

	It("reports added, removed and changed devices", func() {
		edited := light("Edit")
		edited.Type = "esp.device.switch"

		diff := config.DiffDevices(
			config.NodeCfg{Devices: []config.NodeCfgDevice{light("Keep"), light("Drop"), light("Edit")}},
			config.NodeCfg{Devices: []config.NodeCfgDevice{light("Keep"), edited, light("New")}},
		)
		Expect(diff.HasChanges()).To(BeTrue())
		Expect(diff.Added).To(Equal([]string{"New"}))
		Expect(diff.Removed).To(Equal([]string{"Drop"}))
		Expect(diff.Changed).To(Equal([]string{"Edit"}))
	})

	It("treats every device as added on a first config", func() {
		diff := config.DiffDevices(config.NodeCfg{}, config.NodeCfg{Devices: []config.NodeCfgDevice{light("A"), light("B")}})
		Expect(diff.Added).To(Equal([]string{"A", "B"}))
		Expect(diff.Removed).To(BeEmpty())
		Expect(diff.Changed).To(BeEmpty())
	})
})

var _ = Describe("NodeCfg.WithDevices", func() {
	It("keeps only the named devices, in config order, and the rest of the config", func() {
		cfg := config.NodeCfg{Devices: []config.NodeCfgDevice{{ID: "A"}, {ID: "B"}, {ID: "C"}}, Info: config.NodeCfgInfo{Model: "m"}}
		got := cfg.WithDevices([]string{"C", "A"})
		Expect(got.Devices).To(Equal([]config.NodeCfgDevice{{ID: "A"}, {ID: "C"}}))
		Expect(got.Info.Model).To(Equal("m"))
		Expect(cfg.Devices).To(HaveLen(3))
	})
})
