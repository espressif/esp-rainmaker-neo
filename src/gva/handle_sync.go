// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package gva

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

	alexa_skill "github.com/espressif/esp-rainmaker-neo/src/alexa"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/utils/parallel"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	rmngctx "github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// syncFanout bounds the per-node workers one SYNC may run; same reasoning and same value
// as the Alexa discovery fan-out.
const syncFanout = 25

// syncNodeRef is a node together with the group it was reached through, which is what the
// per-node permission load needs.
type syncNodeRef struct {
	nodeID         string
	groupID        string
	cloudTransport string
}

// syncResult carries each node's outcome so one failure stays that node's own. done
// separates a worker that ran and produced nothing from one that never ran at all.
type syncResult struct {
	devices []Device
	err     error
	done    bool
}

func HandleSync(ctx context.Context, request GVARequest, accessToken string) (GVAResponse, error) {
	// Add request tracking for debugging intermittent issues
	startTime := time.Now()
	rlog.Info(ctx).Str("requestID", request.RequestID).Time("startTime", startTime).Msg("=== SYNC REQUEST START ===")

	userID, err := user.GetUserIDFromToken(ctx, accessToken)
	if err != nil {
		return GVAResponse{}, rmerror.NewRMError(err, "failed to get identity id")
	}

	rlog.Info(ctx).Str("requestID", request.RequestID).Str("userID", userID).Msg("processing SYNC for user")

	// Create context with user using identity ID
	rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(userID))

	ensureAccountLinkRecorded(rmngCtx, accessToken)

	// Get user's groups
	groups, err := group.ListGroupForUser(rmngCtx, "", true)
	if err != nil {
		return GVAResponse{}, rmerror.NewRMError(err, "failed to list groups")
	}

	// Same fan-out as Alexa discovery, and for the same reason: the per-node work is a
	// chain of AWS round trips, so a serial walk grows the response time linearly with
	// the account. SYNC runs in-region today, which makes each node cheaper than Alexa's
	// cross-region hop and is the only reason this has not failed yet — it scales the
	// same way and misses Google's budget at a larger device count.
	var refs []syncNodeRef
	for _, grp := range groups {
		rlog.Debug(rmngCtx).Interface("group", grp).Send()
		for nodeID, row := range grp.NodeGroupEntries {
			refs = append(refs, syncNodeRef{nodeID: nodeID, groupID: grp.GroupID, cloudTransport: row.CloudTransport})
		}
	}

	results, _, _, err := parallel.ProcessParallel(ctx, refs,
		func(_ context.Context, ref syncNodeRef) (syncResult, error) {
			nodeDevices, err := createDevicesFromNode(rmngCtx, ref)
			return syncResult{devices: nodeDevices, err: err, done: true}, nil
		},
		parallel.ParallelOptions{MaxRoutines: syncFanout},
	)
	if ctx.Err() != nil {
		return GVAResponse{}, rmerror.NewRMError(err, "sync fan-out did not complete")
	}
	if err != nil {
		rlog.Warn(rmngCtx).Err(err).Msg("skipping nodes whose sync panicked")
	}

	var devices []Device
	for i, result := range results {
		switch {
		case !result.done:
			// ProcessParallel recovers panics into a zero result, which would otherwise
			// drop the node with no trace at all.
			rlog.Error(rmngCtx).Str("nodeID", refs[i].nodeID).Msg("sync worker did not run for node")
		case result.err != nil:
			rlog.Error(rmngCtx).Err(result.err).Str("nodeID", refs[i].nodeID).Send()
		default:
			rlog.Debug(rmngCtx).Interface("nodeDevices", result.devices).Send()
			devices = append(devices, result.devices...)
		}
	}

	// Debug: Log all device IDs being returned
	var deviceIDs []string
	deviceIDCounts := make(map[string]int)
	for _, device := range devices {
		deviceIDs = append(deviceIDs, device.ID+" ("+device.Name.Name+")")
		deviceIDCounts[device.ID]++
	}

	// Check for duplicates
	var duplicates []string
	for deviceID, count := range deviceIDCounts {
		if count > 1 {
			duplicates = append(duplicates, fmt.Sprintf("%s (x%d)", deviceID, count))
		}
	}

	duration := time.Since(startTime)
	rlog.Info(rmngCtx).
		Str("requestID", request.RequestID).
		Interface("deviceIDs", deviceIDs).
		Interface("duplicates", duplicates).
		Int("totalDevices", len(devices)).
		Int("uniqueDevices", len(deviceIDCounts)).
		Dur("duration", duration).
		Msg("=== SYNC RESPONSE COMPLETE ===")

	payload := SyncPayload{
		AgentUserID: userID,
		Devices:     devices,
	}

	return CreateResponse(request.RequestID, payload), nil
}

