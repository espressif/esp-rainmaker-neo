// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

/*
Package claim holds the logic shared by the claim-initiate and claim-verify
Lambdas: the configured variant, MAC normalization, claim-key construction,
and the per-caller quota.

The variant and the quota are read at runtime from the claiming configuration
document in SSM (ca_bootstrap.ParamConfig), set through the admin config
API — not from deploy-time inputs. Deploying the claim stack group stands up
the infrastructure; the configuration (plus a minted CA) is what turns claiming
on. A configuration with no variant reads as off, and the handlers fail closed.

A claim vends a certificate and assigns a node ID. It confers no permission
over the node. Device control comes from the primary user-node mapping,
established separately by challenge-response — a proof of physical possession.
The reservation is therefore not an authorization record: it exists to make
node IDs stable and idempotent, to bound how many a caller can mint, and to
stop one caller's claim from disturbing another's device. Anything later
scoped to a node's owner must key on the primary mapping, never on this table.

The claim key is what carries that last property. It decides which reservation
— and therefore which node ID — a request resolves to, and its shape differs
by variant:

  - The variant that cannot prove possession (user_authenticated) keys on
    {mac_addr, caller}. Without the caller dimension, one caller claiming
    another caller's MAC would resolve to the same node ID and replace the
    certificate on a device already in service — an unauthenticated denial of
    service against someone else's hardware.
  - The variant that can prove possession (device_attested) keys on mac_addr
    alone. The caller dimension would buy nothing there and would cost
    correctness: a device changing hands should keep one identity, not
    accumulate an orphaned node per previous owner.

See docs/en/specs/assisted-claiming.md.
*/
package claim

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

	"github.com/espressif/esp-rainmaker-neo/src/claim/ca_bootstrap"
)

// Variant is the claiming mode. Its string values are the ones accepted by the
// admin config API (validated via ValidateConfiguredMode) and stored as the
// configuration's Mode.
type Variant string

const (
	// VariantUserAuthenticated gates the claim on an authenticated caller.
	// This is the only variant that vends certificates to users, and it is
	// what any deployment enabling claiming gets.
	VariantUserAuthenticated Variant = "user_authenticated"
	// VariantDeviceAttested gates the claim on the device proving itself
	// against the secrets service, with no caller dimension.
	VariantDeviceAttested Variant = "device_attested"
)

// DefaultMaxNodesPerClaimant bounds how many node IDs one caller can mint over its lifetime: reservations are never deleted, so removing a node does not free its slot. A reclaimable quota would be no bound, since a caller could mint, release and mint again (Req 14).
const DefaultMaxNodesPerClaimant = 20

// deviceAttestedClaimantSentinel prefixes the claimant under device_attested, which has no caller; the claimant is this prefix joined to the MAC. The user-ID minting path cannot produce it, so a real caller never collides with it.
const deviceAttestedClaimantSentinel = "__device_attested__"

// macSeparators are stripped before a MAC is stored or looked up.
const macSeparators = ":-."

// Provenance tag keys, reusing the fleet-index fields the admin dashboard already registers ("Registered From", "Created By"), so a `registered_from` search finds claimed nodes like any dashboard-registered one.
const (
	TagKeyRegisteredFrom = "registered_from"
	TagKeyCreatedBy      = "created_by"
	TagKeyRegisteredAt   = "registered_at"
)

// Provenance values for TagKeyRegisteredFrom, distinct per variant because one node was asked for by a user and the other was proven by the hardware.
const (
	registeredFromUserAuthenticated = "claim"
	registeredFromDeviceAttested    = "auth-claim"
)

// RegisteredFrom returns the provenance value recorded for this variant, or ""
// if the variant is unknown.
func (v Variant) RegisteredFrom() string {
	switch v {
	case VariantUserAuthenticated:
		return registeredFromUserAuthenticated
	case VariantDeviceAttested:
		return registeredFromDeviceAttested
	}
	return ""
}

