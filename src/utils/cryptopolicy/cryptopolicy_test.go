// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package cryptopolicy_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"math/big"
	"testing"

	"github.com/espressif/esp-rainmaker-neo/src/utils/cryptopolicy"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestCryptoPolicy(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "CryptoPolicy Suite")
}

// rsaPub builds a public key of the given modulus size without generating a real one; CheckPublicKey reads only the size.
func rsaPub(bits int) *rsa.PublicKey {
	return &rsa.PublicKey{N: new(big.Int).Lsh(big.NewInt(1), uint(bits-1)), E: 65537}
}

func ecPub(curve elliptic.Curve) *ecdsa.PublicKey {
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	return &key.PublicKey
}

func edPub() ed25519.PublicKey {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	return pub
}

var _ = Describe("CheckPublicKey", func() {
	DescribeTable("accepts the keys AWS IoT Core takes and nothing else",
		func(pub func() crypto.PublicKey, allowed bool) {
			err := cryptopolicy.CheckPublicKey(pub())
			if allowed {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(HaveOccurred())
			}
		},
		Entry("RSA-1024", func() crypto.PublicKey { return rsaPub(1024) }, false),
		Entry("RSA-2047, one bit under the limit", func() crypto.PublicKey { return rsaPub(2047) }, false),
		Entry("RSA-2048, at the limit", func() crypto.PublicKey { return rsaPub(2048) }, true),
		Entry("RSA-3072", func() crypto.PublicKey { return rsaPub(3072) }, true),
		Entry("RSA-4096", func() crypto.PublicKey { return rsaPub(4096) }, true),
		Entry("P-224", func() crypto.PublicKey { return ecPub(elliptic.P224()) }, false),
		Entry("P-256", func() crypto.PublicKey { return ecPub(elliptic.P256()) }, true),
		Entry("P-384", func() crypto.PublicKey { return ecPub(elliptic.P384()) }, true),
		Entry("P-521", func() crypto.PublicKey { return ecPub(elliptic.P521()) }, true),
		Entry("Ed25519", func() crypto.PublicKey { return edPub() }, false),
		Entry("no key", func() crypto.PublicKey { return nil }, false),
	)
})
