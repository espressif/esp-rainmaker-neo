// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/kmsutil"
	"github.com/espressif/esp-rainmaker-neo/src/claim"
	"github.com/espressif/esp-rainmaker-neo/src/claim/ca_bootstrap"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/claimant_quota_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_id_reservation_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/certissuer"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func TestClaimHandler(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Claim Handler Suite")
}

// storeClaimingConfig writes the claiming configuration to the mocked SSM, the
// way the runtime reads its mode and quota (replacing the former env vars).
// TestSetup clears the SSM parameter cache, so a store here is picked up by the
// handler's cached read.
func storeClaimingConfig(ctx context.Context, cfg ca_bootstrap.ClaimingConfig) {
	Expect(ca_bootstrap.StoreClaimingConfig(ctx, ca_bootstrap.ParamConfig, cfg)).To(BeNil())
}

// enabledConfig is the baseline "claiming on" configuration used by most specs.
func enabledConfig() ca_bootstrap.ClaimingConfig {
	return ca_bootstrap.ClaimingConfig{Mode: claim.VariantUserAuthenticated.Mode(), MaxNodesPerClaimant: claim.DefaultMaxNodesPerClaimant}
}

// A canonical RFC 4122 v4 UUID: lowercase hyphenated, version nibble 4 and
// variant nibble 8/9/a/b.
var nodeIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// makeCSR returns a PEM CSR for a fresh P-256 key, with a subject the handler
// must ignore.
func makeCSR(commonName string) (string, *ecdsa.PrivateKey) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	Expect(err).To(BeNil())
	der, err := x509.CreateCertificateRequest(crand.Reader, &x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: commonName},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}, key)
	Expect(err).To(BeNil())
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})), key
}

// csrFor returns a PEM CSR for a key the caller made, for the key types makeCSR does not cover.
func csrFor(key crypto.Signer) string {
	der, err := x509.CreateCertificateRequest(crand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "x"}}, key)
	Expect(err).To(BeNil())
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

// originalBuildIssuer restores the real issuer after a spec supplied its own.
var originalBuildIssuer = claim.BuildIssuer

// seedReservation writes a reservation the way claim-initiate would, and returns its node ID.
func seedReservation(callerID, mac string) string {
	seedCtx := rmngctx.NewRmngContext(user.NewUser(callerID))
	seedCtx.SetAllow(utils.NodeAdminReserveID, "*")
	seedCtx.SetAllow(utils.NodeAdminGetReservation, "*")
	claimKey, err := claim.VariantUserAuthenticated.NewClaimKey(mac, callerID)
	Expect(err).To(BeNil())
	nodeID, err := claim.GenerateNodeID()
	Expect(err).To(BeNil())
	Expect(node_id_reservation_db.NewNodeIDReservationsDB(seedCtx).CreateReservation(
		node_id_reservation_db.ReservationEntry{ClaimantID: claimKey.ClaimantID, MacAddr: claimKey.MacAddr, NodeID: nodeID},
	)).To(Succeed())
	return nodeID
}

