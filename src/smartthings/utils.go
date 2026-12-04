// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package smartthings

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// RMNG parameter type constants used for capability mapping
const (
	ParamTypePower               = "esp.param.power"
	ParamTypeBrightness          = "esp.param.brightness"
	ParamTypeHue                 = "esp.param.hue"
	ParamTypeSaturation          = "esp.param.saturation"
	ParamTypeCCT                 = "esp.param.cct"
	ParamTypeSpeed               = "esp.param.speed"
	ParamTypeTemperature         = "esp.param.temperature"
	ParamTypeSetpointTemperature = "esp.param.setpoint-temperature"
)

// stTemperatureUnits spells the unit tokens that st.thermostatHeatingSetpoint is able to
// express. SmartThings validates a state attribute's unit against the capability that declares
// it and fails the entire response with BAD-RESPONSE on a mismatch, so the translation is per
// capability rather than global: this attribute takes C or F and nothing else, however the
// param spells its unit.
var stTemperatureUnits = map[string]string{
	config.UnitCelsius:    "C",
	config.UnitFahrenheit: "F",
}

// STTemperatureUnit resolves the unit to report on a temperature state.
//
// declared is the param's own `unit` token — optional, and absent from every config written
// before the field existed. fallback is the unit this adapter asserted on the device's behalf
// back when the config had no way to say; an undeclared token keeps it, so nothing regresses.
//
// A declared token this capability cannot express (kelvin, say) sends no unit at all. The
// token set is open, so a param may name a unit newer than this build, and both other answers
// are worse: the fallback would assert celsius over a reading that explicitly said otherwise,
// which is the mistake the field exists to end, and an invented spelling would cost the whole
// response.
//
// An empty fallback likewise stays empty, never filled in from the param: st.colorControl
// declares no unit for hue or saturation, and sending one there is also a BAD-RESPONSE.
func STTemperatureUnit(declared, fallback string) string {
	if fallback == "" {
		return ""
	}
	token := strings.ToLower(strings.TrimSpace(declared))
	if token == "" {
		return fallback
	}
	return stTemperatureUnits[token]
}

// GetUserIDFromToken validates the access token and returns the user ID. Account linking
// runs against the ESP User OIDC provider, so user.GetUserIDFromToken resolves it there
// when ESPUSER_ISSUER is configured, falling back to the Cognito admin service otherwise.
func GetUserIDFromToken(ctx context.Context, token string) (string, error) {
	if token == "" {
		return "", fmt.Errorf("access token is empty")
	}
	userID, err := user.GetUserIDFromToken(ctx, token)
	if err != nil {
		return "", rmerror.NewRMError(err, "failed to validate SmartThings access token")
	}
	return userID, nil
}

// UserNodeGroups returns the nodes the caller may act on, mapped to the group each one
// belongs to. It walks the caller's own groups exactly as discovery does, so a node the
// caller has no access to is simply absent from the map.
//
// commandRequest and stateRefreshRequest act on an externalDeviceId supplied by the
// request rather than on anything the caller proved ownership of, so every such id must
// be checked against this map (and then through user.LoadNodePermissions) before the node
// is touched. Discovery does not need it: it only ever enumerates the caller's groups.
func UserNodeGroups(rmngCtx *rmngctx.RmngContext) (map[string]string, error) {
	groups, err := group.ListGroupForUser(rmngCtx, "", true)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to list groups for caller")
	}

	nodeGroups := make(map[string]string)
	for _, grp := range groups {
		for nodeID := range grp.NodeGroupEntries {
			nodeGroups[nodeID] = grp.GroupID
		}
	}
	return nodeGroups, nil
}