// RegisteredAtTag records when a node first entered the fleet, which nothing else shows an administrator: reg_ts sits on the node row but the fleet index reads shadows, and iot:DescribeThing has no creation date.
//
// RFC 3339 UTC so it sorts lexicographically in a fleet-index range query; its colons are safe because tags split on the first one only.
func RegisteredAtTag(t time.Time) string {
	return formatTag(TagKeyRegisteredAt, t.UTC().Format(time.RFC3339))
}

// ProvenanceTags returns the "key:value" tags to stamp on a claimed node. They are set by the server, never taken from the request, so a user cannot label their node as dashboard-registered, the provenance an administrator relies on.
//
// callerID is the user who drove the claim, not the key's claimant: a device_attested key carries no user, yet who initiated the claim is still worth recording for support and audit.
//
// The device_attested sentinel is filtered out defensively, since it is not a user and must never appear as "Created By".
func ProvenanceTags(variant Variant, callerID string) []string {
	// Every claimed node records which variant registered it; an unknown variant gets no tags.
	registeredFrom := variant.RegisteredFrom()
	if registeredFrom == "" {
		return nil
	}
	tags := []string{formatTag(TagKeyRegisteredFrom, registeredFrom)}

	// Only a real user is recorded as the creator; an empty caller or the device_attested sentinel is not one.
	callerIsUser := callerID != "" && !strings.HasPrefix(callerID, deviceAttestedClaimantSentinel)
	if callerIsUser {
		tags = append(tags, formatTag(TagKeyCreatedBy, callerID))
	}

	// registered_at is left out: these tags are stamped on every claim, but it must be written once, on the first claim only, so a re-claimed device keeps its original date.
	return tags
}

// formatTag formats one "key:value" node tag.
func formatTag(key, value string) string {
	return key + ":" + value
}

// ErrUnknownVariant marks a configured variant this build does not recognise; callers map it to 500, since it means a misconfigured deployment, never a bad request.
var ErrUnknownVariant = errors.New("unknown claiming variant")

// LoadActiveClaimVariant reads the configured variant from SSM, cached for this hot path. It returns "", failing the claim closed, when the configuration is missing or unreadable.
func LoadActiveClaimVariant(ctx context.Context) Variant {
	claimingConfig, err := ca_bootstrap.LoadClaimingConfig(ctx, ca_bootstrap.ParamConfig, true)
	if err != nil {
		return ""
	}
	return Variant(strings.TrimSpace(claimingConfig.Mode))
}

// IsValid reports whether v names a variant this build understands.
func (v Variant) IsValid() bool {
	switch v {
	case VariantUserAuthenticated, VariantDeviceAttested:
		return true
	}
	return false
}

// IsImplemented reports whether v is built, not merely recognized. An unimplemented variant (device_attested today) must never be accepted: its entitlement check does not exist, so claims under its name would be weaker than the name implies.
func (v Variant) IsImplemented() bool {
	return v == VariantUserAuthenticated
}

// ValidateConfiguredMode checks an operator-supplied mode before it is stored, so a bad value fails at the config API rather than at claim time. An empty mode means claiming is off; any other must be recognized and implemented. It lives here, not in ca_bootstrap, because it needs Variant and ca_bootstrap must not import claim.
func ValidateConfiguredMode(mode string) error {
	trimmedMode := strings.TrimSpace(mode)
	if trimmedMode == "" {
		return nil
	}
	variant := Variant(trimmedMode)
	if !variant.IsValid() {
		return rmerror.NewRMError(nil, fmt.Sprintf("unknown claiming mode %q", trimmedMode))
	}
	if !variant.IsImplemented() {
		return rmerror.NewRMError(nil, fmt.Sprintf("claiming mode %q is recognized but not implemented yet", trimmedMode))
	}
	return nil
}

// RequiresCaller reports whether the variant needs an authenticated caller.
// device_attested authenticates the device, not a user.
func (v Variant) RequiresCaller() bool {
	return v == VariantUserAuthenticated
}

