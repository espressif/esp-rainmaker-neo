// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package gva

import "testing"

// The param's `unit` is the device's own statement of what it reports in, and the data model
// does not restrict it. Google's TemperatureSetting trait expresses only C or F, and the field
// is mandatory on the trait, so an unexpressible or absent token keeps the default rather than
// being dropped -- omitting it would make the trait invalid.
func TestGVATemperatureUnit(t *testing.T) {
	tests := []struct {
		name     string
		declared string
		want     string
	}{
		{name: "undeclared keeps the default, so pre-existing configs are unchanged", declared: "", want: "C"},
		{name: "celsius", declared: "celsius", want: "C"},
		{name: "fahrenheit keeps C until values are converted, since Google reads every value as celsius", declared: "fahrenheit", want: "C"},
		{name: "a token the trait cannot express keeps the default", declared: "kelvin", want: "C"},
		{name: "an unknown token keeps the default", declared: "rankine", want: "C"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := GVATemperatureUnit(tt.declared); got != tt.want {
				t.Errorf("GVATemperatureUnit(%q) = %q, want %q", tt.declared, got, tt.want)
			}
		})
	}
}
