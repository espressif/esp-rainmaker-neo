// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// lightDevice is a device whose user-visible name lives where it really does in rmng: in the
// Name parameter, not in the config, which carries only ids and types.
func lightDevice() DeviceInfo {
	device := DeviceInfo{
		NodeID:  "node-1",
		GroupID: "group-1",
		Name:    "Hall Node",
		Type:    "esp.node.lightbulb",
		Params: map[string]interface{}{
			"Light": map[string]interface{}{"Name": "Reading Lamp", "Power": true, "Brightness": 75},
		},
		Config: map[string]interface{}{
			"info":    map[string]interface{}{"name": "Hall Node", "type": "esp.node.lightbulb"},
			"devices": []interface{}{map[string]interface{}{"id": "Light", "type": "esp.device.lightbulb"}},
		},
	}
	// readDevice keeps the parsed config beside the raw one; the fixture has to do the same.
	cfg, err := config.ToNodeCfg(device.Config)
	Expect(err).NotTo(HaveOccurred())
	device.cfg = &cfg
	return device
}

var _ = Describe("Device name matching", func() {
	DescribeTable("matches the names a user would actually say",
		func(wanted string, expected bool) {
			Expect(matchesDeviceName(lightDevice(), wanted)).To(Equal(expected))
		},
		Entry("the Name parameter in full", "Reading Lamp", true),
		Entry("part of the Name parameter", "reading", true),
		Entry("the Name parameter ignoring case", "READING LAMP", true),
		Entry("surrounding whitespace", "  lamp  ", true),
		Entry("the node's own name from config", "hall", true),
		Entry("the device key inside the node", "light", true),
		Entry("something the device is not called", "kettle", false),
		// A model cannot tell a rmng node id from a name by looking at it, so it puts whatever
		// the user typed in name. These are the exact shapes the eval saw fail.
		Entry("the node id in full", "node-1", true),
		Entry("part of the node id", "node-", true),
		Entry("the node id ignoring case", "NODE-1", true),
	)

	It("still matches by node id when the device has reported nothing at all", func() {
		// The worst case: a node that has never reported has no Name parameter and no config, so
		// its id is the only thing left to match. Missing it here is what told a user their
		// device does not exist.
		bare := DeviceInfo{NodeID: "node-silent", GroupID: "group-1"}
		Expect(matchesDeviceName(bare, "node-silent")).To(BeTrue())
		Expect(matchesDeviceName(bare, "something-else")).To(BeFalse())
	})

	It("does not match a device that has reported no params", func() {
		device := lightDevice()
		device.Params = nil
		device.Name = ""
		Expect(matchesDeviceName(device, "lamp")).To(BeFalse())
	})

	It("ignores a params entry that is not an object", func() {
		device := lightDevice()
		device.Params = map[string]interface{}{"Broken": "not-an-object"}
		device.Name = ""
		Expect(matchesDeviceName(device, "lamp")).To(BeFalse())
	})
})

var _ = Describe("Device type matching", func() {
	DescribeTable("matches on both the node type and the device types inside it",
		func(wanted string, expected bool) {
			Expect(matchesDeviceType(lightDevice(), wanted)).To(Equal(expected))
		},
		Entry("a bare word", "lightbulb", true),
		Entry("the full device type", "esp.device.lightbulb", true),
		Entry("ignoring case", "LIGHTBULB", true),
		Entry("a type the node does not have", "thermostat", false),
	)

	It("does not match a node that has never sent its config", func() {
		device := lightDevice()
		device.Config, device.cfg = nil, nil
		device.Type = ""
		Expect(matchesDeviceType(device, "lightbulb")).To(BeFalse())
	})
})

var _ = Describe("Field projection", func() {
	var row map[string]interface{}

	BeforeEach(func() {
		var err error
		row, err = deviceToMap(lightDevice())
		Expect(err).NotTo(HaveOccurred())
	})

	It("returns the whole row when nothing is requested", func() {
		Expect(projectFields(row, "")).To(Equal(row))
	})

	It("keeps only the requested top-level fields", func() {
		Expect(projectFields(row, "node_id,group_id")).To(Equal(map[string]interface{}{
			"node_id":  "node-1",
			"group_id": "group-1",
		}))
	})

	It("returns a dot path under the path it was asked for", func() {
		Expect(projectFields(row, "params.Light.Power")).To(Equal(map[string]interface{}{
			"params.Light.Power": true,
		}))
	})

	It("tolerates whitespace around the field names", func() {
		Expect(projectFields(row, " node_id , group_id ")).To(HaveLen(2))
	})

	DescribeTable("drops a field the row does not have rather than erroring",
		func(fields string) {
			Expect(projectFields(row, fields)).To(BeEmpty())
		},
		Entry("unknown top-level field", "not_a_field"),
		Entry("path through a missing key", "params.Kettle.Power"),
		Entry("path through a leaf", "node_id.deeper"),
	)

	It("treats a fields value that names nothing as no projection at all", func() {
		// Returning an empty row here would silently hide every device behind a typo.
		Expect(projectFields(row, ",,,")).To(Equal(row))
	})
})

