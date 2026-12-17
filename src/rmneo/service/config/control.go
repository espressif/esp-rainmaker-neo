// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package config

// ParamsForControl turns a device-type-addressed group control message into this node's own parameter write, the shape a unicast write has, so a node on a plugin transport receives what the firmware of a direct node derives for itself: with a config declaring device "Light" of type esp.device.light holding "Power" of type esp.param.power, {"esp.device.light": {"params": {"esp.param.power": true}}} -> {"Light": {"Power": true}}. A device type the node lacks, a param type the device lacks, and a sub-key other than params are skipped; nil when nothing applies.
func (nc NodeCfg) ParamsForControl(control map[string]interface{}) map[string]interface{} {
	params := map[string]interface{}{}
	for deviceType, spec := range control {
		wanted, _ := spec.(map[string]interface{})
		byType, _ := wanted["params"].(map[string]interface{})
		if len(byType) == 0 {
			continue
		}
		for _, device := range nc.Devices {
			if device.Type != deviceType {
				continue
			}
			for paramType, value := range byType {
				param, ok := nc.FindParamByType(device.ID, paramType)
				if !ok {
					continue
				}
				deviceParams, _ := params[device.ID].(map[string]interface{})
				if deviceParams == nil {
					deviceParams = map[string]interface{}{}
					params[device.ID] = deviceParams
				}
				deviceParams[param.ID] = value
			}
		}
	}
	if len(params) == 0 {
		return nil
	}
	return params
}
