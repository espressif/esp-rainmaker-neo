// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package codec_test

import (
	"fmt"
	"math"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/sidewalk/codec"
)

func TestSidewalkCodec(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Sidewalk Codec Suite")
}

// param is one config parameter as the upload route stores it; a nil code leaves CodeField out.
func param(id, paramType, dataType string, code any) map[string]interface{} {
	paramDoc := map[string]interface{}{"id": id, "type": paramType, "data_type": dataType}
	if code != nil {
		paramDoc[codec.CodeField] = code
	}
	return paramDoc
}

// withStrs gives paramDoc a valid_strs, as given.
func withStrs(paramDoc map[string]interface{}, strs any) map[string]interface{} {
	paramDoc["valid_strs"] = strs
	return paramDoc
}

// strs is a valid_strs as decoded JSON stores it.
func strs(values ...string) []interface{} {
	out := make([]interface{}, len(values))
	for i, value := range values {
		out[i] = value
	}
	return out
}

func owner(id string, params ...map[string]interface{}) map[string]interface{} {
	list := make([]interface{}, len(params))
	for i, paramDoc := range params {
		list[i] = paramDoc
	}
	return map[string]interface{}{"id": id, "params": list}
}

func list(owners ...map[string]interface{}) []interface{} {
	out := make([]interface{}, len(owners))
	for i, ownerDoc := range owners {
		out[i] = ownerDoc
	}
	return out
}

func devices(owners ...map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{"devices": list(owners...)}
}

// modes is Thermostat.Mode's valid_strs: "heat" is index 1, as in the firmware spec.
var modes = []string{"off", "heat", "cool", "auto"}

// node is the firmware spec's reference config, codes in config order: Switch 1.Power = 1 to Thermostat.Mode = 12.
func node() map[string]interface{} {
	return devices(
		owner("Switch 1", param("Power", "esp.param.power", "bool", 1)),
		owner("Switch 2", param("Power", "esp.param.power", "bool", 2)),
		owner("Dimmer", param("Power", "esp.param.power", "bool", 3), param("Brightness", "esp.param.brightness", "int", 4)),
		owner("Light",
			param("Power", "esp.param.power", "bool", 5),
			param("Brightness", "esp.param.brightness", "int", 6),
			param("Hue", "esp.param.hue", "int", 7),
			param("Saturation", "esp.param.saturation", "int", 8)),
		owner("Thermostat",
			param("Power", "esp.param.power", "bool", 9),
			param("Setpoint", "esp.param.setpoint-temperature", "float", 10),
			param("Temperature", "esp.param.temperature", "float", 11),
			withStrs(param("Mode", "esp.param.mode", "string", 12), strs(modes...))),
	)
}

// fullNode is the spec's whole-node from-node message: all twelve parameters, 33 bytes.
var fullNode = []byte{
	0xAC,
	0x01, 0xF4, 0x02, 0xF5, 0x03, 0xF5, 0x04, 0x18, 0x3C,
	0x05, 0xF5, 0x06, 0x18, 0x50, 0x07, 0x18, 0xD2, 0x08, 0x18, 0x5A,
	0x09, 0xF5, 0x0A, 0xF9, 0x4D, 0xA0, 0x0B, 0xF9, 0x4E, 0x00, 0x0C, 0x01,
}

// decodeFrame is DecodeFromNode's entries alone.
func decodeFrame(frame []byte, keys codec.KeyTable) ([]codec.Entry, error) {
	decoded, err := codec.DecodeFromNode(frame, keys)
	return decoded.Entries, err
}

// update is a params write, device -> param -> value, each value typed as a decode returns it.
type update map[string]map[string]interface{}

func lookup(table codec.KeyTable, device, param string, value interface{}) codec.Entry {
	entry, ok := table.Lookup(device, param)
	ExpectWithOffset(1, ok).To(BeTrue(), "%s.%s", device, param)
	entry.Value = value
	return entry
}

