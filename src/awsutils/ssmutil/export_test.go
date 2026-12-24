// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package ssmutil

import "time"

// SetNow replaces the TTL clock and returns a function that restores it.
func SetNow(f func() time.Time) (restore func()) {
	now = f
	return func() { now = time.Now }
}