var _ = Describe("Claim Initiate", func() {
	var ctx context.Context

	const (
		callerA   = "claim-caller-a"
		callerB   = "claim-caller-b"
		testMac   = "AA:BB:CC:DD:EE:FF"
		otherMac  = "11:22:33:44:55:66"
		adminUser = "claim-admin"
	)

	authProviderFor := func(userID string) string {
		if userID == adminUser {
			return ":CognitoSignIn:" + userID
		}
		return test_utils.OIDCAuthProvider(userID)
	}

	makeRequest := func(userID, body string) events.APIGatewayProxyRequest {
		return events.APIGatewayProxyRequest{
			HTTPMethod: http.MethodPost,
			Resource:   claimInitiateResource,
			Path:       "/v1/claim/initiate",
			Body:       body,
			RequestContext: events.APIGatewayProxyRequestContext{
				Identity: events.APIGatewayRequestIdentity{
					CognitoIdentityID: userID,
					// Admin-pool callers carry a CognitoSignIn provider; ordinary
					// claiming callers are federated end users, so they carry the OIDC one.
					CognitoAuthenticationProvider: authProviderFor(userID),
				},
			},
		}
	}

	macBody := func(mac string) string {
		b, err := json.Marshal(map[string]string{"mac_addr": mac})
		Expect(err).To(BeNil())
		return string(b)
	}

	nodeIDFrom := func(resp events.APIGatewayProxyResponse) string {
		var parsed map[string]any
		Expect(json.Unmarshal([]byte(resp.Body), &parsed)).To(Succeed())
		Expect(parsed).To(HaveKey("node_id"))
		return parsed["node_id"].(string)
	}

	initiateFor := func(userID, mac string) events.APIGatewayProxyResponse {
		resp, err := handleRequest(ctx, makeRequest(userID, macBody(mac)))
		Expect(err).To(BeNil())
		return resp
	}

	BeforeEach(func() {
		ctx = context.Background()
		test_utils.TestSetup()
		storeClaimingConfig(ctx, enabledConfig())
		test_utils.SetupTestNonAdminUser(ctx, callerA, "caller-a@example.com")
		test_utils.SetupTestNonAdminUser(ctx, callerB, "caller-b@example.com")
		test_utils.SetupTestAdminUser(ctx, adminUser, "admin@example.com")
	})

	Describe("reservation", func() {
		It("creates a reservation and returns 201 with only the node ID", func() {
			resp := initiateFor(callerA, testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusCreated), resp.Body)

			var parsed map[string]any
			Expect(json.Unmarshal([]byte(resp.Body), &parsed)).To(Succeed())
			Expect(nodeIDRe.MatchString(parsed["node_id"].(string))).To(BeTrue())
			// The response must not echo request fields.
			Expect(parsed).NotTo(HaveKey("mac_addr"))
		})

		It("is idempotent: a repeat returns 200 and the same node ID", func() {
			first := initiateFor(callerA, testMac)
			Expect(first.StatusCode).To(Equal(http.StatusCreated))

			second := initiateFor(callerA, testMac)
			Expect(second.StatusCode).To(Equal(http.StatusOK))
			Expect(nodeIDFrom(second)).To(Equal(nodeIDFrom(first)))
		})

		// One device, however the caller spells its address, is one
		// reservation — otherwise the same hardware burns several node IDs,
		// certificates, and quota slots.
		It("treats every spelling of one MAC as the same reservation", func() {
			canonical := nodeIDFrom(initiateFor(callerA, "AA:BB:CC:DD:EE:FF"))

			for _, form := range []string{"aa:bb:cc:dd:ee:ff", "AA-BB-CC-DD-EE-FF", "aabbccddeeff", "AABB.CCDD.EEFF"} {
				resp := initiateFor(callerA, form)
				Expect(resp.StatusCode).To(Equal(http.StatusOK), "form %q should hit the existing reservation", form)
				Expect(nodeIDFrom(resp)).To(Equal(canonical), "form %q diverged", form)
			}
		})

		It("gives distinct MACs distinct node IDs", func() {
			a := nodeIDFrom(initiateFor(callerA, testMac))
			b := nodeIDFrom(initiateFor(callerA, otherMac))
			Expect(a).NotTo(Equal(b))
		})

		It("mints a valid UUID node ID", func() {
			id := nodeIDFrom(initiateFor(callerA, testMac))
			Expect(nodeIDRe.MatchString(id)).To(BeTrue(), "bad node id %q", id)
		})
	})

	Describe("caller isolation", func() {
		// Without this, a second caller claiming the same MAC would resolve to
		// the first caller's node ID, and their later verify would replace the
		// certificate on a device already in service.
		It("gives different callers different node IDs for the same MAC", func() {
			a := initiateFor(callerA, testMac)
			Expect(a.StatusCode).To(Equal(http.StatusCreated))

			b := initiateFor(callerB, testMac)
			Expect(b.StatusCode).To(Equal(http.StatusCreated), "second caller must get its own reservation")
			Expect(nodeIDFrom(b)).NotTo(Equal(nodeIDFrom(a)))
		})

		It("does not let one caller's repeat disturb another's reservation", func() {
			a := nodeIDFrom(initiateFor(callerA, testMac))
			_ = initiateFor(callerB, testMac)

			again := initiateFor(callerA, testMac)
			Expect(again.StatusCode).To(Equal(http.StatusOK))
			Expect(nodeIDFrom(again)).To(Equal(a))
		})
	})

	Describe("quota", func() {
		It("rejects a new reservation past the limit with 403", func() {
			storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{Mode: claim.VariantUserAuthenticated.Mode(), MaxNodesPerClaimant: 3})

			for i := 0; i < 3; i++ {
				resp := initiateFor(callerA, fmt.Sprintf("AA:BB:CC:DD:EE:%02X", i))
				Expect(resp.StatusCode).To(Equal(http.StatusCreated), resp.Body)
			}

			resp := initiateFor(callerA, "AA:BB:CC:DD:EE:FF")
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			Expect(resp.Body).To(ContainSubstring("quota"))
		})

		It("still honours a repeat claim for an already-reserved device at the limit", func() {
			storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{Mode: claim.VariantUserAuthenticated.Mode(), MaxNodesPerClaimant: 2})
			first := initiateFor(callerA, "AA:BB:CC:DD:EE:00")
			Expect(first.StatusCode).To(Equal(http.StatusCreated))
			Expect(initiateFor(callerA, "AA:BB:CC:DD:EE:01").StatusCode).To(Equal(http.StatusCreated))

			repeat := initiateFor(callerA, "AA:BB:CC:DD:EE:00")
			Expect(repeat.StatusCode).To(Equal(http.StatusOK))
			Expect(nodeIDFrom(repeat)).To(Equal(nodeIDFrom(first)))
		})

		It("counts quota per caller, not globally", func() {
			storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{Mode: claim.VariantUserAuthenticated.Mode(), MaxNodesPerClaimant: 1})
			Expect(initiateFor(callerA, testMac).StatusCode).To(Equal(http.StatusCreated))
			Expect(initiateFor(callerA, otherMac).StatusCode).To(Equal(http.StatusForbidden))
			// A different caller is unaffected by A exhausting its quota.
			Expect(initiateFor(callerB, otherMac).StatusCode).To(Equal(http.StatusCreated))
		})

		Context("with a per-claimant override", func() {
			setOverride := func(claimantID string, maxNodes int) {
				adminCtx := rmngctx.NewRmngContext(user.NewUser(adminUser))
				adminCtx.SetAllow(utils.NodeAdminWriteClaimantQuota, claimantID)
				_, err := claimant_quota_db.NewClaimantQuotasDB(adminCtx).CreateClaimantQuota(claimantID, maxNodes)
				Expect(err).NotTo(HaveOccurred())
			}

			It("lets the claimant past the configured quota up to the override, and names it in the 403", func() {
				storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{Mode: claim.VariantUserAuthenticated.Mode(), MaxNodesPerClaimant: 1})
				setOverride(callerA, 3)

				for i := 0; i < 3; i++ {
					resp := initiateFor(callerA, fmt.Sprintf("AA:BB:CC:DD:EE:%02X", i))
					Expect(resp.StatusCode).To(Equal(http.StatusCreated), resp.Body)
				}

				resp := initiateFor(callerA, "AA:BB:CC:DD:EE:FF")
				Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
				Expect(resp.Body).To(ContainSubstring("max 3"))
			})

			It("holds the claimant below the configured quota when the override is lower", func() {
				setOverride(callerA, 1)
				Expect(initiateFor(callerA, testMac).StatusCode).To(Equal(http.StatusCreated))

				resp := initiateFor(callerA, otherMac)
				Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
				Expect(resp.Body).To(ContainSubstring("max 1"))
			})

			It("blocks every new claim at zero but still honours a repeat claim", func() {
				first := initiateFor(callerA, testMac)
				Expect(first.StatusCode).To(Equal(http.StatusCreated))
				setOverride(callerA, 0)

				repeat := initiateFor(callerA, testMac)
				Expect(repeat.StatusCode).To(Equal(http.StatusOK))
				Expect(nodeIDFrom(repeat)).To(Equal(nodeIDFrom(first)))

				resp := initiateFor(callerA, otherMac)
				Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
				Expect(resp.Body).To(ContainSubstring("max 0"))
			})

			It("leaves other claimants on the configured quota", func() {
				storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{Mode: claim.VariantUserAuthenticated.Mode(), MaxNodesPerClaimant: 1})
				setOverride(callerA, 0)

				Expect(initiateFor(callerB, testMac).StatusCode).To(Equal(http.StatusCreated))
				Expect(initiateFor(callerB, otherMac).StatusCode).To(Equal(http.StatusForbidden))
			})
		})
	})

	Describe("concurrency", func() {
		// Both callers asked the same question and must get the same answer:
		// the conditional create means one request loses the race, and it has
		// to return the winner's node ID rather than an error.
		It("converges on one reservation under concurrent claims", func() {
			const parallel = 8
			var wg sync.WaitGroup
			results := make([]events.APIGatewayProxyResponse, parallel)

			for i := 0; i < parallel; i++ {
				wg.Add(1)
				go func(idx int) {
					defer GinkgoRecover()
					defer wg.Done()
					resp, err := handleRequest(ctx, makeRequest(callerA, macBody(testMac)))
					Expect(err).To(BeNil())
					results[idx] = resp
				}(i)
			}
			wg.Wait()

			created := 0
			ids := map[string]bool{}
			for _, r := range results {
				Expect(r.StatusCode).To(BeElementOf(http.StatusCreated, http.StatusOK), r.Body)
				if r.StatusCode == http.StatusCreated {
					created++
				}
				ids[nodeIDFrom(r)] = true
			}
			Expect(ids).To(HaveLen(1), "all concurrent claims must agree on one node ID")
			Expect(created).To(Equal(1), "exactly one request should have created the reservation")
		})
	})

	Describe("request validation", func() {
		DescribeTable("rejects a bad body with 400",
			func(body string) {
				resp, err := handleRequest(ctx, makeRequest(callerA, body))
				Expect(err).To(BeNil())
				Expect(resp.StatusCode).To(Equal(http.StatusBadRequest), resp.Body)
			},
			Entry("missing mac_addr", "{}"),
			Entry("empty mac_addr", macBody("")),
			Entry("whitespace mac_addr", macBody("   ")),
			Entry("malformed JSON", "{not-json"),
			Entry("too short", macBody("AABBCCDDEE")),
			Entry("non-hex", macBody("GG:BB:CC:DD:EE:FF")),
		)

		It("rejects a non-POST method with 405", func() {
			req := makeRequest(callerA, macBody(testMac))
			req.HTTPMethod = http.MethodGet
			resp, err := handleRequest(ctx, req)
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusMethodNotAllowed))
		})

		It("rejects an unauthenticated caller with 401", func() {
			resp, err := handleRequest(ctx, makeRequest("", macBody(testMac)))
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
		})
	})

	Describe("deployment gating", func() {
		It("returns 404 when claiming is disabled", func() {
			storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{})
			resp, err := handleRequest(ctx, makeRequest(callerA, macBody(testMac)))
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusNotFound))
		})

		It("returns 404 for an unrecognized variant rather than guessing", func() {
			storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{Mode: "nonsense"})
			resp, err := handleRequest(ctx, makeRequest(callerA, macBody(testMac)))
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusNotFound))
		})

		It("returns 404 for a recognized but unimplemented variant set outside the admin API", func() {
			storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{Mode: "device_attested"})
			resp, err := handleRequest(ctx, makeRequest(callerA, macBody(testMac)))
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusNotFound))
		})

		// Claiming is open to any authenticated caller; an admin is not a
		// special case here, and gets a reservation like anyone else.
		It("serves an admin caller the same way", func() {
			resp := initiateFor(adminUser, testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusCreated), resp.Body)
		})
	})
})

