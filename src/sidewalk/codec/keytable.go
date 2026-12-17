// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package codec

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/service/config"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
)

// CodeField is the config field that gives a parameter its codec id, as firmware names it.
const CodeField = "code"

// metadataParamTypes are the parameter types the device only relays back rather than acts on. The cloud writes them straight to the shadow instead of spending radio bytes on them.
//
// esp.param.name is the case that forces this to exist: Alexa, Google Home and SmartThings read a device's name from its reported shadow, so a name that never reaches it leaves all three calling the device by its bare id.
var metadataParamTypes = map[string]bool{
	"esp.param.name": true,
}

// KeyTable is the node's dictionary: one-byte id <-> parameter for the parameters that travel, plus the declared ones that never do, which the cloud writes to the shadow.
type KeyTable struct {
	byID    map[uint8]Entry
	byName  map[paramRef]uint8
	inCloud map[paramRef]bool
}

// paramRef keys by the pair, not the joined "Device.Param", which "A.B"+"C" and "A"+"B.C" share.
type paramRef struct{ device, param string }

// radioConfig is the part of a stored config the dictionary reads.
type radioConfig struct {
	Devices  []radioOwner `json:"devices"`
	Services []radioOwner `json:"services"`
}

type radioOwner struct {
	ID     string       `json:"id"`
	Params []radioParam `json:"params"`
}

// radioParam is the part of a config parameter the dictionary reads, so a malformed field it does not need cannot refuse the config. The code and valid_strs stay raw, since they only matter if the parameter travels.
type radioParam struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	DataType  string          `json:"data_type"`
	Code      json.RawMessage `json:"code"`
	ValidStrs json.RawMessage `json:"valid_strs"`
}

