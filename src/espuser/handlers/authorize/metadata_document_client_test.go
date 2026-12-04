// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/espuser/auth"
	"github.com/espressif/esp-rainmaker-neo/src/espuser/db/auth_flows_db"
	"github.com/espressif/esp-rainmaker-neo/src/espuser/db/identity_providers_db"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/httpclient"
	"github.com/espressif/esp-rainmaker-neo/src/utils/oidc"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	"github.com/aws/aws-lambda-go/events"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("a client named by its metadata document", func() {
	const (
		documentURL = "https://app.example.com/oauth/client.json"
		webCB       = "https://app.example.com/cb"
		nativeCB    = "http://127.0.0.1/cb"
	)
	var (
		flowsDB *auth_flows_db.AuthFlowsDB
		web     *mock.MockHTTPClient
	)

	BeforeEach(func() {
		test_utils.SetupEspUserBackend(context.Background())
		flowsDB = auth_flows_db.NewAuthFlowsDB(rmngctx.NewRmngContextWithCtx(context.Background(), nil))
		test_utils.SeedCIMDClientSettings([]string{"openid", "email", "offline_access"}, testResource)

		web = mock.NewMockHTTPClient()
		Expect(web.RegisterResponse(documentURL, http.MethodGet, http.StatusOK, map[string]any{
			"client_id": documentURL, "client_name": "Example", "redirect_uris": []string{webCB, nativeCB, "https://app.example.com:8443/cb"},
		})).To(Succeed())
		original := httpclient.GetSSRFSafe()
		httpclient.SetSSRFSafe(web)
		DeferCleanup(func() { httpclient.SetSSRFSafe(original) })
	})

	query := func(overrides map[string]string) map[string]string {
		q := validQuery(map[string]string{"client_id": documentURL, "redirect_uri": webCB})
		for k, v := range overrides {
			q[k] = v
		}
		return q
	}

	authorize := func(q map[string]string, cookie string) events.APIGatewayProxyResponse {
		req := getRequest(pathAuthorize, q)
		if cookie != "" {
			req = withCookie(req, cookie)
		}
		resp, err := handleAuthorizeRequest(context.Background(), req)
		Expect(err).NotTo(HaveOccurred())
		return resp
	}

	// heldForConsent signs in from a live session; a metadata-document client is never first-party, so the sign-in waits on the consent screen.
	heldForConsent := func(q map[string]string) (flowID, cookies string) {
		session := establishSession("user-connector", time.Now().Unix())
		resp := authorize(q, session)
		Expect(resp.Headers["Location"]).To(HaveSuffix(pathConsent))
		for _, c := range resp.MultiValueHeaders["Set-Cookie"] {
			if strings.HasPrefix(c, auth.FlowCookieName+"=") {
				flowID = flowIDFrom(c)
			}
		}
		Expect(flowID).NotTo(BeEmpty())
		return flowID, auth.FlowCookieName + "=" + flowID + "; " + session
	}

	It("starts a sign-in from the document, narrowed to the shared settings' scopes and holding offline_access", func() {
		resp := authorize(query(map[string]string{"scope": "openid account:sessions"}), "")

		Expect(resp.StatusCode).To(Equal(http.StatusFound))
		Expect(resp.Headers["Location"]).To(Equal(pathLogin))
		flow, err := flowsDB.GetFlow(flowIDFrom(resp.Headers["Set-Cookie"]))
		Expect(err).NotTo(HaveOccurred())
		Expect(flow.ClientID).To(Equal(documentURL))
		Expect(flow.RequestedScope).To(Equal([]string{"openid", "offline_access"}), "a scope the shared settings lack is dropped, never refused (RFC 6749 s3.3)")
		Expect(flow.Resources).To(Equal([]string{testResource}))
		Expect(flow.SkipConsent).To(BeFalse(), "a connector is always shown the consent screen")
		Expect(web.Requests).To(HaveLen(1))
	})

	It("accepts the document's loopback redirect on any port (RFC 8252 s7.3)", func() {
		resp := authorize(query(map[string]string{"redirect_uri": "http://127.0.0.1:53127/cb"}), "")
		Expect(resp.StatusCode).To(Equal(http.StatusFound))
		Expect(resp.Headers["Location"]).To(Equal(pathLogin))
	})

	DescribeTable("answers on the error page, never by redirect, when the client cannot be trusted with one (negative)",
		func(overrides map[string]string, serveDocument bool, code string) {
			if !serveDocument {
				web = mock.NewMockHTTPClient()
				httpclient.SetSSRFSafe(web)
			}
			resp := authorize(query(overrides), "")
			Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(resp.Headers).NotTo(HaveKey("Location"))
			Expect(pageDataFrom(resp.Body).Error.Code).To(Equal(code))
		},
		Entry("a redirect the document does not list", map[string]string{"redirect_uri": "https://attacker.example/cb"}, true, oidc.OAuthErrInvalidRequest),
		Entry("a loopback redirect on another path", map[string]string{"redirect_uri": "http://127.0.0.1:53127/other"}, true, oidc.OAuthErrInvalidRequest),
		Entry("a document that cannot be fetched", nil, false, oidc.OAuthErrInvalidClient),
		Entry("an https id that is not a document URL", map[string]string{"client_id": "https://app.example.com"}, true, oidc.OAuthErrInvalidClient),
	)

	It("answers a failed read of the shared settings with a 500, not as an unknown client (negative)", func() {
		db := awscommon.GetDynamoDBClient()
		awscommon.SetDynamoDBClient(&mock.FailingGetItem{DynamoDBMock: db.(*mock.DynamoDBMock), TableName: "espuser-oauth-clients"})
		DeferCleanup(func() { awscommon.SetDynamoDBClient(db) })

		resp := authorize(query(nil), "")
		Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
		Expect(pageDataFrom(resp.Body).Error.Code).To(Equal(oidc.OAuthErrServerError))
	})

	It("answers prompt=none with consent_required and the issuer, since its consent screen must always show", func() {
		session := establishSession("user-connector", time.Now().Unix())
		resp := authorize(query(map[string]string{"prompt": "none"}), session)
		Expect(resp.StatusCode).To(Equal(http.StatusFound))
		loc, err := url.Parse(resp.Headers["Location"])
		Expect(err).NotTo(HaveOccurred())
		Expect(loc.Query()).To(Equal(url.Values{"error": {oidc.OAuthErrConsentRequired}, "iss": {test_utils.EspUserIssuer}, "state": {"xyz"}}))
	})

	It("shows the consent screen the document's host, the full client id and the exact redirect, never the name the document claims", func() {
		flowID, cookies := heldForConsent(query(map[string]string{"redirect_uri": "http://127.0.0.1:53127/cb"}))
		resp, err := handleAuthorizeRequest(context.Background(), withCookie(getRequest(pathConsent, nil), cookies))
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		page := pageDataFrom(resp.Body)
		Expect(page.FlowID).To(Equal(flowID))
		Expect(page.Client).To(Equal(clientData{Name: "app.example.com", DocumentHost: "app.example.com", ClientID: documentURL}))
		Expect(page.Consent.RedirectURI).To(Equal("http://127.0.0.1:53127/cb"), "the redirect as requested, port included")
		Expect(page.Consent.Scopes).To(ContainElement("offline_access"), "the screen says the app stays connected")
	})

	It("shows the sign-in page the document's host, without fetching the document again", func() {
		Expect(identity_providers_db.NewIdentityProvidersDB(rmngctx.NewRmngContextWithCtx(context.Background(), nil)).CreateProvider(&identity_providers_db.ProviderEntry{
			ProviderName: "acme", Type: identity_providers_db.TypeOIDC, Enabled: utils.Ptr(true),
		})).To(Succeed())
		resp := authorize(query(nil), "")
		Expect(web.Requests).To(HaveLen(1))

		login, err := handleAuthorizeRequest(context.Background(), loginRequest(flowIDFrom(resp.Headers["Set-Cookie"]), nil))

		Expect(err).NotTo(HaveOccurred())
		Expect(login.StatusCode).To(Equal(http.StatusOK))
		client := pageDataFrom(login.Body).Client
		Expect(client.DocumentHost).To(Equal("app.example.com"))
		Expect(web.Requests).To(HaveLen(1), "only /oauth2/authorize fetches the document")
	})

	It("issues the code with the issuer once the person allows it", func() {
		flowID, cookies := heldForConsent(query(nil))
		resp, err := handleAuthorizeRequest(context.Background(), withCookie(events.APIGatewayProxyRequest{
			HTTPMethod: http.MethodPost, Path: pathConsent, Body: `{"decision":"allow","flow_id":"` + flowID + `"}`,
		}, cookies))
		Expect(err).NotTo(HaveOccurred())
		var out auth.RedirectResponse
		Expect(json.Unmarshal([]byte(resp.Body), &out)).To(Succeed())
		loc, err := url.Parse(out.RedirectTo)
		Expect(err).NotTo(HaveOccurred())
		Expect(loc.Scheme + "://" + loc.Host + loc.Path).To(Equal(webCB))
		Expect(loc.Query().Get("iss")).To(Equal(test_utils.EspUserIssuer))
		flow, err := flowsDB.GetFlowByCode(loc.Query().Get("code"))
		Expect(err).NotTo(HaveOccurred())
		Expect(flow.ClientID).To(Equal(documentURL))
	})
})
