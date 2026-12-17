// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package claim

import "sync"

// ResetIssuerCache forgets the CA material a warm instance loaded, as a new instance would.
func ResetIssuerCache() {
	caOnce = sync.Once{}
	caCertPEM, caKeyARN, caIDCached, caLoadErr = "", "", "", nil
}
