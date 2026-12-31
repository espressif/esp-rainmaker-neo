// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package cryptopolicy is the one place that says which public keys rmng accepts on a certificate.
package cryptopolicy

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"fmt"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
)

// AWS IoT Core refuses an RSA client-certificate key below 2048 bits.
const minRSABits = 2048

// CheckPublicKey accepts RSA of 2048 bits or more and ECDSA on P-256, P-384 or P-521, the set AWS IoT Core takes for a client certificate. RSA-1024 and Ed25519 return an error.
func CheckPublicKey(pub crypto.PublicKey) error {
	switch key := pub.(type) {
	case *rsa.PublicKey:
		if bits := key.N.BitLen(); bits < minRSABits {
			return rmerror.NewRMError(nil, fmt.Sprintf("RSA key is %d bits, must be at least %d", bits, minRSABits))
		}
		return nil
	case *ecdsa.PublicKey:
		switch key.Curve {
		case elliptic.P256(), elliptic.P384(), elliptic.P521():
			return nil
		}
		return rmerror.NewRMError(nil, fmt.Sprintf("EC curve %s is not allowed, must be NIST P-256, P-384 or P-521", key.Curve.Params().Name))
	default:
		return rmerror.NewRMError(nil, fmt.Sprintf("key type %T is not allowed, must be RSA or NIST-curve ECDSA", pub))
	}
}