func getNodeCfg(ctx *rmngctx.RmngContext, nodeID string) (config.NodeCfg, error) {
	rlog.Info(ctx).Str("nodeID", nodeID).Msg("fetching node config using ConfigService")

	// Use the centralized ConfigService
	configService := config.NewConfigService()
	configData, err := configService.Get(ctx, nodeID)
	if err != nil {
		return config.NodeCfg{}, rmerror.NewRMError(err, "failed to get node config from service")
	}

	// Marshal and unmarshal to convert interface{} to NodeCfg struct
	configBytes, err := json.Marshal(configData)
	if err != nil {
		return config.NodeCfg{}, rmerror.NewRMError(err, "failed to marshal config")
	}

	// Debug: Log raw config data
	rlog.Debug(ctx).Str("nodeID", nodeID).RawJSON("rawConfig", configBytes).Msg("raw config from ConfigService")

	nodeCfg := config.NodeCfg{}
	if err := json.Unmarshal(configBytes, &nodeCfg); err != nil {
		return config.NodeCfg{}, rmerror.NewRMError(err, "failed to unmarshal node config")
	}

	return nodeCfg, nil
}

func createDevicesFromNode(ctx *rmngctx.RmngContext, ref syncNodeRef) ([]Device, error) {
	nodeID, groupID := ref.nodeID, ref.groupID
	nodeCfg, err := getNodeCfg(ctx, nodeID)
	if err != nil {
		return []Device{}, rmerror.NewRMError(err, "failed to get node config")
	}

	rlog.Info(ctx).Interface("nodeCfg", nodeCfg).Str("nodeID", nodeID).Str("groupID", groupID).Send()

	// Debug: Log device names in config to check for duplicates
	var deviceNames []string
	for _, device := range nodeCfg.Devices {
		deviceNames = append(deviceNames, device.ID)
	}
	rlog.Info(ctx).Interface("deviceNames", deviceNames).Str("nodeID", nodeID).Msg("node config device names")

	var devices []Device
	if len(nodeCfg.Devices) > 0 {
		// Mark node as GVA-enabled since it has discoverable devices
		n := node.NewNode(nodeID)
		n.SetCloudTransport(ref.cloudTransport)
		err = n.UpdateGVAEnabled(ctx.Context, true)
		if err != nil {
			// Continue with discovery even if we fail to update the GVA enabled status
			rlog.Warn(ctx).Err(err).Msg("failed to update GVA enabled status")
		}

		// Send proactive notification to the device
		err = n.SendGVAEnabled(ctx.Context)
		if err != nil {
			// Continue with discovery even if notification fails
			rlog.Warn(ctx).Err(err).Msg("failed to send GVA enabled notification")
		}
	}

	// Best-effort: read reported shadow to resolve esp.param.name for device names
	var shadowParams map[string]interface{}
	err = user.LoadNodePermissions(ctx, groupID, nodeID)
	if err != nil {
		rlog.Debug(ctx).Err(err).Str("nodeID", nodeID).Msg("could not load node permissions for name resolution, using config names")
	} else {
		n := node.NewNode(nodeID)
		shadowData, shadowErr := n.ReadFromReportedShadow(ctx)
		if shadowErr != nil {
			rlog.Debug(ctx).Err(shadowErr).Str("nodeID", nodeID).Msg("could not read shadow for name resolution, using config names")
		} else {
			shadowParams = shadowData.Params
		}
	}

	for i, device := range nodeCfg.Devices {
		rlog.Info(ctx).Int("deviceIndex", i).Str("deviceName", device.ID).Str("nodeID", nodeID).Msg("processing device")

		newDevice := Device{}
		newDevice.ID = GetDeviceId(nodeID, device.ID)
		newDevice.Type = GetGVADeviceType(&device.Type)
		newDevice.Name = DeviceName{
			Name: resolveDeviceName(device, shadowParams),
		}
		newDevice.WillReportState = true

		rlog.Info(ctx).Str("generatedDeviceID", newDevice.ID).Str("deviceName", device.ID).Msg("created device")

		// Set device info
		if nodeCfg.Info.FWVersion != "" {
			newDevice.DeviceInfo = &DeviceInfo{
				Manufacturer: "ESP32",
				Model:        "RainMaker Device",
				SwVersion:    nodeCfg.Info.FWVersion,
			}
		}

		// Get traits and attributes based on device parameters
		traits, attributes, customData := GetDeviceCapabilities(device, groupID)
		newDevice.Traits = traits
		newDevice.Attributes = attributes
		newDevice.CustomData = customData

		devices = append(devices, newDevice)
	}

	return devices, nil
}