// hasValue reports whether a raw field has a value. A null one has none.
func hasValue(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// staysInCloud reports whether the parameter never travels whatever its code: a name, a free-form string, an object or an array. The codec spec has the cloud write such a parameter into the shadow.
func (p radioParam) staysInCloud() bool {
	if metadataParamTypes[p.Type] {
		return true
	}
	switch NormalizeDataType(p.DataType) {
	case config.DataTypeString:
		// No valid_strs, or an empty list, is a free-form string; one that is not a list is left for radioType to refuse.
		if !hasValue(p.ValidStrs) {
			return true
		}
		strs, err := parseStrs(p.ValidStrs)
		return err == nil && len(strs) == 0
	case config.DataTypeObject, config.DataTypeArray:
		return true
	}
	return false
}

// radioType reports how the parameter travels, TypeNone when it does not, and an enum's strings. The code of a parameter that stays in the cloud is left unchecked.
func (p radioParam) radioType() (ValueType, []string, error) {
	if !hasValue(p.Code) || p.staysInCloud() {
		return TypeNone, nil, nil
	}
	if NormalizeDataType(p.DataType) == config.DataTypeString {
		strs, err := parseStrs(p.ValidStrs)
		if err != nil {
			return TypeNone, nil, err
		}
		return TypeEnum, strs, nil
	}
	valueType, err := ValueTypeFor(p.DataType)
	return valueType, nil, err
}

// parseStrs reads valid_strs, a list of strings: ["off", "heat"]; "heat", ["off", 1] and ["off", null] are refused.
func parseStrs(raw json.RawMessage) ([]string, error) {
	var items []interface{}
	if err := json.Unmarshal(raw, &items); err != nil || !IsStringList(items) {
		return nil, rmerror.NewRMError(ErrInvalidStrs, string(raw))
	}
	strs := make([]string, len(items))
	for i, item := range items {
		strs[i] = item.(string)
	}
	return strs, nil
}

// IsStringList reports whether a decoded JSON value is a list holding only strings, the one form valid_strs may have.
func IsStringList(v interface{}) bool {
	items, ok := v.([]interface{})
	return ok && !slices.ContainsFunc(items, func(item interface{}) bool {
		_, isString := item.(string)
		return !isString
	})
}

// BuildKeyTable reads the node's dictionary from its stored config document, decoded JSON as the upload route stores it. Firmware gives every parameter a code under CodeField, as the string of its digits, and both sides use it as given: {"id": "Power", "data_type": "bool", "code": "1"} under device "Light" -> id 1 is Light.Power, a bool. A JSON integer code reads the same, so "6", "06" and 6 are one id.
//
// A bool, int or float travels, and so does a string with a non-empty valid_strs, as an enum. A parameter with no code never travels, and neither does a name, a free-form string, an object or an array, whose code is not checked; the table records those four as staying in the cloud. The table is refused when a device or service is named config.NotifyParamsKey, when a parameter is declared twice, when one with a code has a data type the codec does not know or an enum's valid_strs is not a list of strings, or when one that travels has a code parseID refuses or that another one that travels has.
func BuildKeyTable(doc map[string]interface{}) (KeyTable, error) {
	if doc == nil {
		return KeyTable{}, rmerror.NewRMError(nil, "codec: no configuration to build a dictionary from")
	}
	var cfg radioConfig
	if err := utils.ConvertAnyToAny(doc, &cfg); err != nil {
		return KeyTable{}, rmerror.NewRMError(err, "codec: configuration does not decode")
	}

	table := KeyTable{byID: map[uint8]Entry{}, byName: map[paramRef]uint8{}, inCloud: map[paramRef]bool{}}
	declared := map[paramRef]bool{}
	for _, owner := range slices.Concat(cfg.Devices, cfg.Services) {
		// The radio paths write reported params, where this key sends notifications.
		if owner.ID == config.NotifyParamsKey {
			return KeyTable{}, ErrReservedName
		}
		for _, param := range owner.Params {
			ref := paramRef{owner.ID, param.ID}
			// The same name twice makes every write to it ambiguous, so the node is left unusable instead.
			if declared[ref] {
				return KeyTable{}, rmerror.NewRMError(ErrDuplicateParam, fmt.Sprintf("%s.%s", owner.ID, param.ID))
			}
			declared[ref] = true
			if param.staysInCloud() {
				table.inCloud[ref] = true
				continue
			}
			valueType, strs, err := param.radioType()
			if err != nil {
				return KeyTable{}, rmerror.NewRMError(err, fmt.Sprintf("%s.%s", owner.ID, param.ID))
			}
			if valueType == TypeNone {
				continue
			}

			id, err := parseID(param.Code)
			if err != nil {
				return KeyTable{}, rmerror.NewRMError(err, fmt.Sprintf("%s.%s", owner.ID, param.ID))
			}
			if taken, dup := table.byID[id]; dup {
				return KeyTable{}, rmerror.NewRMError(ErrDuplicateID, fmt.Sprintf("%d is %s.%s and %s.%s", id, taken.Device, taken.Param, owner.ID, param.ID))
			}
			table.byID[id] = Entry{ID: id, Device: owner.ID, Param: param.ID, Type: valueType, Strs: strs}
			table.byName[ref] = id
		}
	}
	return table, nil
}

// maxIDDigits is the most digits a string code may have: "255".
const maxIDDigits = 3

// parseID reads a codec id from 0 to 255, given as a JSON integer or as a string of 1 to 3 ASCII digits: 7, "7" and "007" -> 7; 7.5, 256, "", " 7", "+7", "7.0", "0x7" and "256" are refused.
func parseID(raw json.RawMessage) (uint8, error) {
	digits := string(raw)
	if len(raw) > 0 && raw[0] == '"' {
		var unquoted string
		if err := json.Unmarshal(raw, &unquoted); err != nil || !isIDDigits(unquoted) {
			return 0, rmerror.NewRMError(ErrInvalidID, string(raw))
		}
		digits = unquoted
	}
	id, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || id < 0 || id > math.MaxUint8 {
		return 0, rmerror.NewRMError(ErrInvalidID, string(raw))
	}
	return uint8(id), nil
}

// isIDDigits reports whether code is 1 to maxIDDigits ASCII digits, with no sign, space or point.
func isIDDigits(code string) bool {
	if code == "" || len(code) > maxIDDigits {
		return false
	}
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}

// Lookup finds the entry for a device and parameter, which is the direction the to-node function needs. It reports false for a parameter that does not travel; StaysInCloud tells one the cloud writes itself from one that cannot be sent.
func (k KeyTable) Lookup(device, param string) (Entry, bool) {
	id, ok := k.byName[paramRef{device, param}]
	if !ok {
		return Entry{}, false
	}
	return k.byID[id], true
}

// StaysInCloud reports whether a declared parameter never travels, with or without a code: a name, a free-form string, an object or an array. The cloud writes it to the shadow instead.
func (k KeyTable) StaysInCloud(device, param string) bool {
	return k.inCloud[paramRef{device, param}]
}
