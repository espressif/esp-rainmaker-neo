// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/url"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/espuser/clients"
	"github.com/espressif/esp-rainmaker-neo/src/espuser/db/auth_flows_db"
	"github.com/espressif/esp-rainmaker-neo/src/espuser/session"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("OAuth token endpoint (a client named by its metadata document)", func() {
	const (
		documentURL = "https://app.example.com/oauth/client.json"
		redirectURI = "http://127.0.0.1:53127/cb"
		userID      = "user-connector"
	)
	var (
		backend *test_utils.EspUserBackend
		rmngCtx *rmngctx.RmngContext
	)

	BeforeEach(func() {
		backend = test_utils.SetupEspUserBackend(context.Background())
		rmngCtx = rmngctx.NewRmngContextWithCtx(context.Background(), nil)
		test_utils.SeedCIMDClientSettings([]string{"openid", "email", "offline_access"}, testResource)
	})

	// redeem exchanges a code /oauth2/authorize issued to the document's client for the redirect it used, as the connector does.
	redeem := func(clientID string) (int, map[string]any) {
		_, sid, err := session.NewService(rmngCtx).Establish(session.EstablishInput{UserID: userID, Provider: "up", AuthTime: time.Now().Unix()})
		Expect(err).NotTo(HaveOccurred())
		granted := []string{"openid", "offline_access"}
		flows := auth_flows_db.NewAuthFlowsDB(rmngCtx)
		Expect(flows.CreateFlow(&auth_flows_db.AuthFlow{
			FlowID: "fl_connector", ClientID: documentURL, RedirectURI: redirectURI, RequestedScope: granted,
			CodeChallenge: testChallenge(), CodeChallengeMethod: "S256", Resources: []string{testResource},
			ExpiresOn: time.Now().Add(10 * time.Minute).Unix(),
		})).To(Succeed())
		Expect(flows.IssueCode("fl_connector", "ac_connector", auth_flows_db.Login{Subject: userID, GrantedScope: granted, SID: sid, AuthTime: time.Now().Unix()})).Error().NotTo(HaveOccurred())
		resp, err := handleTokenRequest(context.Background(), formRequest(url.Values{
			"grant_type": {"authorization_code"}, "code": {"ac_connector"}, "code_verifier": {testVerifier},
			"client_id": {clientID}, "redirect_uri": {redirectURI},
		}.Encode()))
		Expect(err).NotTo(HaveOccurred())
		return resp.StatusCode, decodeBody[map[string]any](resp)
	}

	refresh := func(clientID, refreshToken string) (int, map[string]any) {
		resp, err := handleTokenRequest(context.Background(), formRequest(url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}, "client_id": {clientID},
		}.Encode()))
		Expect(err).NotTo(HaveOccurred())
		return resp.StatusCode, decodeBody[map[string]any](resp)
	}

	It("redeems the code for an offline grant addressed to the shared settings' resource, with no fetch of the document", func() {
		status, body := redeem(documentURL)
		Expect(status).To(Equal(200), body)
		Expect(body["scope"]).To(Equal("openid offline_access"))
		claims := tokenClaims(body["access_token"].(string))
		Expect(claims).To(HaveKeyWithValue("aud", testResource))
		Expect(claims).To(HaveKeyWithValue("client_id", documentURL))
		Expect(claims).NotTo(HaveKey("sid"), "an offline grant outlives every sign-out")
	})

	It("refuses the code to any other client, another document included (negative)", func() {
		status, body := redeem("https://other.example.com/oauth/client.json")
		Expect(status).To(Equal(400))
		Expect(body["error"]).To(Equal("invalid_grant"))
	})

	It("rotates the grant for one registry read of the shared settings row, as for any client", func() {
		_, body := redeem(documentURL)
		backend.DBMock.ProfileReset()

		status, _ := refresh(documentURL, body["refresh_token"].(string))

		Expect(status).To(Equal(200))
		Expect(backend.DBMock.ProfileGet().Accesses["espuser-oauth-clients"].ReadCount).To(Equal(1))
	})

	It("refuses the refresh token to the shared settings row's own id (negative)", func() {
		_, body := redeem(documentURL)
		status, out := refresh(clients.CIMDClientSettingsID, body["refresh_token"].(string))
		Expect(status).To(Equal(401))
		Expect(out["error"]).To(Equal("invalid_client"))
	})
})
