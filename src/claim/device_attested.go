// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package claim

import (
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// deviceAttestedClaimantSentinel prefixes the claimant under device_attested, which has no caller; the claimant is this prefix joined to the MAC. The user-ID minting path cannot produce it, so a real caller never collides with it.
const deviceAttestedClaimantSentinel = "__device_attested__"

// deviceAttested proves possession through the secrets service, so its claim key is the MAC alone and no caller is required.
type deviceAttested struct{}

const registeredFromDeviceAttested = "self-claim"

func (deviceAttested) Mode() string { return "device_attested" }

func (deviceAttested) RegisteredFrom() string { return registeredFromDeviceAttested }

// NewClaimKey ignores callerID: this variant has no caller dimension.
func (deviceAttested) NewClaimKey(macAddr, _ string) (ClaimKey, error) {
	normalizedMac, err := NormalizeMacAddr(macAddr)
	if err != nil {
		return ClaimKey{}, err
	}
	// The claimant is the reservation table's partition key, so it is sharded by MAC: one fixed value would put every device_attested write on one partition, unbounded since this variant has no quota and reservations are never deleted. The same MAC always derives the same claimant, keeping one identity per device. A future variant without a caller must shard the same way.
	return ClaimKey{ClaimantID: deviceAttestedClaimantSentinel + "#" + normalizedMac, MacAddr: normalizedMac}, nil
}

// EnforceQuota never refuses: device_attested has no user quota and could not have one, since its claim key carries no caller to count against. The secrets service is the abuse control instead, bounding issuance to devices actually manufactured (Req 6.5, 14.4).
func (deviceAttested) EnforceQuota(*rmngctx.RmngContext, string) error {
	return nil
}