func GetDeviceCapabilities(device config.NodeCfgDevice, groupID string) ([]string, map[string]interface{}, map[string]interface{}) {
	customData := map[string]interface{}{
		"groupID": groupID,
	}

	var allTraits []string
	traitParamMap := make(map[string]string)
	var fanSpeedAttrs map[string]interface{}

	temperatureUnit := ""
	for _, param := range device.Params {
		traits := GetGVATraits(param)
		for _, trait := range traits {
			// Avoid duplicate traits
			found := false
			for _, existingTrait := range allTraits {
				if existingTrait == trait {
					found = true
					break
				}
			}
			if !found {
				allTraits = append(allTraits, trait)
			}

			// Map trait to parameter name for control operations
			switch trait {
			case TraitOnOff:
				traitParamMap["OnOff"] = param.ID
			case TraitBrightness:
				traitParamMap["Brightness"] = param.ID
			case TraitColorSetting:
				paramTypeLower := strings.ToLower(param.Type)
				if strings.Contains(paramTypeLower, "hue") {
					traitParamMap["ColorSetting_Hue"] = param.ID
				} else if strings.Contains(paramTypeLower, "saturation") {
					traitParamMap["ColorSetting_Saturation"] = param.ID
				} else if strings.Contains(paramTypeLower, "cct") {
					traitParamMap["ColorSetting_CCT"] = param.ID
				}
			case TraitModes:
				traitParamMap["Modes"] = param.ID
				// Distinct key: light-mode also gates query-time colour (see device_state.go addColorSettingState) and must not be conflated with other Modes params.
				if strings.ToLower(param.Type) == "esp.param.light-mode" || strings.ToLower(param.Type) == "light-mode" {
					traitParamMap["LightMode"] = param.ID
				}
			case TraitFanSpeed:
				traitParamMap["FanSpeed"] = param.ID
				fanSpeedAttrs = fanSpeedAttributes(param)
			case TraitToggles:
				traitParamMap["Toggles"] = param.ID
			case TraitTemperatureSetting:
				traitParamMap["TemperatureSetting"] = param.ID
				temperatureUnit = param.Unit
			}
		}
	}

	// Add trait to parameter mapping to custom data
	for trait, paramName := range traitParamMap {
		customData["paramMap_"+trait] = paramName
	}

	// Get attributes based on traits
	attributes := GetGVAAttributes(allTraits, device.Type)
	maps.Copy(attributes, fanSpeedAttrs)

	// Toggles comes only from a fan's bool direction param, hence the "oscillation" synonym.
	if toggleParam, hasToggle := traitParamMap["Toggles"]; hasToggle {
		attributes["availableToggles"] = []map[string]interface{}{{
			"name":        toggleParam,
			"name_values": []map[string]interface{}{{"name_synonym": []string{toggleParam, "oscillation"}, "lang": "en"}},
		}}
	}

	// The device is the authority on the unit it reports in, so a declared `unit` overrides
	// the trait default. Only C is mapped until F↔C conversion lands; anything else keeps the default.
	if _, hasTemperature := traitParamMap["TemperatureSetting"]; hasTemperature {
		attributes["thermostatTemperatureUnit"] = GVATemperatureUnit(temperatureUnit)
	}

	// Build ColorSetting attributes based on actual params present
	_, hasHue := traitParamMap["ColorSetting_Hue"]
	_, hasSat := traitParamMap["ColorSetting_Saturation"]
	// "rgb" pairs with the spectrumRgb reported by QUERY/Report State.
	if hasHue || hasSat {
		attributes["colorModel"] = "rgb"
	}
	if _, hasCCT := traitParamMap["ColorSetting_CCT"]; hasCCT {
		// Find the CCT param to read its bounds for temperature range
		for _, param := range device.Params {
			paramTypeLower := strings.ToLower(param.Type)
			if paramTypeLower == "esp.param.cct" || paramTypeLower == "cct" {
				if param.Bounds != nil && param.Bounds.Min != nil && param.Bounds.Max != nil {
					attributes["colorTemperatureRange"] = map[string]interface{}{
						"temperatureMinK": *param.Bounds.Min,
						"temperatureMaxK": *param.Bounds.Max,
					}
				} else {
					// Default range for typical CCT lights
					attributes["colorTemperatureRange"] = map[string]interface{}{
						"temperatureMinK": 2700,
						"temperatureMaxK": 6500,
					}
				}
				break
			}
		}
	}

	// Build Modes attributes if Modes trait is present
	if modesParamName, hasModes := traitParamMap["Modes"]; hasModes {
		for _, param := range device.Params {
			if param.ID == modesParamName {
				availableModes := buildModesAttribute(param)
				if availableModes != nil {
					attributes["availableModes"] = availableModes
				}
				break
			}
		}
	}

	return allTraits, attributes, customData
}