var _ = Describe("Trailing helpers", func() {
	DescribeTable("SplitIDs takes the comma form a model is told to send",
		func(given string, expected []string) {
			Expect(SplitIDs(given)).To(Equal(expected))
		},
		Entry("a single id", "node-1", []string{"node-1"}),
		Entry("several ids", "node-1,node-2", []string{"node-1", "node-2"}),
		Entry("ids with spaces", "node-1, node-2 , node-3", []string{"node-1", "node-2", "node-3"}),
		Entry("stray commas are dropped", ",node-1,,node-2,", []string{"node-1", "node-2"}),
		Entry("empty input yields nothing", "", nil),
		Entry("whitespace only yields nothing", "  ,  ", nil),
	)
})

var _ = Describe("Page options", func() {
	DescribeTable("resolves the row shape and clamps the page size",
		func(detail string, limit int, expectedDetail string, expectedLimit int) {
			resolvedDetail, resolvedLimit, err := pageOptions(detail, limit)
			Expect(err).NotTo(HaveOccurred())
			Expect(resolvedDetail).To(Equal(expectedDetail))
			Expect(resolvedLimit).To(Equal(expectedLimit))
		},
		Entry("defaults", "", 0, detailFull, defaultPageSize),
		Entry("a negative page_size is the default", "", -3, detailFull, defaultPageSize),
		Entry("summary within range", detailSummary, 5, detailSummary, 5),
		Entry("above the maximum", detailFull, 500, detailFull, maxPageSize),
	)

	It("rejects a detail it does not know", func() {
		_, _, err := pageOptions("everything", 0)
		Expect(err).To(HaveOccurred())
		Expect(IsGuidance(err)).To(BeTrue())
	})
})

var _ = Describe("Known total", func() {
	DescribeTable("is reported only when it costs no further reads",
		func(filter DeviceFilter, start, next, returned int, expected int, known bool) {
			total, ok := knownTotal(filter, 10, start, next, returned)
			Expect(ok).To(Equal(known))
			Expect(total).To(Equal(expected))
		},
		Entry("no filter, any page", DeviceFilter{}, 4, 6, 2, 10, true),
		Entry("room filter alone is applied before reading", DeviceFilter{SubgroupID: "room"}, 0, 2, 2, 10, true),
		Entry("name filter, one page covered everything", DeviceFilter{Name: "lamp"}, 0, 10, 3, 3, true),
		Entry("name filter, more devices left", DeviceFilter{Name: "lamp"}, 0, 6, 2, 0, false),
		Entry("type filter, a later page", DeviceFilter{Type: "light"}, 4, 10, 1, 0, false),
	)
})