var _ = Describe("Claim Verify", func() {
	var (
		ctx     context.Context
		kmsMock *mock.MockKMS
		kvsMock *mock.KVSClientMock
		caPEM   string
		iotMock *mock.IoTClientMock
		nodeID  string
	)

	const (
		callerA = "verify-caller-a"
		callerB = "verify-caller-b"
		testMac = "AA:BB:CC:DD:EE:FF"
		kmsKey  = "arn:aws:kms:us-east-1:111122223333:key/claiming-ca"
		caID    = "claiming-ca-1"
	)

	makeRequest := func(userID string, body map[string]interface{}) events.APIGatewayProxyRequest {
		b, err := json.Marshal(body)
		Expect(err).To(BeNil())
		return events.APIGatewayProxyRequest{
			HTTPMethod: http.MethodPost,
			Resource:   claimVerifyResource,
			Path:       "/v1/claim/verify",
			Body:       string(b),
			RequestContext: events.APIGatewayProxyRequestContext{
				Identity: events.APIGatewayRequestIdentity{
					CognitoIdentityID:             userID,
					CognitoAuthenticationProvider: test_utils.OIDCAuthProvider(userID),
				},
			},
		}
	}

	verifyFor := func(callerID, mac string, extra ...map[string]interface{}) events.APIGatewayProxyResponse {
		csr, _ := makeCSR("attacker-chosen-name")
		body := map[string]interface{}{"mac_addr": mac, "csr": csr}
		for _, e := range extra {
			for k, v := range e {
				body[k] = v
			}
		}
		resp, err := handleRequest(ctx, makeRequest(callerID, body))
		Expect(err).To(BeNil())
		return resp
	}

	// certPEMFrom returns the issued certificate PEM from a response body.
	certPEMFrom := func(resp events.APIGatewayProxyResponse) string {
		var parsed ClaimVerifyResponse
		Expect(json.Unmarshal([]byte(resp.Body), &parsed)).To(Succeed())
		Expect(parsed.Certificate).NotTo(BeEmpty(), "response carried no certificate")
		return parsed.Certificate
	}

	certFrom := func(resp events.APIGatewayProxyResponse) *x509.Certificate {
		cert, err := certissuer.ParseCertificatePEM(certPEMFrom(resp))
		Expect(err).To(BeNil())
		return cert
	}

	BeforeEach(func() {
		ctx = context.Background()
		test_utils.TestSetup()
		iotMock = awscommon.GetIoTClient().(*mock.IoTClientMock)
		kvsMock = mock.NewKVSClientMock()
		awscommon.SetKVSClient(kvsMock)

		storeClaimingConfig(ctx, enabledConfig())
		test_utils.SetupTestNonAdminUser(ctx, callerA, "a@example.com")
		test_utils.SetupTestNonAdminUser(ctx, callerB, "b@example.com")

		// Real KMS-backed issuance against an in-memory key, so the
		// certificates these specs inspect are genuinely signed.
		kmsMock = mock.NewMockKMS()
		kmsMock.AddKey(kmsKey)
		awscommon.SetKMSClient(kmsMock)
		kmsutil.ResetPublicKeyCache()

		signer, err := kmsutil.NewSigner(ctx, kmsKey)
		Expect(err).To(BeNil())
		caPEM, err = certissuer.NewSelfSignedCA("RMNG Claiming CA", certissuer.Subject{}, signer, 20*365*24*time.Hour)
		Expect(err).To(BeNil())
		issuer, err := certissuer.NewSigningIssuer(caPEM, signer)
		Expect(err).To(BeNil())
		claim.BuildIssuer = func(context.Context) (certissuer.Issuer, string, error) {
			return issuer, caID, nil
		}

		nodeID = seedReservation(callerA, testMac)
	})

	AfterEach(func() {
		claim.BuildIssuer = originalBuildIssuer
	})

	Describe("successful claim", func() {
		It("issues a certificate and binds it to the reserved node", func() {
			resp := verifyFor(callerA, testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusCreated), resp.Body)

			var parsed ClaimVerifyResponse
			Expect(json.Unmarshal([]byte(resp.Body), &parsed)).To(Succeed())
			Expect(parsed.NodeID).To(Equal(nodeID))
			Expect(parsed.CACertificate).To(Equal(caPEM))
			Expect(iotMock.VerifyThingExists(nodeID)).To(BeTrue())
		})

		// The identity property: whatever the CSR asks for, the certificate
		// names the reserved node.
		It("names the reserved node regardless of what the CSR requested", func() {
			cert := certFrom(verifyFor(callerA, testMac))
			Expect(cert.Subject.CommonName).To(Equal(nodeID))
			Expect(cert.Subject.CommonName).NotTo(Equal("attacker-chosen-name"))
		})

		It("issues a certificate that verifies against the returned chain", func() {
			cert := certFrom(verifyFor(callerA, testMac))
			caCert, err := certissuer.ParseCertificatePEM(caPEM)
			Expect(err).To(BeNil())
			pool := x509.NewCertPool()
			pool.AddCert(caCert)
			_, err = cert.Verify(x509.VerifyOptions{
				Roots:     pool,
				KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
			})
			Expect(err).To(BeNil())
		})

		DescribeTable("issues for a device key stronger than P-256, and the certificate carries that key",
			func(newKey func() crypto.Signer) {
				key := newKey()
				resp, err := handleRequest(ctx, makeRequest(callerA, map[string]interface{}{
					"mac_addr": testMac, "csr": csrFor(key),
				}))
				Expect(err).To(BeNil())
				Expect(resp.StatusCode).To(Equal(http.StatusCreated), resp.Body)

				cert := certFrom(resp)
				Expect(cert.Subject.CommonName).To(Equal(nodeID))
				Expect(cert.PublicKey).To(Equal(key.Public()))
				caCert, err := certissuer.ParseCertificatePEM(caPEM)
				Expect(err).To(BeNil())
				Expect(cert.CheckSignatureFrom(caCert)).To(Succeed())
			},
			Entry("P-384", func() crypto.Signer {
				key, err := ecdsa.GenerateKey(elliptic.P384(), crand.Reader)
				Expect(err).To(BeNil())
				return key
			}),
			Entry("P-521", func() crypto.Signer {
				key, err := ecdsa.GenerateKey(elliptic.P521(), crand.Reader)
				Expect(err).To(BeNil())
				return key
			}),
			Entry("RSA-3072", func() crypto.Signer {
				key, err := rsa.GenerateKey(crand.Reader, 3072)
				Expect(err).To(BeNil())
				return key
			}),
		)

		It("accepts a normalized form of the same MAC", func() {
			resp := verifyFor(callerA, "aa-bb-cc-dd-ee-ff")
			Expect(resp.StatusCode).To(Equal(http.StatusCreated), resp.Body)
		})

		// Provenance must reach the node's admin shadow tags, because that is
		// what the dashboard's fleet index searches — a claimed node with no
		// registered_from would be absent from the filter entirely, not merely
		// untagged.
		It("stamps provenance tags the dashboard can search on", func() {
			Expect(verifyFor(callerA, testMac).StatusCode).To(Equal(http.StatusCreated))

			shadows := awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock).Shadows[nodeID]
			Expect(shadows).NotTo(BeEmpty(), "node has no shadow")
			var found string
			for _, payload := range shadows {
				found += string(payload)
			}
			Expect(found).To(ContainSubstring("registered_from"))
			Expect(found).To(ContainSubstring("claim"))
			Expect(found).To(ContainSubstring("created_by"))
			Expect(found).To(ContainSubstring(callerA))
			// An end user must not be able to pass their node off as one
			// registered through the dashboard.
			Expect(found).NotTo(ContainSubstring("dashboard"))
		})

		It("records the issuing CA on the reservation", func() {
			Expect(verifyFor(callerA, testMac).StatusCode).To(Equal(http.StatusCreated))

			readCtx := rmngctx.NewRmngContext(user.NewUser(callerA))
			readCtx.SetAllow(utils.NodeAdminGetReservation, "*")
			claimKey, err := claim.VariantUserAuthenticated.NewClaimKey(testMac, callerA)
			Expect(err).To(BeNil())
			entry, err := node_id_reservation_db.NewNodeIDReservationsDB(readCtx).
				GetReservation(claimKey.ClaimantID, claimKey.MacAddr)
			Expect(err).To(BeNil())
			Expect(entry.CAID).To(Equal(caID))
		})
	})

	Describe("entitlement", func() {
		It("rejects a device the caller never claimed, with no IoT side effects", func() {
			resp := verifyFor(callerA, "11:22:33:44:55:66")
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			Expect(resp.Body).To(ContainSubstring("not claimed"))
			Expect(iotMock.Certificates).To(BeEmpty())
		})

		// Caller B has no reservation for this MAC, so B must not be able to
		// obtain a certificate for A's node.
		It("rejects another caller's device with 403", func() {
			resp := verifyFor(callerB, testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			Expect(iotMock.VerifyThingExists(nodeID)).To(BeFalse())
		})

		It("rejects an unauthenticated caller with 401", func() {
			resp := verifyFor("", testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
		})
	})

	Describe("re-claim", func() {
		It("replaces the certificate without duplicating the node", func() {
			first := verifyFor(callerA, testMac)
			Expect(first.StatusCode).To(Equal(http.StatusCreated), first.Body)
			firstCert := certPEMFrom(first)

			second := verifyFor(callerA, testMac)
			Expect(second.StatusCode).To(Equal(http.StatusCreated), second.Body)
			secondCert := certPEMFrom(second)
			Expect(secondCert).NotTo(Equal(firstCert))

			thing, exists := iotMock.GetThingDirect(nodeID)
			Expect(exists).To(BeTrue())
			Expect(thing.CertificateIds).To(HaveLen(1), "exactly one certificate should remain attached")
			Expect(iotMock.VerifyCertificateActive(secondCert)).To(BeTrue())
			Expect(iotMock.VerifyCertificateActive(firstCert)).To(BeFalse())
		})

		// A deactivated certificate keeps its identity claimed in the account;
		// a deleted one could be registered again by anyone.
		It("deactivates the previous certificate rather than deleting it", func() {
			first := verifyFor(callerA, testMac)
			Expect(first.StatusCode).To(Equal(http.StatusCreated))
			firstCert := certPEMFrom(first)
			Expect(verifyFor(callerA, testMac).StatusCode).To(Equal(http.StatusCreated))

			Expect(iotMock.Certificates).To(HaveLen(2), "the replaced certificate should still be registered")
			Expect(iotMock.VerifyCertificateActive(firstCert)).To(BeFalse())
		})

		It("keeps returning the same node ID across re-claims", func() {
			a := verifyFor(callerA, testMac)
			b := verifyFor(callerA, testMac)
			var pa, pb ClaimVerifyResponse
			Expect(json.Unmarshal([]byte(a.Body), &pa)).To(Succeed())
			Expect(json.Unmarshal([]byte(b.Body), &pb)).To(Succeed())
			Expect(pb.NodeID).To(Equal(pa.NodeID))
			Expect(pb.NodeID).To(Equal(nodeID))
		})
	})

	// The device video role may connect to rmng-v1-{node_id} but not create it,
	// so a camera onboarded by claiming depends on verify creating the channel.
	Describe("kvs capability", func() {
		kvsCaps := map[string]interface{}{"capabilities": []string{"kvs"}}
		channelFor := func(id string) string { return "rmng-v1-" + id }

		attachedPolicies := func() []string {
			var all []string
			for _, p := range iotMock.AttachedPolicies {
				all = append(all, p...)
			}
			return all
		}

		It("creates the node's signaling channel and attaches the video policy", func() {
			resp := verifyFor(callerA, testMac, kvsCaps)
			Expect(resp.StatusCode).To(Equal(http.StatusCreated), resp.Body)

			channel, exists := kvsMock.GetChannelDirect(channelFor(nodeID))
			Expect(exists).To(BeTrue(), "claiming with kvs must create rmng-v1-{node_id}")
			Expect(channel.ChannelName).To(Equal(channelFor(nodeID)))
			Expect(attachedPolicies()).To(ContainElement("rmng-node-video-policy"))
		})

		It("creates no channel for a node without the kvs capability", func() {
			resp := verifyFor(callerA, testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusCreated), resp.Body)
			Expect(kvsMock.Channels).To(BeEmpty())
		})

		It("succeeds on re-claim when the channel already exists", func() {
			Expect(verifyFor(callerA, testMac, kvsCaps).StatusCode).To(Equal(http.StatusCreated))
			resp := verifyFor(callerA, testMac, kvsCaps)
			Expect(resp.StatusCode).To(Equal(http.StatusCreated), resp.Body)
			Expect(kvsMock.Channels).To(HaveLen(1))
		})

		// A kvs claim that cannot get its channel fails before the bind, so no
		// certificate is left attached to a camera that could never stream.
		It("returns 500 and binds nothing when the channel cannot be created", func() {
			kvsMock.ForceCreateError = true
			resp := verifyFor(callerA, testMac, kvsCaps)
			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(resp.Body).NotTo(ContainSubstring("BEGIN CERTIFICATE"))
			Expect(iotMock.Certificates).To(BeEmpty())
			Expect(iotMock.VerifyThingExists(nodeID)).To(BeFalse())
		})
	})

	// policiesOn returns the IoT policies attached to the certificate with this PEM.
	policiesOn := func(certPEM string) []string {
		cert, _, exists := iotMock.FindCertificateByPEMDirect(certPEM)
		Expect(exists).To(BeTrue(), "certificate is not registered")
		return iotMock.GetAttachedPolicies(cert.Arn)
	}

	storedRoles := func() []string {
		readCtx := rmngctx.NewRmngContext(user.NewUser(callerA))
		readCtx.SetAllow(utils.NodeAll, nodeID)
		roles, err := node_details_db.NewNodeDetailsDB(readCtx).GetRoles(nodeID)
		Expect(err).To(BeNil())
		return roles
	}

	withCaps := func(caps []string) []map[string]interface{} {
		if caps == nil {
			return nil
		}
		return []map[string]interface{}{{"capabilities": caps}}
	}

	// A re-claim's capabilities are authoritative: the new certificate gets exactly the policies they imply, whatever the old one had.
	DescribeTable("re-claim attaches the policies of the re-claim's own capabilities to the new certificate",
		func(firstCaps, reclaimCaps, wantPolicies []string) {
			Expect(verifyFor(callerA, testMac, withCaps(firstCaps)...).StatusCode).To(Equal(http.StatusCreated))
			resp := verifyFor(callerA, testMac, withCaps(reclaimCaps)...)
			Expect(resp.StatusCode).To(Equal(http.StatusCreated), resp.Body)

			Expect(policiesOn(certPEMFrom(resp))).To(ConsistOf(wantPolicies))
			Expect(kvsMock.Channels).To(HaveLen(1), "the kvs channel is created once and never removed by a re-claim")
			Expect(storedRoles()).To(BeEmpty())
		},
		Entry("same s3 and kvs again", []string{"s3", "kvs"}, []string{"s3", "kvs"},
			[]string{"rmng-base-node-policy", "rmng-node-file-policy", "rmng-node-video-policy"}),
		Entry("s3 and kvs added", nil, []string{"s3", "kvs"},
			[]string{"rmng-base-node-policy", "rmng-node-file-policy", "rmng-node-video-policy"}),
		Entry("s3 and kvs left out", []string{"s3", "kvs"}, nil,
			[]string{"rmng-base-node-policy"}),
	)

	It("drops the bridge policy when a bridge is re-claimed without the bridge capability", func() {
		first := verifyFor(callerA, testMac, withCaps([]string{"bridge"})...)
		Expect(first.StatusCode).To(Equal(http.StatusCreated), first.Body)
		Expect(policiesOn(certPEMFrom(first))).To(ContainElement("rmng-bridge-policy"))

		resp := verifyFor(callerA, testMac)
		Expect(resp.StatusCode).To(Equal(http.StatusCreated), resp.Body)

		Expect(policiesOn(certPEMFrom(resp))).To(ConsistOf("rmng-base-node-policy"))
		Expect(storedRoles()).To(BeEmpty())
	})

	It("takes services and roles under their own names, and stores the roles", func() {
		resp := verifyFor(callerA, testMac, map[string]interface{}{"services": []string{"s3"}, "roles": []string{"controller"}})
		Expect(resp.StatusCode).To(Equal(http.StatusCreated), resp.Body)
		Expect(policiesOn(certPEMFrom(resp))).To(ContainElements("rmng-base-node-policy", "rmng-node-file-policy"))
		Expect(storedRoles()).To(Equal([]string{"controller"}))
	})

	Describe("bridge capability without the bridge stack", func() {
		It("returns 400 and no certificate", func() {
			iotMock.MissingPolicies = map[string]bool{"rmng-bridge-policy": true}
			resp := verifyFor(callerA, testMac, map[string]interface{}{"capabilities": []string{"bridge"}})
			Expect(resp.StatusCode).To(Equal(http.StatusBadRequest), resp.Body)
			Expect(resp.Body).To(ContainSubstring(`role \"bridge\" is not available on this deployment`))
			Expect(resp.Body).NotTo(ContainSubstring("BEGIN CERTIFICATE"))
		})

		It("returns 400 on a re-claim and leaves the node on its old certificate", func() {
			first := verifyFor(callerA, testMac)
			Expect(first.StatusCode).To(Equal(http.StatusCreated), first.Body)
			firstCert := certPEMFrom(first)

			iotMock.MissingPolicies = map[string]bool{"rmng-bridge-policy": true}
			resp := verifyFor(callerA, testMac, map[string]interface{}{"capabilities": []string{"bridge"}})
			Expect(resp.StatusCode).To(Equal(http.StatusBadRequest), resp.Body)
			Expect(resp.Body).NotTo(ContainSubstring("BEGIN CERTIFICATE"))

			Expect(iotMock.VerifyCertificateActive(firstCert)).To(BeTrue(), "a failed re-claim must not lock the device out")
			Expect(iotMock.VerifyThingHasCertificate(nodeID, firstCert)).To(BeTrue())
			Expect(storedRoles()).To(BeEmpty())
		})
	})

	Describe("CSR validation", func() {
		DescribeTable("rejects an unusable CSR with 400",
			func(csr string) {
				resp, err := handleRequest(ctx, makeRequest(callerA, map[string]interface{}{
					"mac_addr": testMac, "csr": csr,
				}))
				Expect(err).To(BeNil())
				Expect(resp.StatusCode).To(Equal(http.StatusBadRequest), resp.Body)
			},
			Entry("not a PEM", "-----BEGIN NONSENSE-----\nxx\n-----END NONSENSE-----"),
			Entry("a certificate rather than a request", func() string {
				csr, _ := makeCSR("x")
				return "-----BEGIN CERTIFICATE-----" + csr[29:]
			}()),
		)

		It("rejects a CSR whose signature does not verify", func() {
			csr, _ := makeCSR("x")
			block, _ := pem.Decode([]byte(csr))
			// Corrupt the trailing signature bytes.
			block.Bytes[len(block.Bytes)-1] ^= 0xFF
			tampered := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: block.Bytes}))

			resp, err := handleRequest(ctx, makeRequest(callerA, map[string]interface{}{
				"mac_addr": testMac, "csr": tampered,
			}))
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
		})

		DescribeTable("rejects a CSR whose key the crypto policy refuses",
			func(newKey func() crypto.Signer) {
				resp, err := handleRequest(ctx, makeRequest(callerA, map[string]interface{}{
					"mac_addr": testMac, "csr": csrFor(newKey()),
				}))
				Expect(err).To(BeNil())
				Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
				Expect(iotMock.VerifyThingExists(nodeID)).To(BeFalse(), "no node is registered for a refused key")
			},
			Entry("P-224", func() crypto.Signer {
				key, err := ecdsa.GenerateKey(elliptic.P224(), crand.Reader)
				Expect(err).To(BeNil())
				return key
			}),
			Entry("RSA-1024", func() crypto.Signer {
				key, err := rsa.GenerateKey(crand.Reader, 1024)
				Expect(err).To(BeNil())
				return key
			}),
			Entry("Ed25519", func() crypto.Signer {
				_, key, err := ed25519.GenerateKey(crand.Reader)
				Expect(err).To(BeNil())
				return key
			}),
		)

		It("rejects an oversized CSR before parsing it", func() {
			oversized := "-----BEGIN CERTIFICATE REQUEST-----\n"
			for len(oversized) <= maxCSRPEMBytes {
				oversized += "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n"
			}
			resp, err := handleRequest(ctx, makeRequest(callerA, map[string]interface{}{
				"mac_addr": testMac, "csr": oversized,
			}))
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
		})

		DescribeTable("rejects a bad request body with 400",
			func(body map[string]interface{}) {
				resp, err := handleRequest(ctx, makeRequest(callerA, body))
				Expect(err).To(BeNil())
				Expect(resp.StatusCode).To(Equal(http.StatusBadRequest), resp.Body)
			},
			Entry("missing csr", map[string]interface{}{"mac_addr": testMac}),
			Entry("missing mac_addr", map[string]interface{}{"csr": "-----BEGIN CERTIFICATE REQUEST-----"}),
			Entry("malformed mac", map[string]interface{}{"mac_addr": "zz", "csr": "-----BEGIN CERTIFICATE REQUEST-----"}),
		)
	})

	Describe("failure handling", func() {
		// A signing failure must not leave a Thing behind or return anything
		// the caller could mistake for a credential.
		It("returns 500 and no certificate when signing fails", func() {
			kmsMock.SignError = rmerror.NewRMError(nil, "kms unavailable")
			resp := verifyFor(callerA, testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(resp.Body).NotTo(ContainSubstring("BEGIN CERTIFICATE"))
			Expect(iotMock.Certificates).To(BeEmpty())
		})

		It("returns 500 when the issuer cannot be built", func() {
			claim.BuildIssuer = func(context.Context) (certissuer.Issuer, string, error) {
				return nil, "", rmerror.NewRMError(nil, "no CA configured")
			}
			resp := verifyFor(callerA, testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
			Expect(iotMock.Certificates).To(BeEmpty())
		})
	})

	Describe("deployment gating", func() {
		It("returns 404 when claiming is disabled", func() {
			storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{})
			resp := verifyFor(callerA, testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusNotFound))
		})

		It("returns 404 for a recognized but unimplemented variant set outside the admin API", func() {
			storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{Mode: "device_attested"})
			resp := verifyFor(callerA, testMac)
			Expect(resp.StatusCode).To(Equal(http.StatusNotFound))
			Expect(iotMock.Certificates).To(BeEmpty())
		})

		It("rejects a non-POST method with 405", func() {
			csr, _ := makeCSR("x")
			req := makeRequest(callerA, map[string]interface{}{"mac_addr": testMac, "csr": csr})
			req.HTTPMethod = http.MethodGet
			resp, err := handleRequest(ctx, req)
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusMethodNotAllowed))
		})
	})
})

