// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package dynamodbutil

import (
	"fmt"
	"math"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
)

// DynamoDB's number range: https://docs.aws.amazon.com/amazondynamodb/latest/developerguide/Constraints.html
const (
	minNumber = 1e-130
	maxNumber = 1e126 // exclusive
)

// CheckJSONValue refuses a decoded JSON value DynamoDB cannot store, and a stored value JSON has no type for: {"a": 21.5} -> nil; {"a": 1e200}, {"": 1}, []byte -> error.
func CheckJSONValue(value any) error {
	switch typed := value.(type) {
	case nil, bool, string:
		return nil
	case float64:
		magnitude := math.Abs(typed)
		if typed != 0 && (magnitude < minNumber || magnitude >= maxNumber) {
			return rmerror.NewRMError(nil, "number out of DynamoDB's range")
		}
		return nil
	case []any:
		for _, element := range typed {
			if err := CheckJSONValue(element); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		for name, field := range typed {
			// DynamoDB attribute names have at least one character.
			if name == "" {
				return rmerror.NewRMError(nil, "empty field name")
			}
			if err := CheckJSONValue(field); err != nil {
				return err
			}
		}
		return nil
	// Binary and sets, which JSON has no type for.
	default:
		return rmerror.NewRMError(nil, fmt.Sprintf("%T is not a JSON value", value))
	}
}