var _ = Describe("Candidate selection", func() {
	It("orders and de-duplicates explicit node ids, since the cursor is a position in that order", func() {
		index := nodeIndex{"node-a": {}, "node-b": {}, "node-c": {}}
		candidates, err := selectCandidates(index, DeviceFilter{NodeIDs: []string{"node-c", "node-a", "node-c"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(candidates).To(Equal([]string{"node-a", "node-c"}))
	})
})

var _ = Describe("Summary rows", func() {
	It("names the device as the user sees it and keeps the set_params key", func() {
		device := lightDevice()
		device.SubgroupNames = []string{"Hall"}
		Expect(json.Marshal(summarizeDevice(device))).To(MatchJSON(`{
			"node_id": "node-1", "group_id": "group-1", "name": "Reading Lamp", "device": "Light",
			"type": "esp.node.lightbulb", "connected": false, "subgroup_names": ["Hall"]
		}`))
	})

	It("lists every device of a node that hosts several", func() {
		device := lightDevice()
		device.cfg.Devices = append(device.cfg.Devices, config.NodeCfgDevice{ID: "Fan", Type: "esp.device.fan"})
		Expect(summarizeDevice(device).Devices).To(Equal([]deviceSummary{
			{Device: "Light", Type: "esp.device.lightbulb", Name: "Reading Lamp"},
			{Device: "Fan", Type: "esp.device.fan"},
		}))
	})

	It("falls back to the node name and keeps a read error", func() {
		device := DeviceInfo{NodeID: "node-2", GroupID: "group-1", Name: "Bare Node", Error: "failed to read device state"}
		Expect(json.Marshal(summarizeDevice(device))).To(MatchJSON(`{
			"node_id": "node-2", "group_id": "group-1", "name": "Bare Node", "connected": false,
			"error": "failed to read device state"
		}`))
	})

	It("gives fields precedence over detail", func() {
		row, err := shapeDevice(lightDevice(), "node_id", detailSummary)
		Expect(err).NotTo(HaveOccurred())
		Expect(row).To(MatchJSON(`{"node_id": "node-1"}`))
	})
})

var _ = Describe("Page filling", func() {
	// A reader over fake devices whose encoded size the test controls, recording every batch it
	// was asked for so a spec can pin what a page costs.
	type fakeReader struct {
		batches [][]string
		sizes   map[string]int
	}
	newReader := func(sizes map[string]int) *fakeReader { return &fakeReader{sizes: sizes} }
	read := func(r *fakeReader) func([]string) ([]DeviceInfo, error) {
		return func(nodeIDs []string) ([]DeviceInfo, error) {
			r.batches = append(r.batches, nodeIDs)
			devices := make([]DeviceInfo, 0, len(nodeIDs))
			for _, nodeID := range nodeIDs {
				devices = append(devices, DeviceInfo{NodeID: nodeID})
			}
			return devices, nil
		}
	}
	// row keeps the devices in keep and pads each row to the size the reader was given.
	row := func(r *fakeReader, keep func(string) bool) func(DeviceInfo) (json.RawMessage, bool, error) {
		return func(device DeviceInfo) (json.RawMessage, bool, error) {
			if !keep(device.NodeID) {
				return nil, false, nil
			}
			padding := strings.Repeat("x", r.sizes[device.NodeID])
			return json.RawMessage(`{"node_id":"` + device.NodeID + `","pad":"` + padding + `"}`), true, nil
		}
	}
	all := func(string) bool { return true }
	ids := func(rows []json.RawMessage) []string {
		var out []string
		for _, raw := range rows {
			var r struct {
				NodeID string `json:"node_id"`
			}
			Expect(json.Unmarshal(raw, &r)).To(Succeed())
			out = append(out, r.NodeID)
		}
		return out
	}

	It("reads exactly the devices it returns when nothing is filtered", func() {
		reader := newReader(nil)
		fill, err := fillPage([]string{"a", "b", "c", "d", "e"}, 2, read(reader), row(reader, all))
		Expect(err).NotTo(HaveOccurred())
		Expect(ids(fill.rows)).To(Equal([]string{"a", "b"}))
		Expect(fill.consumed).To(Equal(2))
		Expect(fill.read).To(Equal(2))
		Expect(reader.batches).To(Equal([][]string{{"a", "b"}}))
	})

	It("reads in batches sized to the room left when a filter drops devices", func() {
		reader := newReader(nil)
		isLamp := func(id string) bool { return id != "b" && id != "c" }
		fill, err := fillPage([]string{"a", "b", "c", "d", "e"}, 2, read(reader), row(reader, isLamp))
		Expect(err).NotTo(HaveOccurred())
		Expect(ids(fill.rows)).To(Equal([]string{"a", "d"}))
		// a matched, b did not: one row short, so the next batch is one device, and so on.
		Expect(reader.batches).To(Equal([][]string{{"a", "b"}, {"c"}, {"d"}}))
		Expect(fill.consumed).To(Equal(4))
		Expect(fill.read).To(Equal(4))
	})

	It("consumes every candidate when the page is not filled", func() {
		reader := newReader(nil)
		fill, err := fillPage([]string{"a", "b"}, 5, read(reader), row(reader, all))
		Expect(err).NotTo(HaveOccurred())
		Expect(fill.rows).To(HaveLen(2))
		Expect(fill.consumed).To(Equal(2))
	})

	It("ends the page at the byte budget but never returns an empty page", func() {
		reader := newReader(map[string]int{"a": maxPageBytes, "b": 10, "c": 10})
		fill, err := fillPage([]string{"a", "b", "c"}, 3, read(reader), row(reader, all))
		Expect(err).NotTo(HaveOccurred())
		Expect(ids(fill.rows)).To(Equal([]string{"a"}))
		// The page stopped at b, so the next page starts there; the batch had read c already.
		Expect(fill.consumed).To(Equal(1))
		Expect(fill.read).To(Equal(3))
		Expect(fill.bytes).To(BeNumerically(">", maxPageBytes))
	})

	It("fits as many rows as the budget allows", func() {
		half := maxPageBytes/2 - 40
		reader := newReader(map[string]int{"a": half, "b": half, "c": half})
		fill, err := fillPage([]string{"a", "b", "c"}, 3, read(reader), row(reader, all))
		Expect(err).NotTo(HaveOccurred())
		Expect(ids(fill.rows)).To(Equal([]string{"a", "b"}))
		Expect(fill.consumed).To(Equal(2))
		Expect(fill.bytes).To(BeNumerically("<=", maxPageBytes))
	})

	It("returns an empty page, not nil rows, for no candidates", func() {
		reader := newReader(nil)
		fill, err := fillPage(nil, 5, read(reader), row(reader, all))
		Expect(err).NotTo(HaveOccurred())
		Expect(fill.rows).To(BeEmpty())
		Expect(fill.rows).NotTo(BeNil())
		Expect(reader.batches).To(BeEmpty())
	})

	It("propagates a read failure", func() {
		failing := func([]string) ([]DeviceInfo, error) { return nil, errors.New("dynamodb down") }
		_, err := fillPage([]string{"a"}, 5, failing, row(newReader(nil), all))
		Expect(err).To(MatchError("dynamodb down"))
	})
})
