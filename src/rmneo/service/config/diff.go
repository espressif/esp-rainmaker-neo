// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"reflect"
	"sort"
)

// DeviceListDiff is the device-id delta between two node configs. IDs with an
// empty string are ignored — they are not addressable as VA endpoints.
type DeviceListDiff struct {
	Added   []string
	Removed []string
	Changed []string
}

// HasChanges reports whether any device was added, removed, or structurally changed.
func (d DeviceListDiff) HasChanges() bool {
	return len(d.Added) > 0 || len(d.Removed) > 0 || len(d.Changed) > 0
}

// WithDevices returns c with only the devices whose ID is in ids, in config order: devices [A B C], ids [C A] -> [A C].
func (c NodeCfg) WithDevices(ids []string) NodeCfg {
	want := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		want[id] = struct{}{}
	}
	devices := make([]NodeCfgDevice, 0, len(ids))
	for _, d := range c.Devices {
		if _, ok := want[d.ID]; ok {
			devices = append(devices, d)
		}
	}
	c.Devices = devices
	return c
}

// DiffDevices compares the device lists of two node configs by device ID.
// "Changed" means the device's type, params, attributes, or primary field differ
// after normalising slice order — so a boot that re-sends an equivalent config
// does not look like a change.
func DiffDevices(oldCfg, newCfg NodeCfg) DeviceListDiff {
	oldByID := devicesByID(oldCfg.Devices)
	newByID := devicesByID(newCfg.Devices)

	var diff DeviceListDiff
	for id, newDev := range newByID {
		oldDev, existed := oldByID[id]
		if !existed {
			diff.Added = append(diff.Added, id)
			continue
		}
		if !devicesEqual(oldDev, newDev) {
			diff.Changed = append(diff.Changed, id)
		}
	}
	for id := range oldByID {
		if _, still := newByID[id]; !still {
			diff.Removed = append(diff.Removed, id)
		}
	}
	sort.Strings(diff.Added)
	sort.Strings(diff.Removed)
	sort.Strings(diff.Changed)
	return diff
}

func devicesByID(devices []NodeCfgDevice) map[string]NodeCfgDevice {
	out := make(map[string]NodeCfgDevice, len(devices))
	for _, d := range devices {
		if d.ID == "" {
			continue
		}
		out[d.ID] = d
	}
	return out
}

func devicesEqual(a, b NodeCfgDevice) bool {
	return reflect.DeepEqual(normalizeDevice(a), normalizeDevice(b))
}

func normalizeDevice(d NodeCfgDevice) NodeCfgDevice {
	params := append([]NodeCfgDeviceParam(nil), d.Params...)
	sort.Slice(params, func(i, j int) bool { return params[i].ID < params[j].ID })
	for i := range params {
		props := append([]string(nil), params[i].Properties...)
		sort.Strings(props)
		params[i].Properties = props
	}
	attrs := append([]NodeCfgDeviceAttr(nil), d.Attributes...)
	sort.Slice(attrs, func(i, j int) bool { return attrs[i].Name < attrs[j].Name })
	d.Params = params
	d.Attributes = attrs
	return d
}
