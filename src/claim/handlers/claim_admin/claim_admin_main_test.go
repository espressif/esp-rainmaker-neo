// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"

	"github.com/aws/aws-lambda-go/events"
	ssm_types "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/kmsutil"
	"github.com/espressif/esp-rainmaker-neo/src/awsutils/ssmutil"
	"github.com/espressif/esp-rainmaker-neo/src/claim"
	"github.com/espressif/esp-rainmaker-neo/src/claim/ca_bootstrap"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/claimant_quota_db"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
)

func TestClaimAdmin(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Claim Admin API Suite")
}

const (
	adminID = "admin-user-id"
	dummyID = "dummy-user-id"
	keyARN  = "arn:aws:kms:us-east-1:111122223333:key/claiming-ca"
	// userDetailsTable is the table user_details_db reads, which it does not export.
	userDetailsTable = "espuser-user-details"
)

var _ = Describe("Claim admin API", func() {
	var (
		ctx     context.Context
		kmsMock *mock.MockKMS
	)

	// An admin signs in through the admin pool; anyone else resolves through the end-user (OIDC) path, the only caller an admin endpoint can refuse as non-admin.
	request := func(user, resource, method, body string) events.APIGatewayProxyRequest {
		authProvider := test_utils.OIDCAuthProvider(user)
		if user == adminID {
			authProvider = ":CognitoSignIn:" + user
		}
		return events.APIGatewayProxyRequest{
			Resource:   resource,
			HTTPMethod: method,
			Body:       body,
			RequestContext: events.APIGatewayProxyRequestContext{
				Identity: events.APIGatewayRequestIdentity{
					CognitoIdentityID:             user,
					CognitoAuthenticationProvider: authProvider,
				},
			},
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		test_utils.TestSetup()
		_, _ = test_utils.SetupTestAdminUser(ctx, adminID, "admin@example.com")
		_, _ = test_utils.SetupTestNonAdminUser(ctx, dummyID, "dummy@example.com")

		kmsMock = mock.NewMockKMS()
		kmsMock.AddKey(keyARN)
		awscommon.SetKMSClient(kmsMock)
		kmsutil.ResetPublicKeyCache()

		Expect(ssmutil.StoreParameterWithType(ctx, ca_bootstrap.ParamKeyArn, keyARN, ssm_types.ParameterTypeString)).To(BeNil())
	})

	It("refuses a non-admin caller", func() {
		resp, err := handleRequest(ctx, request(dummyID, configResource, http.MethodPut, `{}`))
		Expect(err).To(BeNil())
		Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
	})

	It("answers 401 to a caller it cannot resolve", func() {
		resp, err := handleRequest(ctx, events.APIGatewayProxyRequest{Resource: configResource, HTTPMethod: http.MethodGet})
		Expect(err).To(BeNil())
		Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
	})

	It("stores and returns the certificate configuration", func() {
		body := `{"subject":{"country":"IN","organization":"Acme IoT"},"ca_validity_years":30,"leaf_validity_years":10}`
		put, err := handleRequest(ctx, request(adminID, configResource, http.MethodPut, body))
		Expect(err).To(BeNil())
		Expect(put.StatusCode).To(Equal(http.StatusOK))

		get, err := handleRequest(ctx, request(adminID, configResource, http.MethodGet, ""))
		Expect(err).To(BeNil())
		Expect(get.StatusCode).To(Equal(http.StatusOK))
		Expect(get.Body).To(ContainSubstring("Acme IoT"))
	})

	It("rejects an invalid configuration", func() {
		resp, err := handleRequest(ctx, request(adminID, configResource, http.MethodPut, `{"subject":{"country":"IND"}}`))
		Expect(err).To(BeNil())
		Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
	})

	It("stores and returns an implemented mode and quota", func() {
		body := `{"mode":"user_authenticated","max_nodes_per_claimant":5}`
		put, err := handleRequest(ctx, request(adminID, configResource, http.MethodPut, body))
		Expect(err).To(BeNil())
		Expect(put.StatusCode).To(Equal(http.StatusOK))

		get, err := handleRequest(ctx, request(adminID, configResource, http.MethodGet, ""))
		Expect(err).To(BeNil())
		Expect(get.StatusCode).To(Equal(http.StatusOK))
		Expect(get.Body).To(ContainSubstring("user_authenticated"))
	})

	It("rejects a recognized but unimplemented mode", func() {
		resp, err := handleRequest(ctx, request(adminID, configResource, http.MethodPut, `{"mode":"device_attested"}`))
		Expect(err).To(BeNil())
		Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
	})

	It("rejects an unknown mode", func() {
		resp, err := handleRequest(ctx, request(adminID, configResource, http.MethodPut, `{"mode":"bogus"}`))
		Expect(err).To(BeNil())
		Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
	})

	DescribeTable("stores max_nodes_per_claimant as sent, or the default when omitted",
		func(body string, wantMaxNodes int) {
			put, err := handleRequest(ctx, request(adminID, configResource, http.MethodPut, body))
			Expect(err).To(BeNil())
			Expect(put.StatusCode).To(Equal(http.StatusOK))

			stored, err := ca_bootstrap.LoadClaimingConfig(ctx, ca_bootstrap.ParamConfig, false)
			Expect(err).To(BeNil())
			Expect(stored.MaxNodesPerClaimant).To(Equal(wantMaxNodes))
		},
		Entry("omitted", `{"mode":"user_authenticated"}`, claim.DefaultMaxNodesPerClaimant),
		Entry("zero, which blocks new claims", `{"mode":"user_authenticated","max_nodes_per_claimant":0}`, 0),
		Entry("at the limit", `{"mode":"user_authenticated","max_nodes_per_claimant":10000}`, 10000),
	)

	DescribeTable("rejects a quota outside 0 to 10000",
		func(body string) {
			resp, err := handleRequest(ctx, request(adminID, configResource, http.MethodPut, body))
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
		},
		Entry("negative", `{"max_nodes_per_claimant":-1}`),
		Entry("above the limit", `{"max_nodes_per_claimant":10001}`),
	)

	It("answers 405 to POST on the configuration", func() {
		resp, err := handleRequest(ctx, request(adminID, configResource, http.MethodPost, `{}`))
		Expect(err).To(BeNil())
		Expect(resp.StatusCode).To(Equal(http.StatusMethodNotAllowed))
	})

	It("mints the CA once and rotates only on force", func() {
		_, _ = handleRequest(ctx, request(adminID, configResource, http.MethodPut, `{"subject":{"organization":"Acme IoT"}}`))

		first, err := handleRequest(ctx, request(adminID, caResource, http.MethodPost, ""))
		Expect(err).To(BeNil())
		Expect(first.StatusCode).To(Equal(http.StatusCreated))

		repeat, err := handleRequest(ctx, request(adminID, caResource, http.MethodPost, ""))
		Expect(err).To(BeNil())
		Expect(repeat.StatusCode).To(Equal(http.StatusOK))

		forced, err := handleRequest(ctx, request(adminID, caResource, http.MethodPost, `{"force":true}`))
		Expect(err).To(BeNil())
		Expect(forced.StatusCode).To(Equal(http.StatusCreated))
	})

	It("answers 409 when the published CA predates the current key", func() {
		first, err := handleRequest(ctx, request(adminID, caResource, http.MethodPost, ""))
		Expect(err).To(BeNil())
		Expect(first.StatusCode).To(Equal(http.StatusCreated))

		const reinstalledKeyARN = "arn:aws:kms:us-east-1:111122223333:key/claiming-ca-reinstalled"
		kmsMock.AddKey(reinstalledKeyARN)
		Expect(ssmutil.StoreParameterWithType(ctx, ca_bootstrap.ParamKeyArn, reinstalledKeyARN, ssm_types.ParameterTypeString)).To(BeNil())

		stale, err := handleRequest(ctx, request(adminID, caResource, http.MethodPost, ""))
		Expect(err).To(BeNil())
		Expect(stale.StatusCode).To(Equal(http.StatusConflict))
		Expect(stale.Body).To(ContainSubstring("force"))

		forced, err := handleRequest(ctx, request(adminID, caResource, http.MethodPost, `{"force":true}`))
		Expect(err).To(BeNil())
		Expect(forced.StatusCode).To(Equal(http.StatusCreated))
	})

	It("reports whether the published CA matches the signing key", func() {
		type caStatus struct {
			Minted     bool `json:"ca_minted"`
			MatchesKey bool `json:"ca_matches_key"`
		}
		readCAStatus := func() caStatus {
			get, err := handleRequest(ctx, request(adminID, configResource, http.MethodGet, ""))
			Expect(err).To(BeNil())
			Expect(get.StatusCode).To(Equal(http.StatusOK))
			var status caStatus
			Expect(json.Unmarshal([]byte(get.Body), &status)).To(Succeed())
			return status
		}
		Expect(readCAStatus()).To(Equal(caStatus{Minted: false, MatchesKey: false}))

		_, _ = handleRequest(ctx, request(adminID, caResource, http.MethodPost, ""))
		Expect(readCAStatus()).To(Equal(caStatus{Minted: true, MatchesKey: true}))

		const reinstalledKeyARN = "arn:aws:kms:us-east-1:111122223333:key/claiming-ca-reinstalled"
		kmsMock.AddKey(reinstalledKeyARN)
		Expect(ssmutil.StoreParameterWithType(ctx, ca_bootstrap.ParamKeyArn, reinstalledKeyARN, ssm_types.ParameterTypeString)).To(BeNil())
		Expect(readCAStatus()).To(Equal(caStatus{Minted: true, MatchesKey: false}))

		_, _ = handleRequest(ctx, request(adminID, caResource, http.MethodPost, `{"force":true}`))
		Expect(readCAStatus()).To(Equal(caStatus{Minted: true, MatchesKey: true}))
	})

	It("answers 500 rather than a mismatch when the signing key cannot be checked", func() {
		_, _ = handleRequest(ctx, request(adminID, caResource, http.MethodPost, ""))
		Expect(ssmutil.StoreParameterWithType(ctx, ca_bootstrap.ParamKeyArn, "arn:aws:kms:us-east-1:111122223333:key/does-not-exist", ssm_types.ParameterTypeString)).To(BeNil())

		get, err := handleRequest(ctx, request(adminID, configResource, http.MethodGet, ""))
		Expect(err).To(BeNil())
		Expect(get.StatusCode).To(Equal(http.StatusInternalServerError))
	})

	It("reports 404 for the CA before mint and returns it after", func() {
		before, err := handleRequest(ctx, request(adminID, caResource, http.MethodGet, ""))
		Expect(err).To(BeNil())
		Expect(before.StatusCode).To(Equal(http.StatusNotFound))

		_, _ = handleRequest(ctx, request(adminID, caResource, http.MethodPost, ""))

		after, err := handleRequest(ctx, request(adminID, caResource, http.MethodGet, ""))
		Expect(err).To(BeNil())
		Expect(after.StatusCode).To(Equal(http.StatusOK))
		Expect(after.Body).To(ContainSubstring("BEGIN CERTIFICATE"))
	})

	It("rejects a malformed mint body without minting", func() {
		resp, err := handleRequest(ctx, request(adminID, caResource, http.MethodPost, `{"force":`))
		Expect(err).To(BeNil())
		Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))

		get, err := handleRequest(ctx, request(adminID, caResource, http.MethodGet, ""))
		Expect(err).To(BeNil())
		Expect(get.StatusCode).To(Equal(http.StatusNotFound))
	})

	It("honours force in a base64-encoded mint body", func() {
		first, err := handleRequest(ctx, request(adminID, caResource, http.MethodPost, ""))
		Expect(err).To(BeNil())
		Expect(first.StatusCode).To(Equal(http.StatusCreated))

		encoded := request(adminID, caResource, http.MethodPost, base64.StdEncoding.EncodeToString([]byte(`{"force":true}`)))
		encoded.IsBase64Encoded = true
		forced, err := handleRequest(ctx, encoded)
		Expect(err).To(BeNil())
		Expect(forced.StatusCode).To(Equal(http.StatusCreated))
	})

	Describe("quota overrides", func() {
		const otherID = "other-user-id"

		overrides := func(caller, method, body string, query map[string]string) events.APIGatewayProxyResponse {
			req := request(caller, quotaOverridesResource, method, body)
			req.QueryStringParameters = query
			resp, err := handleRequest(ctx, req)
			Expect(err).To(BeNil())
			return resp
		}
		override := func(caller, userID, method, body string) events.APIGatewayProxyResponse {
			req := request(caller, quotaOverrideResource, method, body)
			req.PathParameters = map[string]string{"userId": userID}
			resp, err := handleRequest(ctx, req)
			Expect(err).To(BeNil())
			return resp
		}
		createFor := func(userID string, maxNodes int) {
			body := fmt.Sprintf(`{"user_id":%q,"max_nodes":%d}`, userID, maxNodes)
			Expect(overrides(adminID, http.MethodPost, body, nil).StatusCode).To(Equal(http.StatusCreated))
		}
		// operationsOf runs call and returns the DynamoDB operations it made on each table.
		operationsOf := func(call func()) map[string][]string {
			db := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
			db.ProfileReset()
			call()
			operations := map[string][]string{}
			for table, access := range db.ProfileGet().Accesses {
				for _, operation := range access.Operations {
					operations[table] = append(operations[table], operation.Name)
				}
			}
			return operations
		}

		BeforeEach(func() {
			_, _ = test_utils.SetupTestUserWithPhone(ctx, otherID, "", "+919876543210")
		})

		DescribeTable("creates an override with one user lookup and one conditional write",
			func(body string, userLookup string) {
				var created events.APIGatewayProxyResponse
				operations := operationsOf(func() { created = overrides(adminID, http.MethodPost, body, nil) })
				Expect(created.StatusCode).To(Equal(http.StatusCreated))
				Expect(operations).To(Equal(map[string][]string{
					userDetailsTable:                      {userLookup},
					claimant_quota_db.ClaimantQuotasTable: {"PutItem"},
				}))
			},
			Entry("by user_id", `{"user_id":"dummy-user-id","max_nodes":5}`, "GetItem"),
			Entry("by user_name", `{"user_name":"dummy@example.com","max_nodes":5}`, "Query"),
		)

		It("updates an override with one conditional write and no read", func() {
			createFor(dummyID, 5)
			var updated events.APIGatewayProxyResponse
			operations := operationsOf(func() { updated = override(adminID, dummyID, http.MethodPatch, `{"max_nodes":6}`) })
			Expect(updated.StatusCode).To(Equal(http.StatusOK))
			Expect(operations).To(Equal(map[string][]string{claimant_quota_db.ClaimantQuotasTable: {"UpdateItem"}}))
		})

		// The mock does not profile BatchGetItem, so user names arriving with no user-details read show they came from the batch, not a read per row.
		DescribeTable("lists overrides with one scan and no read per row",
			func(overrideCount int) {
				for i := range overrideCount {
					userID := fmt.Sprintf("listed-user-%d", i)
					_, _ = test_utils.SetupTestUser(ctx, userID, fmt.Sprintf("listed-%d@example.com", i))
					createFor(userID, i)
				}
				var listed events.APIGatewayProxyResponse
				operations := operationsOf(func() {
					listed = overrides(adminID, http.MethodGet, "", map[string]string{"page_size": "1000"})
				})
				Expect(listed.StatusCode).To(Equal(http.StatusOK))
				var body struct {
					Overrides []struct {
						UserName string `json:"user_name"`
					} `json:"overrides"`
				}
				Expect(json.Unmarshal([]byte(listed.Body), &body)).To(Succeed())
				Expect(body.Overrides).To(HaveLen(overrideCount))
				for _, listedOverride := range body.Overrides {
					Expect(listedOverride.UserName).NotTo(BeEmpty())
				}
				Expect(operations).To(Equal(map[string][]string{claimant_quota_db.ClaimantQuotasTable: {"Scan"}}))
			},
			Entry("two overrides", 2),
			Entry("fifty overrides", 50),
		)

		It("refuses a non-admin caller on every method", func() {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				Expect(overrides(dummyID, method, `{"user_id":"dummy-user-id","max_nodes":100}`, nil).StatusCode).To(Equal(http.StatusForbidden))
			}
			for _, method := range []string{http.MethodGet, http.MethodPatch, http.MethodDelete} {
				Expect(override(dummyID, dummyID, method, `{"max_nodes":100}`).StatusCode).To(Equal(http.StatusForbidden))
			}
		})

		It("creates, reads, updates and removes a user's override", func() {
			Expect(override(adminID, dummyID, http.MethodGet, "").StatusCode).To(Equal(http.StatusNotFound))

			created := overrides(adminID, http.MethodPost, `{"user_id":"dummy-user-id","max_nodes":50}`, nil)
			Expect(created.StatusCode).To(Equal(http.StatusCreated))
			Expect(created.Body).To(MatchJSON(`{"user_id":"dummy-user-id"}`))

			get := override(adminID, dummyID, http.MethodGet, "")
			Expect(get.StatusCode).To(Equal(http.StatusOK))
			Expect(get.Body).To(ContainSubstring(`"user_name":"dummy@example.com"`))
			Expect(get.Body).To(ContainSubstring(`"max_nodes":50`))
			Expect(get.Body).To(ContainSubstring(`"updated_at":`))
			Expect(get.Body).NotTo(ContainSubstring(dummyID))

			patched := override(adminID, dummyID, http.MethodPatch, `{"max_nodes":0}`)
			Expect(patched.StatusCode).To(Equal(http.StatusOK))
			Expect(patched.Body).To(ContainSubstring(`"max_nodes":0`))
			Expect(override(adminID, dummyID, http.MethodGet, "").Body).To(ContainSubstring(`"max_nodes":0`))

			del := override(adminID, dummyID, http.MethodDelete, "")
			Expect(del.StatusCode).To(Equal(http.StatusNoContent))
			Expect(del.Body).To(BeEmpty())

			Expect(override(adminID, dummyID, http.MethodGet, "").StatusCode).To(Equal(http.StatusNotFound))
			Expect(override(adminID, dummyID, http.MethodDelete, "").StatusCode).To(Equal(http.StatusNotFound))
		})

		DescribeTable("creates an override for the user a user_name names",
			func(userName, wantUserID string) {
				body := fmt.Sprintf(`{"user_name":%q,"max_nodes":5}`, userName)
				resp := overrides(adminID, http.MethodPost, body, nil)
				Expect(resp.StatusCode).To(Equal(http.StatusCreated))
				Expect(resp.Body).To(MatchJSON(fmt.Sprintf(`{"user_id":%q}`, wantUserID)))
				Expect(override(adminID, wantUserID, http.MethodGet, "").StatusCode).To(Equal(http.StatusOK))
			},
			Entry("email", "dummy@example.com", dummyID),
			Entry("phone number", "+919876543210", otherID),
		)

		It("answers 409 for a user who already has an override, leaving it unchanged", func() {
			createFor(dummyID, 50)
			Expect(overrides(adminID, http.MethodPost, `{"user_name":"dummy@example.com","max_nodes":5}`, nil).StatusCode).To(Equal(http.StatusConflict))
			Expect(override(adminID, dummyID, http.MethodGet, "").Body).To(ContainSubstring(`"max_nodes":50`))
		})

		It("answers 404 to an update for a user without an override, without creating one", func() {
			Expect(override(adminID, dummyID, http.MethodPatch, `{"max_nodes":5}`).StatusCode).To(Equal(http.StatusNotFound))
			Expect(override(adminID, dummyID, http.MethodGet, "").StatusCode).To(Equal(http.StatusNotFound))
		})

		DescribeTable("rejects a create that does not name exactly one valid user",
			func(body string, wantStatus int) {
				Expect(overrides(adminID, http.MethodPost, body, nil).StatusCode).To(Equal(wantStatus))
				Expect(overrides(adminID, http.MethodGet, "", nil).Body).To(MatchJSON(`{"overrides":[]}`))
			},
			Entry("neither identifier", `{"max_nodes":5}`, http.StatusBadRequest),
			Entry("both identifiers", `{"user_id":"dummy-user-id","user_name":"dummy@example.com","max_nodes":5}`, http.StatusBadRequest),
			Entry("a user name that is neither an email nor a phone number", `{"user_name":"dummy","max_nodes":5}`, http.StatusBadRequest),
			Entry("an unknown user ID", `{"user_id":"no-such-user","max_nodes":5}`, http.StatusNotFound),
			Entry("an unknown user name", `{"user_name":"nobody@example.com","max_nodes":5}`, http.StatusNotFound),
		)

		DescribeTable("rejects an invalid max_nodes without storing an override",
			func(maxNodesJSON string) {
				createBody := `{"user_id":"dummy-user-id","max_nodes":` + maxNodesJSON + `}`
				Expect(overrides(adminID, http.MethodPost, createBody, nil).StatusCode).To(Equal(http.StatusBadRequest))
				Expect(override(adminID, dummyID, http.MethodGet, "").StatusCode).To(Equal(http.StatusNotFound))

				createFor(otherID, 7)
				Expect(override(adminID, otherID, http.MethodPatch, `{"max_nodes":`+maxNodesJSON+`}`).StatusCode).To(Equal(http.StatusBadRequest))
				Expect(override(adminID, otherID, http.MethodGet, "").Body).To(ContainSubstring(`"max_nodes":7`))
			},
			Entry("null", `null`),
			Entry("negative", `-1`),
			Entry("above the limit", `10001`),
			Entry("fractional", `1.5`),
			Entry("string", `"5"`),
		)

		It("rejects a body without max_nodes or that is not JSON", func() {
			Expect(overrides(adminID, http.MethodPost, `{"user_id":"dummy-user-id"}`, nil).StatusCode).To(Equal(http.StatusBadRequest))
			Expect(overrides(adminID, http.MethodPost, `{"max_nodes":`, nil).StatusCode).To(Equal(http.StatusBadRequest))
			createFor(dummyID, 7)
			Expect(override(adminID, dummyID, http.MethodPatch, `{}`).StatusCode).To(Equal(http.StatusBadRequest))
			Expect(override(adminID, dummyID, http.MethodPatch, `{"max_nodes":`).StatusCode).To(Equal(http.StatusBadRequest))
		})

		It("lists every override a page at a time, each with its user's name", func() {
			Expect(overrides(adminID, http.MethodGet, "", nil).Body).To(MatchJSON(`{"overrides":[]}`))

			createFor(dummyID, 50)
			createFor(otherID, 0)

			first := overrides(adminID, http.MethodGet, "", map[string]string{"page_size": "1"})
			Expect(first.StatusCode).To(Equal(http.StatusOK))
			var firstPage quotaOverrideListResponse
			Expect(json.Unmarshal([]byte(first.Body), &firstPage)).To(Succeed())
			Expect(firstPage.Overrides).To(HaveLen(1))
			Expect(firstPage.NextKey).NotTo(BeEmpty())

			second := overrides(adminID, http.MethodGet, "", map[string]string{"page_size": "1", "start_key": firstPage.NextKey})
			var secondPage quotaOverrideListResponse
			Expect(json.Unmarshal([]byte(second.Body), &secondPage)).To(Succeed())
			Expect(secondPage.Overrides).To(HaveLen(1))
			Expect(secondPage.NextKey).To(BeEmpty())

			Expect(append(firstPage.Overrides, secondPage.Overrides...)).To(ConsistOf(
				And(HaveField("UserID", dummyID), HaveField("UserName", "dummy@example.com"), HaveField("MaxNodes", 50)),
				And(HaveField("UserID", otherID), HaveField("UserName", "+919876543210"), HaveField("MaxNodes", 0)),
			))
		})

		It("rejects an invalid start_key", func() {
			Expect(overrides(adminID, http.MethodGet, "", map[string]string{"start_key": "not-a-key"}).StatusCode).To(Equal(http.StatusBadRequest))
		})

		It("lists and removes an override left behind by a deleted user", func() {
			_, adminCtx := test_utils.SetupTestAdminUser(ctx, adminID, "admin@example.com")
			adminCtx.SetAllow(utils.NodeAdminWriteClaimantQuota, "deleted-user")
			_, err := claimant_quota_db.NewClaimantQuotasDB(adminCtx).CreateClaimantQuota("deleted-user", 5)
			Expect(err).NotTo(HaveOccurred())

			list := overrides(adminID, http.MethodGet, "", nil)
			Expect(list.StatusCode).To(Equal(http.StatusOK))
			Expect(list.Body).To(ContainSubstring(`{"user_id":"deleted-user","user_name":"","max_nodes":5,`))
			Expect(override(adminID, "deleted-user", http.MethodDelete, "").StatusCode).To(Equal(http.StatusNoContent))
		})

		It("rejects a missing user ID", func() {
			Expect(override(adminID, "", http.MethodGet, "").StatusCode).To(Equal(http.StatusBadRequest))
		})

		It("answers 405 for an unsupported method", func() {
			Expect(overrides(adminID, http.MethodDelete, "", nil).StatusCode).To(Equal(http.StatusMethodNotAllowed))
			Expect(override(adminID, dummyID, http.MethodPut, `{"max_nodes":5}`).StatusCode).To(Equal(http.StatusMethodNotAllowed))
		})
	})
})
