// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package claim_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/kmsutil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/ssmutil"
	"github.com/espressif/esp-rainmaker-neo/src/claim"
	"github.com/espressif/esp-rainmaker-neo/src/claim/ca_bootstrap"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/certissuer"
)

var _ = Describe("Issuer", func() {
	const kmsKey = "arn:aws:kms:us-east-1:111122223333:key/claiming-ca"
	var ctx context.Context

	bootstrapCA := func() string {
		kms := mock.NewMockKMS()
		kms.AddKey(kmsKey)
		awscommon.SetKMSClient(kms)
		kmsutil.ResetPublicKeyCache()
		signer, err := kmsutil.NewSigner(ctx, kmsKey)
		Expect(err).To(BeNil())
		caPEM, err := certissuer.NewSelfSignedCA("Test Claiming CA", certissuer.Subject{}, signer, 10*365*24*time.Hour)
		Expect(err).To(BeNil())
		Expect(ssmutil.StoreParameterSecure(ctx, ca_bootstrap.ParamKeyArn, kmsKey)).To(Succeed())
		Expect(ssmutil.StoreParameterSecure(ctx, ca_bootstrap.ParamCertPem, caPEM)).To(Succeed())
		return caPEM
	}

	BeforeEach(func() {
		ctx = context.Background()
		awscommon.SetSSMClient(mock.NewMockSSM())
		claim.ResetIssuerCache()
		DeferCleanup(func() {
			claim.ResetIssuerCache()
			for _, name := range []string{ca_bootstrap.ParamKeyArn, ca_bootstrap.ParamCertPem, ca_bootstrap.ParamConfig} {
				ssmutil.ClearCachedParameter(name)
			}
			os.Unsetenv(claim.CAIDEnv)
		})
	})

	Describe("BuildIssuer", func() {
		It("issues under the bootstrapped CA and names the configured CA id", func() {
			caPEM := bootstrapCA()
			os.Setenv(claim.CAIDEnv, "claiming-ca-1")

			issuer, caID, err := claim.BuildIssuer(ctx)
			Expect(err).To(BeNil())
			Expect(caID).To(Equal("claiming-ca-1"))
			Expect(issuer.CACertPEM()).To(Equal(caPEM))

			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			Expect(err).To(BeNil())
			result, err := issuer.Issue(ctx, &key.PublicKey, certissuer.Profile{CAID: caID, CommonName: "node-1"})
			Expect(err).To(BeNil())
			Expect(result.ChainPEM).To(Equal(caPEM))
		})

		It("records the fallback CA id when none is configured", func() {
			bootstrapCA()
			_, caID, err := claim.BuildIssuer(ctx)
			Expect(err).To(BeNil())
			Expect(caID).To(Equal("claiming-ca"))
		})

		It("fails when the claiming CA was never bootstrapped, and keeps failing on a warm instance", func() {
			_, _, err := claim.BuildIssuer(ctx)
			Expect(err).NotTo(BeNil())

			bootstrapCA()
			_, _, err = claim.BuildIssuer(ctx)
			Expect(err).NotTo(BeNil(), "the load error is cached for the instance's life")

			claim.ResetIssuerCache()
			_, _, err = claim.BuildIssuer(ctx)
			Expect(err).To(BeNil(), "a new instance picks up the CA")
		})

		It("fails when the key in SSM does not match the CA certificate", func() {
			bootstrapCA()
			awscommon.GetKMSClient().(*mock.MockKMS).AddKey(kmsKey)
			kmsutil.ResetPublicKeyCache()

			_, _, err := claim.BuildIssuer(ctx)
			Expect(err).NotTo(BeNil())
		})
	})

	Describe("LeafProfileDefaults", func() {
		It("reads the operator's subject and validity", func() {
			subject := certissuer.Subject{Organization: "Example Org", Country: "US"}
			Expect(ca_bootstrap.StoreClaimingConfig(ctx, ca_bootstrap.ParamConfig, ca_bootstrap.ClaimingConfig{
				Mode: string(claim.VariantUserAuthenticated), Subject: subject, LeafValidityYears: 2})).To(Succeed())

			got, validity, err := claim.LeafProfileDefaults(ctx)
			Expect(err).To(BeNil())
			Expect(got).To(Equal(subject))
			Expect(validity).To(Equal(2 * 365 * 24 * time.Hour))
		})

		It("leaves validity to the issuer's default when none is set", func() {
			Expect(ca_bootstrap.StoreClaimingConfig(ctx, ca_bootstrap.ParamConfig, ca_bootstrap.ClaimingConfig{
				Mode: string(claim.VariantUserAuthenticated)})).To(Succeed())

			_, validity, err := claim.LeafProfileDefaults(ctx)
			Expect(err).To(BeNil())
			Expect(validity).To(BeZero())
		})
	})
})