// NormalizeMacAddr strips separators, upper-cases, and validates that what remains is 12 or 16 hexadecimal characters.
//
// The MAC identifies the device in the claim key, so "AA:BB:CC:DD:EE:FF", "aa-bb-cc-dd-ee-ff" and "AABBCCDDEEFF" must resolve to one reservation; stored verbatim, one device would get three node IDs, certificates and quota slots (Req 2.2, 2.3).
func NormalizeMacAddr(macAddr string) (string, error) {
	// Drop separators and upper-case the rest in one pass; returning -1 removes the character.
	normalizedMac := strings.Map(func(char rune) rune {
		if strings.ContainsRune(macSeparators, char) {
			return -1
		}
		return unicode.ToUpper(char)
	}, strings.TrimSpace(macAddr))

	// 12 characters is a MAC-48, 16 an EUI-64.
	macLength := len(normalizedMac)
	if macLength != 12 && macLength != 16 {
		return "", rmerror.NewRMError(nil, "mac_addr must be 12 or 16 hexadecimal characters")
	}
	// Decoding fails on any non-hex character; the even length checked above rules out its odd-length error.
	if _, err := hex.DecodeString(normalizedMac); err != nil {
		return "", rmerror.NewRMError(nil, "mac_addr must be hexadecimal")
	}
	return normalizedMac, nil
}

// ClaimKey identifies the reservation a claim resolves to. Its fields map directly
// onto the reservation table's partition and sort keys.
type ClaimKey struct {
	// ClaimantID is who the claim is recorded against: the caller's internal user ID, or the device sentinel under device_attested. It is not a tenant; this deployment model has no tenancy.
	ClaimantID string
	MacAddr    string
}

// NewClaimKey builds the claim key for a variant; callerID is the authenticated caller's resolved internal user ID, ignored under device_attested, which has no caller dimension.
func NewClaimKey(variant Variant, macAddr, callerID string) (ClaimKey, error) {
	normalizedMac, err := NormalizeMacAddr(macAddr)
	if err != nil {
		return ClaimKey{}, err
	}

	switch variant {
	case VariantUserAuthenticated:
		if callerID == "" {
			return ClaimKey{}, rmerror.NewRMError(nil, "claim requires an authenticated caller")
		}
		return ClaimKey{ClaimantID: callerID, MacAddr: normalizedMac}, nil
	case VariantDeviceAttested:
		// The claimant is the reservation table's partition key, so it is sharded by MAC: one fixed value would put every device_attested write on one partition, unbounded since this variant has no quota and reservations are never deleted. The same MAC always derives the same claimant, keeping one identity per device. A future variant without a caller must shard the same way.
		return ClaimKey{ClaimantID: deviceAttestedClaimantSentinel + "#" + normalizedMac, MacAddr: normalizedMac}, nil
	default:
		return ClaimKey{}, ErrUnknownVariant
	}
}

// Quota returns the per-caller reservation limit for the variant and whether a limit applies at all.
//
// device_attested has no user quota and could not have one, since its claim key carries no caller to count against. The secrets service is the abuse control instead, bounding issuance to devices actually manufactured (Req 6.5, 14.4).
func Quota(ctx context.Context, variant Variant) (int, bool) {
	if variant != VariantUserAuthenticated {
		return 0, false
	}
	// Cached, like LoadActiveClaimVariant's read on the same hot path. A missing, unreadable or non-positive value falls back to the built-in default: the quota is an abuse control, so it must never fail to "no limit".
	claimingConfig, err := ca_bootstrap.LoadClaimingConfig(ctx, ca_bootstrap.ParamConfig, true)
	if err == nil && claimingConfig.MaxNodesPerClaimant > 0 {
		return claimingConfig.MaxNodesPerClaimant, true
	}
	return DefaultMaxNodesPerClaimant, true
}