const maxModeSettings = 50

// fanSpeedAttributes names each speed in the param's bounds by its own value, so a SetFanSpeed name converts straight back to the int the device takes: bounds 1..3 -> speeds "1" (low), "2" (medium), "3" (high). A speed param without usable bounds is driven by percent instead.
func fanSpeedAttributes(param config.NodeCfgDeviceParam) map[string]interface{} {
	lo, hi, step, ok := param.IntBounds()
	if !ok || (hi-lo)/step+1 > maxModeSettings {
		return map[string]interface{}{"supportsFanSpeedPercent": true}
	}

	var speeds []map[string]interface{}
	for v := lo; v <= hi; v += step {
		name := fmt.Sprintf("%d", v)
		synonyms := []string{name}
		switch v {
		case lo:
			synonyms = append(synonyms, "low", "minimum")
		case hi:
			synonyms = append(synonyms, "high", "maximum")
		case (lo + hi) / 2:
			synonyms = append(synonyms, "medium")
		}
		speeds = append(speeds, map[string]interface{}{
			"speed_name":   name,
			"speed_values": []map[string]interface{}{{"speed_synonym": synonyms, "lang": "en"}},
		})
	}
	return map[string]interface{}{"availableFanSpeeds": map[string]interface{}{"speeds": speeds, "ordered": true}}
}

func buildModesAttribute(param config.NodeCfgDeviceParam) interface{} {
	// For int-type mode params, generate mode values from bounds
	if param.DataType == "int" && param.Bounds != nil && param.Bounds.Min != nil && param.Bounds.Max != nil {
		min := *param.Bounds.Min
		max := *param.Bounds.Max

		if max-min+1 > maxModeSettings {
			rlog.Warn(context.TODO()).Int("min", min).Int("max", max).Msg("mode range too large, skipping modes attribute")
			return nil
		}

		var settings []map[string]interface{}
		for i := min; i <= max; i++ {
			modeName := fmt.Sprintf("%d", i)
			settings = append(settings, map[string]interface{}{
				"setting_name": modeName,
				"setting_values": []map[string]interface{}{
					{
						"setting_synonym": []string{modeName},
						"lang":            "en",
					},
				},
			})
		}

		return []map[string]interface{}{
			{
				"name": "mode",
				"name_values": []map[string]interface{}{
					{
						"name_synonym": []string{"mode", "light mode"},
						"lang":         "en",
					},
				},
				"settings": settings,
				"ordered":  true,
			},
		}
	}

	return nil
}

// resolveDeviceName returns the esp.param.name value from shadow if available,
// otherwise falls back to the device config name.
func resolveDeviceName(device config.NodeCfgDevice, shadowParams map[string]interface{}) string {
	if shadowParams == nil {
		return device.ID
	}
	deviceData, ok := shadowParams[device.ID]
	if !ok {
		return device.ID
	}
	deviceMap, ok := deviceData.(map[string]interface{})
	if !ok {
		return device.ID
	}
	for _, param := range device.Params {
		if param.Type == alexa_skill.RMParamName {
			if nameVal, ok := deviceMap[param.ID].(string); ok && nameVal != "" {
				return nameVal
			}
			break
		}
	}
	return device.ID
}