// A device onboarded by assisted claiming must be able to come up as a controller: the claim request carries capabilities straight through to the shared registration path, so the certificate gets rmng-controller-policy and the node_details row records what core attached it for. Re-claim after a factory erase is the ordinary path here, not a rare correction, so it has to hold there too.
var _ = Describe("Claim Verify - capabilities", func() {
	const (
		caller  = "capability-caller"
		testMac = "AA:BB:CC:DD:EE:01"
		kmsKey  = "arn:aws:kms:us-east-1:111122223333:key/claiming-ca"
		caID    = "claiming-ca-1"
	)

	var (
		ctx     context.Context
		iotMock *mock.IoTClientMock
		nodeID  string
	)

	claimWith := func(capabilities []string) events.APIGatewayProxyResponse {
		csr, _ := makeCSR("ignored-subject")
		body := map[string]interface{}{"mac_addr": testMac, "csr": csr}
		if capabilities != nil {
			body["capabilities"] = capabilities
		}
		b, err := json.Marshal(body)
		Expect(err).To(BeNil())
		resp, err := handleRequest(ctx, events.APIGatewayProxyRequest{
			HTTPMethod: http.MethodPost,
			Resource:   claimVerifyResource,
			Path:       "/v1/claim/verify",
			Body:       string(b),
			RequestContext: events.APIGatewayProxyRequestContext{
				Identity: events.APIGatewayRequestIdentity{
					CognitoIdentityID:             caller,
					CognitoAuthenticationProvider: test_utils.OIDCAuthProvider(caller),
				},
			},
		})
		Expect(err).To(BeNil())
		return resp
	}

	attachedPolicies := func(resp events.APIGatewayProxyResponse) []string {
		var parsed ClaimVerifyResponse
		Expect(json.Unmarshal([]byte(resp.Body), &parsed)).To(Succeed())
		cert, _, found := iotMock.FindCertificateByPEMDirect(parsed.Certificate)
		Expect(found).To(BeTrue(), "issued certificate was never registered with IoT")
		return iotMock.GetAttachedPolicies(cert.Arn)
	}

	storedRoles := func() []string {
		readCtx := rmngctx.NewRmngContext(user.NewUser("reader"))
		readCtx.SetAllow(utils.NodeGet, "*")
		roles, err := node_details_db.NewNodeDetailsDB(readCtx).GetRoles(nodeID)
		Expect(err).To(BeNil())
		return roles
	}

	BeforeEach(func() {
		ctx = context.Background()
		test_utils.TestSetup()
		iotMock = awscommon.GetIoTClient().(*mock.IoTClientMock)

		storeClaimingConfig(ctx, enabledConfig())
		test_utils.SetupTestNonAdminUser(ctx, caller, "capability@example.com")

		kmsMock := mock.NewMockKMS()
		kmsMock.AddKey(kmsKey)
		awscommon.SetKMSClient(kmsMock)
		kmsutil.ResetPublicKeyCache()

		signer, err := kmsutil.NewSigner(ctx, kmsKey)
		Expect(err).To(BeNil())
		caPEM, err := certissuer.NewSelfSignedCA("RMNG Claiming CA", certissuer.Subject{}, signer, 20*365*24*time.Hour)
		Expect(err).To(BeNil())
		issuer, err := certissuer.NewSigningIssuer(caPEM, signer)
		Expect(err).To(BeNil())
		claim.BuildIssuer = func(context.Context) (certissuer.Issuer, string, error) {
			return issuer, caID, nil
		}

		nodeID = seedReservation(caller, testMac)
	})

	It("registers a claimed controller with its policy and recorded role", func() {
		resp := claimWith([]string{"controller"})
		Expect(resp.StatusCode).To(Equal(http.StatusCreated))

		Expect(attachedPolicies(resp)).To(ContainElement("rmng-controller-policy"))
		Expect(storedRoles()).To(ConsistOf("controller"))
	})

	It("keeps the controller role across a re-claim", func() {
		Expect(claimWith([]string{"controller"}).StatusCode).To(Equal(http.StatusCreated))

		// A factory erase sends the device back through claim with a fresh CSR; the replacement cert must come back with the same policy and the row must still say controller.
		resp := claimWith([]string{"controller"})
		Expect(resp.StatusCode).To(Equal(http.StatusCreated))

		Expect(attachedPolicies(resp)).To(ContainElement("rmng-controller-policy"))
		Expect(storedRoles()).To(ConsistOf("controller"))
	})

	It("does not make a plain claimed node a controller", func() {
		resp := claimWith(nil)
		Expect(resp.StatusCode).To(Equal(http.StatusCreated))

		Expect(attachedPolicies(resp)).ToNot(ContainElement("rmng-controller-policy"))
		Expect(storedRoles()).To(BeEmpty())
	})
})