// AuthorizeNode reports whether the caller may act on nodeID, loading the node's
// permissions into rmngCtx on success. nodeGroups comes from UserNodeGroups.
func AuthorizeNode(rmngCtx *rmngctx.RmngContext, nodeGroups map[string]string, nodeID string) error {
	groupID, ok := nodeGroups[nodeID]
	if !ok {
		return fmt.Errorf("node %s is not accessible to the caller", nodeID)
	}
	if err := user.LoadNodePermissions(rmngCtx, groupID, nodeID); err != nil {
		return rmerror.NewRMError(err, "failed to load node permissions")
	}
	return nil
}

// deviceIDSeparator joins the node ID and device name in an externalDeviceId. It must be
// a character that cannot occur in a node ID, so splitting on the first occurrence always
// recovers the node: a device name may contain the separator, a node ID may not. "_" was
// used originally and broke for node IDs containing underscores, which parsed to the wrong
// node and failed every command and state refresh. Alexa uses "#" for the same reason
// (src/alexa/utils.go).
const deviceIDSeparator = "#"

// GetDeviceID generates a SmartThings external device ID from a node ID and device name.
// Format: <nodeID>#<deviceName>
func GetDeviceID(nodeID, deviceName string) string {
	return fmt.Sprintf("%s%s%s", nodeID, deviceIDSeparator, deviceName)
}

// ParseDeviceID splits a SmartThings external device ID into node ID and device name.
func ParseDeviceID(externalDeviceID string) (nodeID string, deviceName string, err error) {
	parts := strings.SplitN(externalDeviceID, deviceIDSeparator, 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid externalDeviceId: %s", externalDeviceID)
	}
	return parts[0], parts[1], nil
}

// GetSTCapabilities maps RMNG device parameter types to SmartThings capabilities.
// It always includes st.healthCheck and deduplicates capabilities.
// SmartThings hue is a percentage 0-100 while esp.param.hue is degrees 0-360; saturation is 0-100 on both sides.
const stHueScale = 3.6

// minColorTemperatureK is the floor st.colorTemperature declares for its value.
// A device that reports CCT 0 (the RainMaker default before a light is configured)
// is otherwise passed straight through and fails the whole response.
const minColorTemperatureK = 1

func HueToDevice(hue float64) int {
	return int(math.Round(math.Min(math.Max(hue, 0), 100) * stHueScale))
}

func HueToST(hue float64) float64 {
	return math.Round(math.Min(math.Max(hue, 0), 360)/stHueScale*10) / 10
}

func STCapabilitiesForDevice(device *config.NodeCfgDevice) []string {
	paramTypes := make([]string, 0, len(device.Params))
	for _, param := range device.Params {
		paramTypes = append(paramTypes, param.Type)
	}
	return GetSTCapabilities(paramTypes)
}

// Discovery drops any device whose params map to nothing beyond the always-present healthCheck, so nothing else may report state for one either.
func IsSTDiscoverable(device *config.NodeCfgDevice) bool {
	return len(STCapabilitiesForDevice(device)) > 1
}

func GetSTCapabilities(paramTypes []string) []string {
	capabilitySet := make(map[string]bool)

	for _, paramType := range paramTypes {
		switch strings.ToLower(paramType) {
		case ParamTypePower:
			capabilitySet[CapabilitySwitch] = true
		case ParamTypeBrightness:
			capabilitySet[CapabilitySwitchLevel] = true
		case ParamTypeHue, ParamTypeSaturation:
			capabilitySet[CapabilityColorControl] = true
		case ParamTypeCCT:
			capabilitySet[CapabilityColorTemperature] = true
		case ParamTypeSpeed:
			capabilitySet[CapabilityFanSpeed] = true
		case ParamTypeTemperature, ParamTypeSetpointTemperature:
			capabilitySet[CapabilityThermostatMode] = true
			capabilitySet[CapabilityThermostatHeatingSetpoint] = true
		}
	}

	// Always include healthCheck
	capabilitySet[CapabilityHealthCheck] = true

	capabilities := make([]string, 0, len(capabilitySet))
	for cap := range capabilitySet {
		capabilities = append(capabilities, cap)
	}

	return capabilities
}
