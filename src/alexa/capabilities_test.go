// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package alexa_skill

import (
	"testing"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
)

func TestColorTemperatureReportSkipsUninitializedValue(t *testing.T) {
	h := &ColorTemperatureControllerHandler{}

	props := ContextPropertyList{}
	if err := h.HandleReport(map[string]interface{}{"cct": 0}, "cct", nil, &props); err != nil {
		t.Fatalf("HandleReport(cct=0): %v", err)
	}
	if len(props) != 0 {
		t.Errorf("cct=0 must not be reported (Alexa schema requires >= 1000), got %v", props)
	}

	props = ContextPropertyList{}
	if err := h.HandleReport(map[string]interface{}{"cct": 4000}, "cct", nil, &props); err != nil {
		t.Fatalf("HandleReport(cct=4000): %v", err)
	}
	if len(props) != 1 {
		t.Errorf("cct=4000 must be reported, got %v", props)
	}
}

func TestStepColorTemperatureBounds(t *testing.T) {
	cases := []struct {
		current  int
		increase bool
		want     int
	}{
		{7000, true, 8000},                  // moves past the SetColorTemperature ceiling
		{2200, false, 1200},                 // moves below the SetColorTemperature floor
		{cctMaxKelvin, true, cctMaxKelvin},  // clamps at range max
		{cctMinKelvin, false, cctMinKelvin}, // clamps at range min
		{0, true, 5000},                     // unknown current falls back to mid-range
	}
	for _, tc := range cases {
		if got := stepColorTemperature(tc.current, tc.increase); got != tc.want {
			t.Errorf("stepColorTemperature(%d, %v) = %d, want %d", tc.current, tc.increase, got, tc.want)
		}
	}
}

func TestPowerReportSurvivesNonBoolParam(t *testing.T) {
	h := &PowerControllerHandler{}

	// Shadow params are device-controlled: a node reporting a string here used to
	// panic the whole notification fan-out, taking Alexa, GVA and SmartThings with it.
	for _, value := range []interface{}{"True", 1, nil, map[string]interface{}{}} {
		props := ContextPropertyList{}
		err := h.HandleReport(map[string]interface{}{"power": value}, "power", nil, &props)
		if err != nil {
			t.Fatalf("HandleReport(power=%#v): %v", value, err)
		}
		if len(props) != 0 {
			t.Errorf("power=%#v must not be reported, got %v", value, props)
		}
	}

	props := ContextPropertyList{}
	if err := h.HandleReport(map[string]interface{}{"power": true}, "power", nil, &props); err != nil {
		t.Fatalf("HandleReport(power=true): %v", err)
	}
	if len(props) != 1 {
		t.Fatalf("power=true must be reported, got %v", props)
	}
	if props[0].Value != "ON" {
		t.Errorf("power=true must report ON, got %v", props[0].Value)
	}
}

func floatPtr(v float64) *float64 { return &v }

// fanDevice mirrors the config of rmng-sdk's examples/fan.
var fanDevice = config.NodeCfgDevice{
	ID:   "Fan",
	Type: RMDeviceFan,
	Params: []config.NodeCfgDeviceParam{
		{ID: "Name", Type: RMParamName, DataType: "string"},
		{ID: "Power", Type: RMParamPower, DataType: "bool"},
		{ID: "Swing", Type: RMParamDirection, DataType: "bool"},
		{ID: "Speed", Type: RMParamSpeed, DataType: "int", Bounds: &config.NodeCfgParamBounds{Min: floatPtr(1), Max: floatPtr(5), Step: floatPtr(1)}},
	},
}

func TestFanDiscoveryAndReport(t *testing.T) {
	caps, cookie, err := GetDeviceCapabilities(fanDevice, "group")
	if err != nil {
		t.Fatalf("GetDeviceCapabilities: %v", err)
	}
	byInterface := map[string]Capabilities{}
	for _, c := range caps {
		byInterface[c.Interface] = c
	}

	speed := byInterface["Alexa.RangeController"]
	if speed.Instance != "Speed" || *speed.Configuration.SupportedRange != (SupportedRange{MinimumValue: 1, MaximumValue: 5, Precision: 1}) {
		t.Errorf("speed must be a 1..5 range on instance Speed, got %+v", speed)
	}
	if p := speed.Configuration.Presets; len(p) != 3 || p[0].RangeValue != 1 || p[1].RangeValue != 3 || p[2].RangeValue != 5 {
		t.Errorf("speed presets must be min, medium, max = 1, 3, 5, got %+v", p)
	}
	swing := byInterface["Alexa.ToggleController"]
	if swing.Instance != "Swing" || swing.CapabilityResources.FriendlyNames[1].Value.AssetID != "Alexa.Setting.Oscillate" {
		t.Errorf("swing must be a toggle on instance Swing named by the Oscillate asset, got %+v", swing)
	}
	if cookie["paramMap_RangeController"] != "Speed" || cookie["paramMap_ToggleController"] != "Swing" || cookie["rangeMin"] != "1" || cookie["rangeMax"] != "5" {
		t.Errorf("cookie must map both instances and the range bounds, got %v", cookie)
	}

	props := ContextPropertyList{}
	if err := ConvertCurrentStateToCtxProperty(map[string]interface{}{"Power": true, "Swing": true, "Speed": float64(4)}, cookie, &props); err != nil {
		t.Fatalf("ConvertCurrentStateToCtxProperty: %v", err)
	}
	reported := map[string]ContextProperty{}
	for _, p := range props {
		reported[p.NameSpace] = p
	}
	if p := reported["Alexa.RangeController"]; p.Instance != "Speed" || p.Value != 4 {
		t.Errorf("speed must report rangeValue 4 on instance Speed, got %+v", p)
	}
	if p := reported["Alexa.ToggleController"]; p.Instance != "Swing" || p.Value != "ON" {
		t.Errorf("swing must report ON on instance Swing, got %+v", p)
	}
}

func TestIntDirectionIsNotAToggle(t *testing.T) {
	if caps := GetCapabilitiesForParam(config.NodeCfgDeviceParam{ID: "Direction", Type: RMParamDirection, DataType: "int"}); len(caps) != 0 {
		t.Errorf("the SDK's int forward/reverse direction must not be exposed as a toggle, got %+v", caps)
	}
}

func TestSpeedRangeFromBounds(t *testing.T) {
	speed := func(bounds config.NodeCfgParamBounds) config.NodeCfgDeviceParam {
		return config.NodeCfgDeviceParam{ID: "Speed", Type: RMParamSpeed, DataType: "int", Bounds: &bounds}
	}
	if caps := GetCapabilitiesForParam(speed(config.NodeCfgParamBounds{Min: floatPtr(1.0), Max: floatPtr(5.0)})); len(caps) != 1 || caps[0].Interface != "Alexa.RangeController" {
		t.Errorf("whole bounds written as floats must expose a range, got %+v", caps)
	}
	if caps := GetCapabilitiesForParam(speed(config.NodeCfgParamBounds{Min: floatPtr(0), Max: floatPtr(5), Step: floatPtr(0.5)})); len(caps) != 0 {
		t.Errorf("a fractional step cannot be an int range, got %+v", caps)
	}
}

func TestClampRange(t *testing.T) {
	cookie := map[string]interface{}{"rangeMin": "1", "rangeMax": "5"}
	for in, want := range map[int]int{-2: 1, 3: 3, 9: 5} {
		if got := clampRange(in, cookie); got != want {
			t.Errorf("clampRange(%d) = %d, want %d", in, got, want)
		}
	}
}
