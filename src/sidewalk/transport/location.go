// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"maps"
	"math"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/sidewalk"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
)

// userInputMeasurement is the measurementType of a position an account principal set with UpdateResourcePosition, which says nothing of the device.
const userInputMeasurement = "UserInput"

// locationEvent is a position AWS IoT Wireless resolved, as it delivers it to a device's location destination: a GeoJSON Point, longitude first (https://docs.aws.amazon.com/iot-wireless/latest/developerguide/sidewalk-location-devices.html).
type locationEvent struct {
	Type             string             `json:"type"`
	Coordinates      []float64          `json:"coordinates"`
	Properties       positionProperties `json:"properties"`
	WirelessDeviceID string             `json:"WirelessDeviceId"`
}

type positionProperties struct {
	MeasurementType string `json:"measurementType"`
	// VerticalAccuracy is 0 on a UserInput position, which still carries the altitude it was set with.
	VerticalAccuracy *float64 `json:"verticalAccuracy"`
	Timestamp        string   `json:"timestamp"`
}

// Location turns a position AWS resolved into a write on the node's Location service (docs/en/specs/sidewalk.md section 8.6). No log line carries a coordinate.
func (Transport) Location(ctx context.Context, raw json.RawMessage) error {
	event, ok := readRuleEvent(ctx, raw, sidewalk.LocationTopicEnv)
	if !ok {
		return nil
	}
	msg := event.Location
	rctx := deviceContext(ctx, msg.WirelessDeviceID)
	point, err := parsePosition(msg.Coordinates, msg.Properties)
	if err != nil {
		rlog.Error(rctx).Err(err).Msg("Discarded a Sidewalk position without usable coordinates")
		return nil
	}
	resolvedAt, ok := sendTime(rctx, msg.Properties.Timestamp, "position")
	if !ok {
		return nil
	}
	sender, err := findSender(rctx, msg.WirelessDeviceID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to find the node of the wireless device")
	}
	if sender == nil {
		return nil
	}
	nodeCfg, _, err := sidewalk.NodeConfig(sender.nodeDetails)
	if err != nil {
		rlog.Error(rctx).Err(err).Msg("Discarded a Sidewalk position for a node with no usable stored config")
		return nil
	}
	serviceID, ok := nodeCfg.LocationServiceID()
	if !ok {
		rlog.Warn(rctx).Msg("Discarded a Sidewalk position for a node whose config declares no location service")
		return nil
	}
	consent, err := sender.node.ReadLocationConsent(sender.ctx, *nodeCfg)
	if err != nil {
		return rmerror.NewRMError(err, "failed to read the node's location consent")
	}
	if !consent {
		// Resolved before the device stopped sending; writing it would undo the clearing.
		rlog.Debug(rctx).Msg("Discarded a Sidewalk position: the node's location consent is withheld")
		return nil
	}

	params := map[string]interface{}{serviceID: point.values(nodeCfg, serviceID)}
	// No "sidewalk" block, which describes a frame the device sent; the time AWS gives the position stamps its points.
	fullParamsState := node.ReportedOrDesiredShadow{Params: params}
	if msg.Properties.MeasurementType != userInputMeasurement {
		fullParamsState.Online = utils.Ptr(true)
	}
	written, err := sender.receive(received{nodeCfg: *nodeCfg, params: params, sentAt: resolvedAt, online: fullParamsState.Online, fullParamsState: fullParamsState})
	if err != nil {
		return rmerror.NewRMError(err, "failed to receive the position")
	}
	if !written {
		return nil
	}
	rlog.Debug(rctx).Str("measurement_type", msg.Properties.MeasurementType).Msg("Wrote a Sidewalk position to the node shadow")
	return nil
}

// position is a point in decimal degrees and metres; altitude is nil when AWS resolved none.
type position struct {
	latitude, longitude float64
	altitude            *float64
}

// parsePosition reads GeoJSON coordinates, longitude first, keeping a UserInput altitude and a measured one only beside a vertical accuracy other than 0: [22.22, 11.11, 0], Wi-Fi, verticalAccuracy 0 -> latitude 11.11, longitude 22.22, no altitude; [33.33, -22.22, 11.11], UserInput, verticalAccuracy 0 -> altitude 11.11. Its errors carry no coordinate, as they are logged.
func parsePosition(coordinates []float64, properties positionProperties) (position, error) {
	if len(coordinates) < 2 {
		return position{}, rmerror.NewRMError(nil, "fewer than two coordinates")
	}
	parsed := position{longitude: coordinates[0], latitude: coordinates[1]}
	// AWS makes the altitude optional without a vertical accuracy, and its UserInput message gives one with verticalAccuracy 0 (https://docs.aws.amazon.com/iot-wireless/latest/developerguide/sidewalk-location-devices.html).
	noVerticalAccuracy := properties.VerticalAccuracy != nil && *properties.VerticalAccuracy == 0
	if len(coordinates) > 2 && (!noVerticalAccuracy || properties.MeasurementType == userInputMeasurement) {
		parsed.altitude = &coordinates[2]
	}
	if math.Abs(parsed.latitude) > 90 || math.Abs(parsed.longitude) > 180 {
		return position{}, rmerror.NewRMError(nil, "a coordinate is out of range")
	}
	return parsed, nil
}

// values is p under the param ids the service declares, null for a missing altitude, which deletes it: {"Latitude": 11.11, "Longitude": 22.22, "Altitude": nil}, without the ones it does not.
func (p position) values(nodeCfg *config.NodeCfg, serviceID string) map[string]interface{} {
	var altitude interface{}
	if p.altitude != nil {
		altitude = *p.altitude
	}
	return byParamID(nodeCfg, serviceID, map[string]interface{}{config.LatitudeParamType: p.latitude, config.LongitudeParamType: p.longitude, config.AltitudeParamType: altitude})
}

// byParamID keys values by the id of the service's param of each type, leaving out the types it does not declare: {"esp.param.latitude": 11.11} -> {"Lat": 11.11}.
func byParamID(nodeCfg *config.NodeCfg, serviceID string, byType map[string]interface{}) map[string]interface{} {
	values := map[string]interface{}{}
	for paramType, value := range byType {
		if param, ok := nodeCfg.FindParamByType(serviceID, paramType); ok {
			values[param.ID] = value
		}
	}
	return values
}

// clearPosition nulls the position, which deletes it from the shadow, in a copy of params that report the consent withheld, and returns any other params as they are: {"Location": {"Consent": false}} -> {"Location": {"Consent": false, "Latitude": nil, "Longitude": nil, "Altitude": nil}}.
func clearPosition(nodeCfg *config.NodeCfg, params map[string]interface{}) map[string]interface{} {
	serviceID, ok := nodeCfg.LocationServiceID()
	if !ok {
		return params
	}
	if given, reported := nodeCfg.GetLocationConsent(params); !reported || given {
		return params
	}
	values := maps.Clone(params[serviceID].(map[string]interface{}))
	maps.Copy(values, byParamID(nodeCfg, serviceID, map[string]interface{}{config.LatitudeParamType: nil, config.LongitudeParamType: nil, config.AltitudeParamType: nil}))
	cleared := maps.Clone(params)
	cleared[serviceID] = values
	return cleared
}