var _ = Describe("BuildKeyTable", func() {
	It("should use each parameter's code as given", func() {
		table, err := codec.BuildKeyTable(node())
		Expect(err).NotTo(HaveOccurred())
		Expect(lookup(table, "Switch 1", "Power", nil)).To(Equal(codec.Entry{ID: 1, Device: "Switch 1", Param: "Power", Type: codec.TypeBool}))
		Expect(lookup(table, "Light", "Brightness", nil)).To(Equal(codec.Entry{ID: 6, Device: "Light", Param: "Brightness", Type: codec.TypeInt}))
		Expect(lookup(table, "Thermostat", "Setpoint", nil)).To(Equal(codec.Entry{ID: 10, Device: "Thermostat", Param: "Setpoint", Type: codec.TypeFloat}))
		Expect(lookup(table, "Thermostat", "Mode", nil)).To(Equal(codec.Entry{ID: 12, Device: "Thermostat", Param: "Mode", Type: codec.TypeEnum, Strs: modes}))
	})

	It("should read ids from devices and services alike", func() {
		doc := devices(owner("Heater", param("Speed", "esp.param.speed", "int", 3)))
		doc["services"] = list(owner("System", param("Factory-Reset", "esp.param.factory-reset", "bool", 4)))
		table, err := codec.BuildKeyTable(doc)
		Expect(err).NotTo(HaveOccurred())
		Expect(lookup(table, "Heater", "Speed", nil).ID).To(Equal(uint8(3)))
		Expect(lookup(table, "System", "Factory-Reset", nil).ID).To(Equal(uint8(4)))
	})

	It("should accept both ends of the id range, a stored id read back as a float included", func() {
		table, err := codec.BuildKeyTable(devices(owner("D",
			param("A", "", "bool", 0), param("B", "", "bool", float64(255)))))
		Expect(err).NotTo(HaveOccurred())
		Expect(lookup(table, "D", "A", nil).ID).To(Equal(uint8(0)))
		Expect(lookup(table, "D", "B", nil).ID).To(Equal(uint8(255)))
	})

	It("should not carry a parameter with no id, or a null one", func() {
		table, err := codec.BuildKeyTable(devices(owner("Light",
			param("Power", "esp.param.power", "bool", 1),
			param("Brightness", "esp.param.brightness", "int", nil),
			map[string]interface{}{"id": "Hue", "type": "esp.param.hue", "data_type": "int", codec.CodeField: nil},
			param("Mode", "esp.param.mode", "string", nil),
			param("Schedules", "", "array", nil),
		)))
		Expect(err).NotTo(HaveOccurred())
		lookup(table, "Light", "Power", nil)
		for _, paramName := range []string{"Brightness", "Hue", "Mode", "Schedules", "Missing"} {
			_, ok := table.Lookup("Light", paramName)
			Expect(ok).To(BeFalse(), paramName)
		}
	})

	It("should never carry a name, whether or not it has an id", func() {
		table, err := codec.BuildKeyTable(devices(
			owner("Light", param("Name", "esp.param.name", "string", 7), param("Power", "esp.param.power", "bool", 1)),
			owner("Fan", param("Name", "esp.param.name", "string", nil)),
		))
		Expect(err).NotTo(HaveOccurred())
		for _, deviceName := range []string{"Light", "Fan"} {
			_, ok := table.Lookup(deviceName, "Name")
			Expect(ok).To(BeFalse(), deviceName)
		}
		_, err = decodeFrame([]byte{0xA1, 0x07, 0x60}, table)
		Expect(err).To(MatchError(codec.ErrUnknownKey))
	})

	It("should refuse an id two parameters share, across devices and services", func() {
		doc := devices(owner("Light", param("Power", "esp.param.power", "bool", 1)))
		doc["services"] = list(owner("System", param("Reboot", "esp.param.reboot", "bool", 1)))
		_, err := codec.BuildKeyTable(doc)
		Expect(err).To(MatchError(codec.ErrDuplicateID))
		Expect(err.Error()).To(ContainSubstring("Light.Power and System.Reboot"))
	})

	DescribeTable("should refuse an id that is not an integer from 0 to 255",
		func(id any) {
			_, err := codec.BuildKeyTable(devices(owner("Light", param("Power", "esp.param.power", "bool", id))))
			Expect(err).To(MatchError(codec.ErrInvalidID))
		},
		Entry("above 255", 256),
		Entry("negative", -1),
		Entry("far out of range", 1e21),
		Entry("fractional", 1.5),
		Entry("a non-numeric string", "abc"),
		Entry("an empty string", ""),
		Entry("a string with a leading space", " 6"),
		Entry("a string with a trailing space", "6 "),
		Entry("a signed string", "+6"),
		Entry("a negative string", "-6"),
		Entry("a fractional string", "6.0"),
		Entry("a hex string", "0x6"),
		Entry("an exponent string", "6e0"),
		Entry("a string above 255", "256"),
		Entry("a string of four digits", "0006"),
		Entry("a string of non-ASCII digits", "٦"),
		Entry("a string of full-width digits", "６"),
		Entry("a bool", true),
		Entry("a list", []interface{}{1}),
		Entry("an object", map[string]interface{}{"id": 1}),
	)

	It("should accept a code given as a numeric string (the config form firmware writes)", func() {
		table, err := codec.BuildKeyTable(devices(owner("Light",
			param("Power", "esp.param.power", "bool", "5"),
			param("Brightness", "esp.param.brightness", "int", "6"),
		)))
		Expect(err).NotTo(HaveOccurred())
		Expect(lookup(table, "Light", "Power", nil).ID).To(Equal(uint8(5)))
		Expect(lookup(table, "Light", "Brightness", nil).ID).To(Equal(uint8(6)))
	})

	It("should read a string code of one to three digits, leading zeros included", func() {
		table, err := codec.BuildKeyTable(devices(owner("D",
			param("A", "", "bool", "0"), param("B", "", "bool", "06"), param("C", "", "bool", "255"), param("E", "", "bool", "007"))))
		Expect(err).NotTo(HaveOccurred())
		Expect(lookup(table, "D", "A", nil).ID).To(Equal(uint8(0)))
		Expect(lookup(table, "D", "B", nil).ID).To(Equal(uint8(6)))
		Expect(lookup(table, "D", "C", nil).ID).To(Equal(uint8(255)))
		Expect(lookup(table, "D", "E", nil).ID).To(Equal(uint8(7)))
	})

	DescribeTable("should refuse two codes that read as one id, whatever their form",
		func(first, second any) {
			_, err := codec.BuildKeyTable(devices(owner("Light",
				param("Power", "esp.param.power", "bool", first),
				param("Brightness", "esp.param.brightness", "int", second))))
			Expect(err).To(MatchError(codec.ErrDuplicateID))
			Expect(err.Error()).To(ContainSubstring("6 is Light.Power and Light.Brightness"))
		},
		Entry("a string and an integer", "6", 6),
		Entry("a string with a leading zero and one without", "06", "6"),
		Entry("an integer and a string with a leading zero", 6, "006"),
	)

	It("should skip a code on a name, a free-form string, an array or an object, and carry the rest", func() {
		table, err := codec.BuildKeyTable(devices(owner("Light",
			param("Name", "esp.param.name", "string", 1),
			param("Power", "esp.param.power", "bool", 2),
			param("Effect", "esp.param.mode", "string", 3),
			param("Schedules", "esp.param.schedules", "array", 4),
			param("Scene", "", "object", 5),
			param("Brightness", "esp.param.brightness", "int", 6),
		)))
		Expect(err).NotTo(HaveOccurred())
		Expect(lookup(table, "Light", "Power", nil).ID).To(Equal(uint8(2)))
		Expect(lookup(table, "Light", "Brightness", nil).ID).To(Equal(uint8(6)))
		for _, paramName := range []string{"Name", "Effect", "Schedules", "Scene"} {
			_, ok := table.Lookup("Light", paramName)
			Expect(ok).To(BeFalse(), paramName)
		}
		for _, id := range []byte{1, 3, 4, 5} {
			_, err = decodeFrame([]byte{0xA1, id, 0x00}, table)
			Expect(err).To(MatchError(codec.ErrUnknownKey), "%d", id)
		}
	})

	It("should mark a name, a free-form string, an array and an object as staying in the cloud, with or without a code", func() {
		table, err := codec.BuildKeyTable(devices(owner("Light",
			param("Name", "esp.param.name", "string", 1),
			param("Effect", "esp.param.effect", "string", nil),
			withStrs(param("Preset", "", "string", 3), []interface{}{}),
			withStrs(param("Label", "", "String", 5), nil),
			param("Schedules", "esp.param.schedules", "array", 4),
			param("Scene", "", "object", nil),
			param("Power", "esp.param.power", "bool", 2),
			param("Brightness", "esp.param.brightness", "int", nil),
			withStrs(param("Mode", "esp.param.mode", "string", nil), strs("off", "heat")),
		)))
		Expect(err).NotTo(HaveOccurred())
		// An empty or null valid_strs is a free-form string, and the data_type matches in any case.
		for _, paramName := range []string{"Name", "Effect", "Preset", "Label", "Schedules", "Scene"} {
			Expect(table.StaysInCloud("Light", paramName)).To(BeTrue(), paramName)
		}
		// A travelling type is never cloud-written, coded or not: without a code it cannot be carried at all.
		for _, paramName := range []string{"Power", "Brightness", "Mode", "Undeclared"} {
			Expect(table.StaysInCloud("Light", paramName)).To(BeFalse(), paramName)
		}
		Expect(table.StaysInCloud("Fan", "Name")).To(BeFalse())
	})

	It("should not check a code that never reaches the radio", func() {
		_, err := codec.BuildKeyTable(devices(owner("Light",
			param("Power", "esp.param.power", "bool", 1),
			param("Name", "esp.param.name", "string", 1),
			param("Effect", "esp.param.mode", "string", 256),
			param("Schedules", "esp.param.schedules", "array", "x"),
			param("Scene", "", "object", 1),
			withStrs(param("Preset", "", "string", -1), []interface{}{}),
		)))
		Expect(err).NotTo(HaveOccurred())
	})

	It("should fold data types ASCII-only, as firmware compares", func() {
		Expect(codec.ValueTypeFor("BOOL")).To(Equal(codec.TypeBool))
		Expect(codec.ValueTypeFor("Int")).To(Equal(codec.TypeInt))
		Expect(codec.ValueTypeFor("FLOAT")).To(Equal(codec.TypeFloat))
		_, err := codec.ValueTypeFor("\u0130NT")
		Expect(err).To(MatchError(codec.ErrUnsupportedType))
		_, err = codec.ValueTypeFor("string")
		Expect(err).To(MatchError(codec.ErrUnsupportedType))

		table, err := codec.BuildKeyTable(devices(owner("D",
			withStrs(param("Mode", "", "STRING", 1), strs("a", "b")),
			param("List", "", "Array", 2),
			param("Blob", "", "OBJECT", 3),
		)))
		Expect(err).NotTo(HaveOccurred())
		Expect(lookup(table, "D", "Mode", nil).Type).To(Equal(codec.TypeEnum))
		for _, paramName := range []string{"List", "Blob"} {
			_, ok := table.Lookup("D", paramName)
			Expect(ok).To(BeFalse(), paramName)
		}
	})

	DescribeTable("should refuse a code on a data type the codec does not know",
		func(dataType string) {
			_, err := codec.BuildKeyTable(devices(owner("Light", param("Effect", "esp.param.mode", dataType, 3))))
			Expect(err).To(MatchError(codec.ErrUnsupportedType))
		},
		Entry("no data type", ""),
		Entry("an unknown one", "double"),
		Entry("one only a Unicode fold reads as string", "\u017Ftring"),
	)

	It("should refuse a code on a parameter with no data_type field", func() {
		_, err := codec.BuildKeyTable(devices(owner("Light",
			map[string]interface{}{"id": "Effect", codec.CodeField: 3})))
		Expect(err).To(MatchError(codec.ErrUnsupportedType))
	})

	Context("with an enum", func() {
		It("should carry a string with valid_strs as an enum", func() {
			table, err := codec.BuildKeyTable(devices(owner("AC",
				withStrs(param("Mode", "esp.param.ac-mode", "string", 4), strs("cool", "dry", "fan")))))
			Expect(err).NotTo(HaveOccurred())
			Expect(lookup(table, "AC", "Mode", nil)).To(Equal(codec.Entry{
				ID: 4, Device: "AC", Param: "Mode", Type: codec.TypeEnum, Strs: []string{"cool", "dry", "fan"}}))
		})

		It("should not carry a string whose valid_strs is empty or null", func() {
			table, err := codec.BuildKeyTable(devices(owner("AC",
				withStrs(param("Mode", "", "string", 4), []interface{}{}),
				withStrs(param("Fan", "", "string", 5), nil),
			)))
			Expect(err).NotTo(HaveOccurred())
			for _, paramName := range []string{"Mode", "Fan"} {
				_, ok := table.Lookup("AC", paramName)
				Expect(ok).To(BeFalse(), paramName)
			}
		})

		DescribeTable("should refuse an enum whose valid_strs is not a list of strings",
			func(valid any) {
				_, err := codec.BuildKeyTable(devices(owner("AC", withStrs(param("Mode", "", "string", 4), valid))))
				Expect(err).To(MatchError(codec.ErrInvalidStrs))
			},
			Entry("a string", "cool"),
			Entry("a number", 3),
			Entry("an object", map[string]interface{}{"0": "cool"}),
			Entry("a list holding a number", []interface{}{"cool", 1}),
			Entry("a list holding null", []interface{}{"cool", nil}),
			Entry("a list holding a list", []interface{}{[]interface{}{"cool"}}),
		)

		It("should ignore a malformed valid_strs on a parameter that does not travel as an enum", func() {
			table, err := codec.BuildKeyTable(devices(owner("AC",
				withStrs(param("Mode", "", "string", nil), "cool"),
				withStrs(param("Name", "esp.param.name", "string", 1), "cool"),
				withStrs(param("Schedules", "", "array", 2), 7),
				withStrs(param("Speed", "esp.param.speed", "int", 3), map[string]interface{}{}),
			)))
			Expect(err).NotTo(HaveOccurred())
			Expect(lookup(table, "AC", "Speed", nil)).To(Equal(codec.Entry{ID: 3, Device: "AC", Param: "Speed", Type: codec.TypeInt}))
		})

		It("should keep an int with valid_strs an int", func() {
			table, err := codec.BuildKeyTable(devices(owner("Fan",
				withStrs(param("Speed", "esp.param.speed", "int", 3), strs("low", "high")))))
			Expect(err).NotTo(HaveOccurred())
			Expect(lookup(table, "Fan", "Speed", nil)).To(Equal(codec.Entry{ID: 3, Device: "Fan", Param: "Speed", Type: codec.TypeInt}))
		})

		It("should check an enum's code as any other that travels", func() {
			_, err := codec.BuildKeyTable(devices(owner("AC",
				param("Power", "esp.param.power", "bool", 4),
				withStrs(param("Mode", "", "string", 4), strs("cool")))))
			Expect(err).To(MatchError(codec.ErrDuplicateID))

			_, err = codec.BuildKeyTable(devices(owner("AC", withStrs(param("Mode", "", "string", 256), strs("cool")))))
			Expect(err).To(MatchError(codec.ErrInvalidID))
		})
	})

	It("should refuse a parameter declared twice, with or without ids", func() {
		for _, id := range []any{nil, 1} {
			_, err := codec.BuildKeyTable(devices(owner("Light",
				param("Power", "esp.param.power", "bool", id),
				param("Power", "esp.param.power", "bool", nil),
			)))
			Expect(err).To(MatchError(codec.ErrDuplicateParam), "%v", id)
		}
	})

	It("should refuse a device or service named notify, with or without ids", func() {
		reserved := owner("notify", param("version", "esp.param.name", "string", nil), param("push", "", "int", 9))
		_, err := codec.BuildKeyTable(devices(reserved))
		Expect(err).To(MatchError(codec.ErrReservedName))

		doc := devices(owner("Light", param("Power", "esp.param.power", "bool", 1)))
		doc["services"] = list(owner("notify", param("version", "esp.param.name", "string", nil)))
		_, err = codec.BuildKeyTable(doc)
		Expect(err).To(MatchError(codec.ErrReservedName))
	})

	It("should keep two parameters apart whose names join to the same string", func() {
		table, err := codec.BuildKeyTable(devices(
			owner("A.B", param("C", "", "bool", 1)),
			owner("A", param("B.C", "", "int", 2)),
		))
		Expect(err).NotTo(HaveOccurred())
		Expect(lookup(table, "A.B", "C", nil).ID).To(Equal(uint8(1)))
		second := lookup(table, "A", "B.C", nil)
		Expect(second.ID).To(Equal(uint8(2)))
		Expect(second.Type).To(Equal(codec.TypeInt))
	})

	It("should refuse a nil configuration", func() {
		_, err := codec.BuildKeyTable(nil)
		Expect(err).To(HaveOccurred())
	})

	It("should refuse a configuration that does not decode", func() {
		_, err := codec.BuildKeyTable(map[string]interface{}{"devices": "not a list"})
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("the firmware spec's examples", func() {
	var table codec.KeyTable

	BeforeEach(func() {
		var err error
		table, err = codec.BuildKeyTable(node())
		Expect(err).NotTo(HaveOccurred())
	})

	DescribeTable("should encode and decode each byte for byte",
		func(params update, frame []byte) {
			var entries []codec.Entry
			for device, values := range params {
				for name, value := range values {
					entries = append(entries, lookup(table, device, name, value))
				}
			}
			encoded, err := codec.EncodeFrame(entries)
			Expect(err).NotTo(HaveOccurred())
			Expect(encoded).To(Equal(frame))

			decoded, err := decodeFrame(frame, table)
			Expect(err).NotTo(HaveOccurred())
			got := update{}
			for _, entry := range decoded {
				if got[entry.Device] == nil {
					got[entry.Device] = map[string]interface{}{}
				}
				got[entry.Device][entry.Param] = entry.Value
			}
			Expect(got).To(Equal(params))

			fromNode, err := codec.DecodeFromNode(frame, table)
			Expect(err).NotTo(HaveOccurred())
			Expect(fromNode.Entries).To(Equal(decoded))
			Expect(fromNode.Skipped).To(BeEmpty())
		},
		Entry("a toggle", update{"Switch 1": {"Power": true}}, []byte{0xA1, 0x01, 0xF5}),
		Entry("a brightness write", update{"Light": {"Brightness": int32(60)}}, []byte{0xA1, 0x06, 0x18, 0x3C}),
		Entry("a colour change, three params together",
			update{"Light": {"Brightness": int32(80), "Hue": int32(210), "Saturation": int32(90)}},
			[]byte{0xA3, 0x06, 0x18, 0x50, 0x07, 0x18, 0xD2, 0x08, 0x18, 0x5A}),
		Entry("a thermostat, a float and an enum", update{"Thermostat": {"Setpoint": 22.5, "Mode": "heat"}},
			[]byte{0xA2, 0x0A, 0xF9, 0x4D, 0xA0, 0x0C, 0x01}),
		// Over one long-range message: the codec does not limit size, the to-node handler does.
		Entry("the whole node, all twelve params", update{
			"Switch 1":   {"Power": false},
			"Switch 2":   {"Power": true},
			"Dimmer":     {"Power": true, "Brightness": int32(60)},
			"Light":      {"Power": true, "Brightness": int32(80), "Hue": int32(210), "Saturation": int32(90)},
			"Thermostat": {"Power": true, "Setpoint": 22.5, "Temperature": 24.0, "Mode": "heat"},
		}, fullNode),
	)

	It("should refuse each radio frame of the whole-node from-node message, as multi-frame is not supported", func() {
		Expect(fullNode).To(HaveLen(33))
		frames := [][]byte{
			append([]byte{0x11, 0x05}, fullNode[:17]...),
			append([]byte{0x11, 0x15}, fullNode[17:]...),
		}
		for i, frame := range frames {
			Expect(len(frame)).To(BeNumerically("<=", 19), "%d", i)
			_, err := decodeFrame(frame, table)
			Expect(err).To(MatchError(codec.ErrMultiFrame), "%d", i)
		}
	})
})

var _ = Describe("EncodeFrame", func() {
	var table codec.KeyTable

	BeforeEach(func() {
		var err error
		table, err = codec.BuildKeyTable(node())
		Expect(err).NotTo(HaveOccurred())
	})

	It("should write a bare CBOR map with no header", func() {
		frame, err := codec.EncodeFrame([]codec.Entry{lookup(table, "Light", "Power", true)})
		Expect(err).NotTo(HaveOccurred())
		Expect(frame).To(Equal([]byte{0xA1, 0x05, 0xF5}))
	})

	It("should write an id above 23 in two bytes", func() {
		table, err := codec.BuildKeyTable(devices(owner("Light", param("Power", "esp.param.power", "bool", 0x2B))))
		Expect(err).NotTo(HaveOccurred())
		frame, err := codec.EncodeFrame([]codec.Entry{lookup(table, "Light", "Power", true)})
		Expect(err).NotTo(HaveOccurred())
		Expect(frame).To(Equal([]byte{0xA1, 0x18, 0x2B, 0xF5}))
	})

	It("should sort ids so one write has one encoding", func() {
		frame, err := codec.EncodeFrame([]codec.Entry{
			lookup(table, "Light", "Brightness", 60.0),
			lookup(table, "Light", "Power", false),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(frame).To(Equal([]byte{0xA2, 0x05, 0xF4, 0x06, 0x18, 0x3C}))
	})

	It("should carry every type in one frame, in id order", func() {
		frame, err := codec.EncodeFrame([]codec.Entry{
			lookup(table, "Thermostat", "Mode", "auto"),
			lookup(table, "Light", "Brightness", 60.0),
			lookup(table, "Light", "Power", true),
			lookup(table, "Thermostat", "Setpoint", 22.5),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(frame).To(Equal([]byte{0xA4, 0x05, 0xF5, 0x06, 0x18, 0x3C, 0x0A, 0xF9, 0x4D, 0xA0, 0x0C, 0x03}))
	})

	It("should write integers in shortest form, both signs", func() {
		cases := map[float64][]byte{
			0:             {0x00},
			23:            {0x17},
			24:            {0x18, 0x18},
			256:           {0x19, 0x01, 0x00},
			65536:         {0x1A, 0x00, 0x01, 0x00, 0x00},
			-1:            {0x20},
			-25:           {0x38, 0x18},
			-300:          {0x39, 0x01, 0x2B},
			math.MaxInt32: {0x1A, 0x7F, 0xFF, 0xFF, 0xFF},
			math.MinInt32: {0x3A, 0x7F, 0xFF, 0xFF, 0xFF},
		}
		for value, want := range cases {
			frame, err := codec.EncodeFrame([]codec.Entry{lookup(table, "Light", "Brightness", value)})
			Expect(err).NotTo(HaveOccurred())
			Expect(frame[:2]).To(Equal([]byte{0xA1, 0x06}))
			Expect(frame[2:]).To(Equal(want), "%v", value)
		}
	})

	It("should fit six booleans in one long-range message", func() {
		// Every id here is above 23, so each pair takes three bytes: 1 + 6*3 = 19.
		names := []string{"A", "B", "C", "D", "E", "F"}
		var params []map[string]interface{}
		for i, name := range names {
			params = append(params, param(name, "", "bool", 24+i))
		}
		table, err := codec.BuildKeyTable(devices(owner("Switch", params...)))
		Expect(err).NotTo(HaveOccurred())

		var entries []codec.Entry
		for _, name := range names {
			entries = append(entries, lookup(table, "Switch", name, true))
		}
		frame, err := codec.EncodeFrame(entries)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(frame)).To(BeNumerically("<=", 19))
	})

	It("should refuse a fractional or out-of-range integer", func() {
		for _, value := range []float64{1.5, math.MaxInt32 + 1, math.MinInt32 - 1} {
			_, err := codec.EncodeFrame([]codec.Entry{lookup(table, "Light", "Brightness", value)})
			Expect(err).To(MatchError(codec.ErrValueOutOfRange), "%v", value)
		}
	})

	It("should refuse a value of the wrong type", func() {
		_, err := codec.EncodeFrame([]codec.Entry{lookup(table, "Light", "Power", 1.0)})
		Expect(err).To(MatchError(codec.ErrTypeMismatch))

		_, err = codec.EncodeFrame([]codec.Entry{lookup(table, "Light", "Brightness", "60")})
		Expect(err).To(MatchError(codec.ErrTypeMismatch))
	})

	It("should refuse the same parameter twice", func() {
		power := lookup(table, "Light", "Power", true)
		_, err := codec.EncodeFrame([]codec.Entry{power, power})
		Expect(err).To(MatchError(codec.ErrDuplicateKey))
	})

	It("should refuse an entry that cannot travel", func() {
		_, err := codec.EncodeFrame([]codec.Entry{{ID: 1, Device: "Light", Param: "Name", Type: codec.TypeNone, Value: "x"}})
		Expect(err).To(MatchError(codec.ErrUnsupportedType))
	})

	Context("with a float parameter", func() {
		setpoint := func(value interface{}) ([]byte, error) {
			return codec.EncodeFrame([]codec.Entry{lookup(table, "Thermostat", "Setpoint", value)})
		}

		// Expected halves are struct.pack(">e", v), Python's round-half-even.
		DescribeTable("should write a half-precision float, nearest, ties to even",
			func(value interface{}, half []byte) {
				frame, err := setpoint(value)
				Expect(err).NotTo(HaveOccurred())
				Expect(frame).To(Equal(append([]byte{0xA1, 0x0A}, half...)))
			},
			Entry("22.5", 22.5, []byte{0xF9, 0x4D, 0xA0}),
			Entry("26.0", 26.0, []byte{0xF9, 0x4E, 0x80}),
			Entry("an int", 60, []byte{0xF9, 0x53, 0x80}),
			Entry("an int32", int32(26), []byte{0xF9, 0x4E, 0x80}),
			Entry("a float32", float32(22.5), []byte{0xF9, 0x4D, 0xA0}),
			Entry("a negative value", -22.5, []byte{0xF9, 0xCD, 0xA0}),
			Entry("zero", 0.0, []byte{0xF9, 0x00, 0x00}),
			Entry("negative zero", math.Copysign(0, -1), []byte{0xF9, 0x80, 0x00}),
			Entry("an inexact value, to nearest", 21.7, []byte{0xF9, 0x4D, 0x6D}),
			Entry("a tie, down to the even neighbour", 1+math.Ldexp(1, -11), []byte{0xF9, 0x3C, 0x00}),
			Entry("a tie, up to the even neighbour", 1+math.Ldexp(3, -11), []byte{0xF9, 0x3C, 0x02}),
			Entry("just past a tie, up", 1+math.Ldexp(1, -11)+math.Ldexp(1, -30), []byte{0xF9, 0x3C, 0x01}),
			Entry("a tie that carries into the exponent", 2047.5, []byte{0xF9, 0x68, 0x00}),
			Entry("the smallest subnormal", math.Ldexp(1, -24), []byte{0xF9, 0x00, 0x01}),
			Entry("a subnormal tie, to even", math.Ldexp(3, -25), []byte{0xF9, 0x00, 0x02}),
			Entry("a subnormal that rounds up to the smallest normal", math.Ldexp(2047, -25), []byte{0xF9, 0x04, 0x00}),
			Entry("half the smallest subnormal, a tie down to zero", math.Ldexp(1, -25), []byte{0xF9, 0x00, 0x00}),
			Entry("a value too small for a subnormal", 1e-10, []byte{0xF9, 0x00, 0x00}),
			Entry("the largest half", 65504.0, []byte{0xF9, 0x7B, 0xFF}),
			Entry("the most negative half", -65504.0, []byte{0xF9, 0xFB, 0xFF}),
		)

		It("should refuse a value no half can hold", func() {
			for _, value := range []float64{65505, -65505, 1e6, math.NaN(), math.Inf(1), math.Inf(-1)} {
				_, err := setpoint(value)
				Expect(err).To(MatchError(codec.ErrValueOutOfRange), "%v", value)
			}
		})

		It("should refuse a value that is not a number", func() {
			for _, value := range []interface{}{true, "22.5", nil} {
				_, err := setpoint(value)
				Expect(err).To(MatchError(codec.ErrTypeMismatch), "%v", value)
			}
		})
	})

	Context("with an enum parameter", func() {
		mode := func(value interface{}) ([]byte, error) {
			return codec.EncodeFrame([]codec.Entry{lookup(table, "Thermostat", "Mode", value)})
		}

		DescribeTable("should write a string as its index in valid_strs",
			func(value string, index byte) {
				frame, err := mode(value)
				Expect(err).NotTo(HaveOccurred())
				Expect(frame).To(Equal([]byte{0xA1, 0x0C, index}))
			},
			Entry("the first", "off", byte(0x00)),
			Entry("the last", "auto", byte(0x03)),
		)

		It("should write an index above 23 in shortest form, and read it back", func() {
			list := make([]interface{}, 30)
			for i := range list {
				list[i] = fmt.Sprintf("m%d", i)
			}
			table, err := codec.BuildKeyTable(devices(owner("AC", withStrs(param("Mode", "", "string", 1), list))))
			Expect(err).NotTo(HaveOccurred())
			frame, err := codec.EncodeFrame([]codec.Entry{lookup(table, "AC", "Mode", "m29")})
			Expect(err).NotTo(HaveOccurred())
			Expect(frame).To(Equal([]byte{0xA1, 0x01, 0x18, 0x1D}))
			entries, err := decodeFrame(frame, table)
			Expect(err).NotTo(HaveOccurred())
			Expect(entries[0].Value).To(Equal("m29"))
		})

		It("should write the first index of a string the list repeats", func() {
			table, err := codec.BuildKeyTable(devices(owner("AC", withStrs(param("Mode", "", "string", 1), strs("off", "heat", "off")))))
			Expect(err).NotTo(HaveOccurred())
			frame, err := codec.EncodeFrame([]codec.Entry{lookup(table, "AC", "Mode", "off")})
			Expect(err).NotTo(HaveOccurred())
			Expect(frame).To(Equal([]byte{0xA1, 0x01, 0x00}))
			entries, err := decodeFrame([]byte{0xA1, 0x01, 0x02}, table)
			Expect(err).NotTo(HaveOccurred())
			Expect(entries[0].Value).To(Equal("off"))
		})

		It("should refuse a string valid_strs does not hold exactly", func() {
			for _, value := range []string{"Heat", "heat ", "dry", ""} {
				_, err := mode(value)
				Expect(err).To(MatchError(codec.ErrValueOutOfRange), "%q", value)
			}
		})

		It("should refuse a value that is not a string, an index included", func() {
			for _, value := range []interface{}{1.0, 1, int32(1), true, nil, []interface{}{"heat"}} {
				_, err := mode(value)
				Expect(err).To(MatchError(codec.ErrTypeMismatch), "%v", value)
			}
		})
	})
})

var _ = Describe("DecodeFromNode, every id known", func() {
	var table codec.KeyTable

	BeforeEach(func() {
		var err error
		table, err = codec.BuildKeyTable(node())
		Expect(err).NotTo(HaveOccurred())
	})

	It("should round-trip what EncodeFrame writes", func() {
		frame, err := codec.EncodeFrame([]codec.Entry{
			lookup(table, "Light", "Power", true),
			lookup(table, "Light", "Brightness", -300.0),
			lookup(table, "Thermostat", "Setpoint", 22.5),
			lookup(table, "Thermostat", "Mode", "cool"),
		})
		Expect(err).NotTo(HaveOccurred())

		entries, err := decodeFrame(frame, table)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(ConsistOf(
			codec.Entry{ID: 5, Device: "Light", Param: "Power", Type: codec.TypeBool, Value: true},
			codec.Entry{ID: 6, Device: "Light", Param: "Brightness", Type: codec.TypeInt, Value: int32(-300)},
			codec.Entry{ID: 10, Device: "Thermostat", Param: "Setpoint", Type: codec.TypeFloat, Value: 22.5},
			codec.Entry{ID: 12, Device: "Thermostat", Param: "Mode", Type: codec.TypeEnum, Strs: modes, Value: "cool"},
		))
	})

	It("should accept and ignore the reserved sequence key", func() {
		entries, err := decodeFrame([]byte{0xA2, 0x20, 0x18, 0x63, 0x05, 0xF5}, table)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].Device).To(Equal("Light"))
		Expect(entries[0].Param).To(Equal("Power"))
	})

	DescribeTable("should refuse a frame outside the format, read as a to-node message or as a from-node message",
		func(want error, frame []byte) {
			_, err := decodeFrame(frame, table)
			Expect(err).To(MatchError(want))
			_, err = codec.DecodeFromNode(frame, table)
			Expect(err).To(MatchError(want))
		},
		Entry("an empty frame", codec.ErrShortFrame, []byte{}),
		// A first byte that is not a map head is a frame header.
		Entry("the old single-frame header", codec.ErrMultiFrame, []byte{0x10, 0xA1, 0x05, 0xF5}),
		Entry("a multi-frame header", codec.ErrMultiFrame, []byte{0x11, 0x00, 0xA1, 0x05, 0xF5}),
		Entry("a later piece of a multi-frame message", codec.ErrMultiFrame, []byte{0x12, 0x15, 0xF5}),
		Entry("another version", codec.ErrUnknownVersion, []byte{0x20, 0xA0}),
		Entry("version zero", codec.ErrUnknownVersion, []byte{0x05, 0xA1, 0x05, 0xF5}),
		Entry("a JSON frame", codec.ErrUnknownVersion, []byte{0x7B, 0x22}),
		Entry("an array where the map should be", codec.ErrUnknownVersion, []byte{0x81, 0x00}),
		Entry("an empty map", codec.ErrMalformed, []byte{0xA0}),
		Entry("a map holding only the sequence key", codec.ErrMalformed, []byte{0xA1, 0x20, 0x05}),
		Entry("an indefinite-length map", codec.ErrMalformed, []byte{0xBF, 0x05, 0xF5, 0xFF}),
		Entry("a non-shortest value", codec.ErrMalformed, []byte{0xA1, 0x06, 0x18, 0x05}),
		Entry("a non-shortest key", codec.ErrMalformed, []byte{0xA1, 0x18, 0x05, 0xF5}),
		Entry("a non-shortest two-byte key", codec.ErrMalformed, []byte{0xA1, 0x19, 0x00, 0x05, 0xF5}),
		Entry("a 64-bit integer", codec.ErrMalformed, []byte{0xA1, 0x06, 0x1B, 0, 0, 0, 0, 0, 0, 0, 1}),
		Entry("a key above 255", codec.ErrMalformed, []byte{0xA1, 0x19, 0x01, 0x00, 0xF5}),
		Entry("a negative key other than -1", codec.ErrMalformed, []byte{0xA1, 0x21, 0xF5}),
		Entry("a second sequence key", codec.ErrMalformed, []byte{0xA2, 0x20, 0x01, 0x20, 0x02}),
		Entry("an unknown id", codec.ErrUnknownKey, []byte{0xA1, 0x18, 0x99, 0xF5}),
		Entry("an integer for a bool", codec.ErrTypeMismatch, []byte{0xA1, 0x05, 0x01}),
		Entry("a bool for an integer", codec.ErrTypeMismatch, []byte{0xA1, 0x06, 0xF5}),
		Entry("an integer above int32", codec.ErrValueOutOfRange, []byte{0xA1, 0x06, 0x1A, 0x80, 0, 0, 0}),
		Entry("a duplicate id", codec.ErrDuplicateKey, []byte{0xA2, 0x05, 0xF5, 0x05, 0xF4}),
		Entry("bytes after the map", codec.ErrTrailingBytes, []byte{0xA1, 0x05, 0xF5, 0x00}),
		Entry("a map count larger than the frame", codec.ErrShortFrame, []byte{0xBA, 0xFF, 0xFF, 0xFF, 0xFF}),
		Entry("a truncated value", codec.ErrShortFrame, []byte{0xA1, 0x06, 0x19, 0x01}),
		Entry("an integer for a float", codec.ErrTypeMismatch, []byte{0xA1, 0x0A, 0x16}),
		Entry("a bool for a float", codec.ErrTypeMismatch, []byte{0xA1, 0x0A, 0xF5}),
		Entry("null for a float", codec.ErrTypeMismatch, []byte{0xA1, 0x0A, 0xF6}),
		Entry("a float for an integer", codec.ErrTypeMismatch, []byte{0xA1, 0x06, 0xF9, 0x4D, 0xA0}),
		Entry("a float for a bool", codec.ErrTypeMismatch, []byte{0xA1, 0x05, 0xF9, 0x3C, 0x00}),
		Entry("a float head with no value", codec.ErrShortFrame, []byte{0xA1, 0x0A, 0xF9}),
		Entry("a truncated half", codec.ErrShortFrame, []byte{0xA1, 0x0A, 0xF9, 0x4D}),
		Entry("a truncated single", codec.ErrShortFrame, []byte{0xA1, 0x0A, 0xFA, 0x41, 0xB4, 0x00}),
		Entry("a truncated double", codec.ErrShortFrame, []byte{0xA1, 0x0A, 0xFB, 0x40, 0x36, 0x80, 0, 0, 0, 0}),
		Entry("a half NaN", codec.ErrMalformed, []byte{0xA1, 0x0A, 0xF9, 0x7E, 0x00}),
		Entry("a half infinity", codec.ErrMalformed, []byte{0xA1, 0x0A, 0xF9, 0x7C, 0x00}),
		Entry("a half negative infinity", codec.ErrMalformed, []byte{0xA1, 0x0A, 0xF9, 0xFC, 0x00}),
		Entry("a single NaN", codec.ErrMalformed, []byte{0xA1, 0x0A, 0xFA, 0x7F, 0xC0, 0, 0}),
		Entry("a single infinity", codec.ErrMalformed, []byte{0xA1, 0x0A, 0xFA, 0x7F, 0x80, 0, 0}),
		Entry("a double NaN", codec.ErrMalformed, []byte{0xA1, 0x0A, 0xFB, 0x7F, 0xF8, 0, 0, 0, 0, 0, 0}),
		Entry("an enum index past valid_strs", codec.ErrValueOutOfRange, []byte{0xA1, 0x0C, 0x04}),
		Entry("an enum index far past valid_strs", codec.ErrValueOutOfRange, []byte{0xA1, 0x0C, 0x1A, 0xFF, 0xFF, 0xFF, 0xFF}),
		Entry("a negative enum index", codec.ErrTypeMismatch, []byte{0xA1, 0x0C, 0x20}),
		Entry("a bool for an enum", codec.ErrTypeMismatch, []byte{0xA1, 0x0C, 0xF5}),
		Entry("a half for an enum", codec.ErrTypeMismatch, []byte{0xA1, 0x0C, 0xF9, 0x3C, 0x00}),
		Entry("a text string for an enum", codec.ErrTypeMismatch, []byte{0xA1, 0x0C, 0x64, 'h', 'e', 'a', 't'}),
		Entry("a non-shortest enum index", codec.ErrMalformed, []byte{0xA1, 0x0C, 0x18, 0x01}),
		Entry("a truncated enum index", codec.ErrShortFrame, []byte{0xA1, 0x0C, 0x18}),
		Entry("an enum with no value", codec.ErrShortFrame, []byte{0xA1, 0x0C}),
	)

	DescribeTable("should read a float of any width",
		func(value []byte, want float64) {
			entries, err := decodeFrame(append([]byte{0xA1, 0x0A}, value...), table)
			Expect(err).NotTo(HaveOccurred())
			Expect(entries).To(HaveLen(1))
			Expect(entries[0].Value).To(Equal(want))
		},
		Entry("a half", []byte{0xF9, 0x4D, 0xA0}, 22.5),
		Entry("another half", []byte{0xF9, 0x4E, 0x80}, 26.0),
		Entry("a negative half", []byte{0xF9, 0xCD, 0xA0}, -22.5),
		Entry("a subnormal half", []byte{0xF9, 0x00, 0x01}, math.Ldexp(1, -24)),
		Entry("the largest half", []byte{0xF9, 0x7B, 0xFF}, 65504.0),
		Entry("a single", []byte{0xFA, 0x41, 0xB4, 0x00, 0x00}, 22.5),
		Entry("a single, kept at single precision", []byte{0xFA, 0x3D, 0xCC, 0xCC, 0xCD}, float64(float32(0.1))),
		Entry("a double", []byte{0xFB, 0x3F, 0xB9, 0x99, 0x99, 0x99, 0x99, 0x99, 0x9A}, 0.1),
		Entry("a double beyond the half range", []byte{0xFB, 0x41, 0x2E, 0x84, 0x80, 0, 0, 0, 0}, 1e6),
	)

	It("should read a half negative zero as negative zero", func() {
		entries, err := decodeFrame([]byte{0xA1, 0x0A, 0xF9, 0x80, 0x00}, table)
		Expect(err).NotTo(HaveOccurred())
		Expect(math.Signbit(entries[0].Value.(float64))).To(BeTrue())
	})

	It("should round-trip a float as its nearest half", func() {
		cases := map[float64]float64{22.5: 22.5, 21.7: 21.703125, 0.1: 0.0999755859375, -1234.56: -1235, 65504: 65504}
		for value, want := range cases {
			frame, err := codec.EncodeFrame([]codec.Entry{lookup(table, "Thermostat", "Setpoint", value)})
			Expect(err).NotTo(HaveOccurred())
			entries, err := decodeFrame(frame, table)
			Expect(err).NotTo(HaveOccurred())
			Expect(entries[0].Value).To(Equal(want), "%v", value)
		}
	})

	It("should refuse an id no parameter that travels has", func() {
		table, err := codec.BuildKeyTable(devices(owner("Light",
			param("Power", "esp.param.power", "bool", 1),
			param("Brightness", "esp.param.brightness", "int", nil),
		)))
		Expect(err).NotTo(HaveOccurred())
		_, err = decodeFrame([]byte{0xA1, 0x02, 0x18, 0x3C}, table)
		Expect(err).To(MatchError(codec.ErrUnknownKey))
	})
})

var _ = Describe("DecodeFromNode", func() {
	var table codec.KeyTable

	BeforeEach(func() {
		var err error
		table, err = codec.BuildKeyTable(node())
		Expect(err).NotTo(HaveOccurred())
	})

	// power is Light.Power=true, id 5, as DecodeFromNode returns it.
	power := codec.Entry{ID: 5, Device: "Light", Param: "Power", Type: codec.TypeBool, Value: true}

	It("should keep the known ids of a frame and skip the unknown ones", func() {
		// {5: true, 99: true}
		decoded, err := codec.DecodeFromNode([]byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0xF5}, table)
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded.Entries).To(Equal([]codec.Entry{power}))
		Expect(decoded.Skipped).To(Equal([]uint8{0x63}))
	})

	It("should list every skipped id in frame order, around the known ones", func() {
		// {13: 1, 5: true, 99: 22.5, 6: 60}
		decoded, err := codec.DecodeFromNode([]byte{
			0xA4, 0x0D, 0x01, 0x05, 0xF5, 0x18, 0x63, 0xF9, 0x4D, 0xA0, 0x06, 0x18, 0x3C,
		}, table)
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded.Entries).To(Equal([]codec.Entry{
			power,
			{ID: 6, Device: "Light", Param: "Brightness", Type: codec.TypeInt, Value: int32(60)},
		}))
		Expect(decoded.Skipped).To(Equal([]uint8{0x0D, 0x63}))
	})

	DescribeTable("should skip an unknown id whatever value of the subset it carries",
		func(value []byte) {
			frame := append([]byte{0xA2, 0x18, 0x63}, value...)
			frame = append(frame, 0x05, 0xF5)
			decoded, err := codec.DecodeFromNode(frame, table)
			Expect(err).NotTo(HaveOccurred())
			Expect(decoded.Entries).To(Equal([]codec.Entry{power}))
			Expect(decoded.Skipped).To(Equal([]uint8{0x63}))
		},
		Entry("a small unsigned integer", []byte{0x17}),
		Entry("a 32-bit unsigned integer", []byte{0x1A, 0xFF, 0xFF, 0xFF, 0xFF}),
		Entry("a negative integer", []byte{0x38, 0x18}),
		Entry("a text string", []byte{0x64, 'h', 'e', 'a', 't'}),
		Entry("an empty text string", []byte{0x60}),
		Entry("a text string longer than 23 bytes", append([]byte{0x78, 0x18}, make([]byte, 24)...)),
		Entry("false", []byte{0xF4}),
		Entry("true", []byte{0xF5}),
		Entry("null", []byte{0xF6}),
		Entry("undefined", []byte{0xF7}),
		Entry("a half", []byte{0xF9, 0x4D, 0xA0}),
		Entry("a single", []byte{0xFA, 0x41, 0xB4, 0x00, 0x00}),
		Entry("a double", []byte{0xFB, 0x3F, 0xB9, 0x99, 0x99, 0x99, 0x99, 0x99, 0x9A}),
		// The value is discarded, so a float the shadow could not hold does not matter.
		Entry("a half NaN", []byte{0xF9, 0x7E, 0x00}),
	)

	It("should skip the reserved sequence key without listing it", func() {
		// {-1: 99, 5: true, 99: true}
		decoded, err := codec.DecodeFromNode([]byte{0xA3, 0x20, 0x18, 0x63, 0x05, 0xF5, 0x18, 0x63, 0xF5}, table)
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded.Entries).To(Equal([]codec.Entry{power}))
		Expect(decoded.Skipped).To(Equal([]uint8{0x63}))
	})

	It("should leave Skipped empty when every id is known", func() {
		decoded, err := codec.DecodeFromNode(fullNode, table)
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded.Entries).To(HaveLen(12))
		Expect(decoded.Skipped).To(BeEmpty())
	})

	DescribeTable("should still refuse the whole frame",
		func(want error, frame []byte) {
			_, err := codec.DecodeFromNode(frame, table)
			Expect(err).To(MatchError(want))
		},
		Entry("every id unknown", codec.ErrUnknownKey, []byte{0xA2, 0x18, 0x63, 0xF5, 0x18, 0x64, 0x01}),
		Entry("every id unknown, beside a sequence key", codec.ErrUnknownKey, []byte{0xA2, 0x20, 0x01, 0x18, 0x63, 0xF5}),
		Entry("an unknown id twice", codec.ErrDuplicateKey, []byte{0xA3, 0x05, 0xF5, 0x18, 0x63, 0xF5, 0x18, 0x63, 0xF4}),
		Entry("a known id twice beside an unknown one", codec.ErrDuplicateKey, []byte{0xA3, 0x05, 0xF5, 0x18, 0x63, 0xF5, 0x05, 0xF4}),
		Entry("a known id of the wrong type beside an unknown one", codec.ErrTypeMismatch, []byte{0xA2, 0x18, 0x63, 0xF5, 0x05, 0x01}),
		Entry("a known enum index past valid_strs beside an unknown one", codec.ErrValueOutOfRange, []byte{0xA2, 0x18, 0x63, 0xF5, 0x0C, 0x04}),
		Entry("a known float that is not finite beside an unknown one", codec.ErrMalformed, []byte{0xA2, 0x18, 0x63, 0xF5, 0x0A, 0xF9, 0x7C, 0x00}),
		Entry("an unknown id carrying a byte string", codec.ErrMalformed, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0x41, 0x00}),
		Entry("an unknown id carrying an array", codec.ErrMalformed, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0x81, 0x00}),
		Entry("an unknown id carrying a map", codec.ErrMalformed, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0xA1, 0x00, 0x00}),
		Entry("an unknown id carrying a tag", codec.ErrMalformed, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0xC1, 0x00}),
		Entry("an unknown id carrying another simple value", codec.ErrMalformed, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0xF0}),
		Entry("an unknown id carrying a one-byte simple value", codec.ErrMalformed, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0xF8, 0x20}),
		Entry("an unknown id carrying a break", codec.ErrMalformed, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0xFF}),
		Entry("an unknown id carrying an indefinite-length text string", codec.ErrMalformed, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0x7F, 0x60, 0xFF}),
		Entry("an unknown id carrying a non-shortest integer", codec.ErrMalformed, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0x18, 0x05}),
		Entry("an unknown id carrying a non-shortest text length", codec.ErrMalformed, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0x78, 0x01, 'a'}),
		Entry("an unknown id carrying a 64-bit integer", codec.ErrMalformed, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0x1B, 0, 0, 0, 0, 0, 0, 0, 1}),
		Entry("an unknown id carrying a text string longer than the frame", codec.ErrShortFrame, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0x65, 'a'}),
		Entry("an unknown id carrying a text length far past the frame", codec.ErrShortFrame, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0x7A, 0xFF, 0xFF, 0xFF, 0xFF}),
		Entry("an unknown id carrying a truncated float", codec.ErrShortFrame, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0xFA, 0x41}),
		Entry("an unknown id with no value", codec.ErrShortFrame, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63}),
		Entry("bytes after a map ending in an unknown id", codec.ErrTrailingBytes, []byte{0xA2, 0x05, 0xF5, 0x18, 0x63, 0xF5, 0x00}),
		Entry("a key above 255", codec.ErrMalformed, []byte{0xA2, 0x05, 0xF5, 0x19, 0x01, 0x00, 0xF5}),
		Entry("a negative key other than -1", codec.ErrMalformed, []byte{0xA2, 0x05, 0xF5, 0x21, 0xF5}),
		Entry("an empty map", codec.ErrMalformed, []byte{0xA0}),
		Entry("a map holding only the sequence key", codec.ErrMalformed, []byte{0xA1, 0x20, 0x05}),
	)
})
