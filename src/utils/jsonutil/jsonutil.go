// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package jsonutils converts between a dotted key path ("Light.Power")
// and its nested map form ({"Light":{"Power":<value>}}), merges JSON documents per RFC 7396, decodes JSON that may not carry unknown fields, and measures nesting depth.
// Maps are built directly, not via JSON text, so values keep their exact Go type.
package jsonutil

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// SplitPath splits a dotted path into segments, erroring on an empty path or
// segment. The single source of truth for path validity.
func SplitPath(path string) ([]string, error) {
	if path == "" {
		return nil, fmt.Errorf("path is empty")
	}
	segments := strings.Split(path, ".")
	for _, seg := range segments {
		if seg == "" {
			return nil, fmt.Errorf("path %q has an empty segment", path)
		}
	}
	return segments, nil
}

// ToJson expands a dotted path and leaf value into a nested map, one nesting
// key per segment.
func ToJson(path string, value interface{}) (map[string]interface{}, error) {
	segments, err := SplitPath(path)
	if err != nil {
		return nil, err
	}

	root := map[string]interface{}{}
	node := root
	for _, seg := range segments[:len(segments)-1] {
		child := map[string]interface{}{}
		node[seg] = child
		node = child
	}
	node[segments[len(segments)-1]] = value
	return root, nil
}

// ToPath flattens a nested map into dotted-path keys, the inverse of ToJson. An
// empty map is kept as a leaf.
func ToPath(nested map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	flatten("", nested, out)
	return out
}

func flatten(prefix string, value interface{}, out map[string]interface{}) {
	m, ok := value.(map[string]interface{})
	if !ok || len(m) == 0 {
		out[prefix] = value
		return
	}
	for k, v := range m {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		flatten(key, v, out)
	}
}

// MergePatch applies patch per RFC 7396: {"a":1,"b":2} + {"b":null,"c":3} -> {"a":1,"c":3}.
func MergePatch(target, patch json.RawMessage) json.RawMessage {
	if !isObject(patch) {
		return patch
	}
	var targetFields map[string]any
	if isObject(target) {
		targetFields = decodeObject(target)
	}
	merged, err := json.Marshal(mergeFields(targetFields, decodeObject(patch)))
	if err != nil {
		return patch
	}
	return merged
}

// mergeFields: target may be nil.
func mergeFields(target, patch map[string]any) map[string]any {
	if target == nil {
		target = map[string]any{}
	}
	for field, value := range patch {
		patchChild, isChildObject := value.(map[string]any)
		switch {
		case value == nil:
			delete(target, field)
		case isChildObject:
			targetChild, _ := target[field].(map[string]any)
			target[field] = mergeFields(targetChild, patchChild)
		default:
			target[field] = value
		}
	}
	return target
}

// isObject reports whether raw is valid JSON holding one object: `{"a":1}` -> true, `{"a":` or `[1]` -> false.
func isObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed)
}

// decodeObject decodes raw, already checked with isObject, keeping numbers exact (UseNumber).
func decodeObject(raw json.RawMessage) map[string]any {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var fields map[string]any
	_ = decoder.Decode(&fields)
	return fields
}

// DecodeStrict refuses a field target has no place for: {"a": 1, "x": 2} into struct{A int} is an error.
func DecodeStrict(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

// MeasureNestingDepth counts without decoding, skipping brackets inside strings: `{"a": [1]}` -> 2, `"[x]"` -> 0.
func MeasureNestingDepth(raw []byte) int {
	depth, deepest, inString, escaped := 0, 0, false, false
	for _, char := range raw {
		switch {
		case escaped:
			escaped = false
		case inString && char == '\\':
			escaped = true
		case char == '"':
			inString = !inString
		case inString:
		case char == '{' || char == '[':
			depth++
			deepest = max(deepest, depth)
		case char == '}' || char == ']':
			depth--
		}
	}
	return deepest
}
