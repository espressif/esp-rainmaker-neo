// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package clients_test

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	"github.com/espressif/esp-rainmaker-neo/src/espuser/clients"
	"github.com/espressif/esp-rainmaker-neo/src/espuser/db/oauth_clients_db"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/httpclient"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestClientsService(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Clients Service Suite")
}

var _ = Describe("clients.Service", func() {
	var svc *clients.Service

	BeforeEach(func() {
		test_utils.SetupEspUserBackend(context.Background())
		svc = clients.NewService(rmngctx.NewRmngContextWithCtx(context.Background(), nil))
	})

	publicClient := func(id string) clients.CreateInput {
		return clients.CreateInput{
			ClientID:     id,
			ClientName:   "Test",
			ClientType:   "public",
			RedirectURIs: []string{"com.example://cb"},
			GrantTypes:   []string{"authorization_code", "refresh_token"},
			RequirePKCE:  utils.Ptr(true),
		}
	}

	Describe("Create", func() {
		It("creates a public client and returns no secret", func() {
			res, err := svc.Create(publicClient("rm_mobile"))
			Expect(err).NotTo(HaveOccurred())
			Expect(res.ClientID).To(Equal("rm_mobile"))
			Expect(res.ClientSecret).To(BeEmpty(), "public clients have no secret")
			Expect(res.ClientType).To(Equal("public"))
		})

		It("creates a confidential client and returns the plaintext secret", func() {
			res, err := svc.Create(clients.CreateInput{
				ClientName: "Server", ClientType: "confidential",
				GrantTypes: []string{"authorization_code"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.ClientSecret).NotTo(BeEmpty(), "confidential clients get a secret")
		})

		It("auto-generates a client_id when none is supplied", func() {
			res, err := svc.Create(clients.CreateInput{ClientName: "X", ClientType: "public", RequirePKCE: utils.Ptr(true)})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.ClientID).To(HavePrefix("rm_"))
		})

		It("forces require_pkce=true for public clients even if false was sent (OAuth 2.1)", func() {
			in := publicClient("rm_x")
			in.RequirePKCE = utils.Ptr(false)
			_, err := svc.Create(in)
			Expect(err).NotTo(HaveOccurred())
			list, _ := svc.List(false)
			Expect(list[0].RequirePKCE).To(BeTrue())
		})

		It("rejects a wildcard redirect_uri (negative, exact-match rule)", func() {
			in := publicClient("rm_x")
			in.RedirectURIs = []string{"https://app.example.com/*"}
			_, err := svc.Create(in)
			Expect(err).To(HaveOccurred())
		})

		// A redirect_uri is a URL this server sends a BROWSER to on a caller's say-so, so the
		// registry is the last place a mistake is cheap. Each entry below registers happily
		// under RFC 6749's bare "absolute URI, no fragment" rule and then either never matches
		// or leaks something.
		DescribeTable("refuses a redirect_uri that is not somewhere safe to send a browser (negative)",
			func(uri, why string) {
				in := publicClient("rm_ru")
				in.RedirectURIs = []string{uri}
				_, err := svc.Create(in)
				Expect(err).To(HaveOccurred(), why)

				// The same rule must hold for the post-logout list: it is the same kind of
				// destination reached the same way, and validating only one of the two is how
				// the weaker list becomes the one an attacker uses.
				in2 := publicClient("rm_ru2")
				in2.RedirectURIs = []string{"com.example://cb"}
				in2.PostLogoutRedirectURIs = []string{uri}
				_, err2 := svc.Create(in2)
				Expect(err2).To(HaveOccurred(), "post_logout_redirect_uris: "+why)
			},
			Entry("javascript:", "javascript:alert(1)", "names code to run, not a destination"),
			Entry("data:", "data:text/html,<script>alert(1)</script>", "renders attacker HTML on a redirect"),
			Entry("file:", "file:///etc/passwd", "a local file is never an OAuth callback"),
			Entry("a fragment", "https://app.example.com/cb#tok", "RFC 6749 s3.1.2: the response appends its own"),
			Entry("relative", "/callback", "not absolute: nothing says which host"),
			Entry("no host", "https:///callback", "https with an empty host never matches"),
			Entry("plain http off-loopback", "http://app.example.com/cb", "puts the authorization code on the wire in cleartext"),
			Entry("scheme with no destination", "myapp:", "addresses nothing, so it can never match"),
			Entry("blank", "   ", "a blank entry silently matches nothing"),
		)

		DescribeTable("admits the redirect_uri shapes real clients use",
			func(uri string) {
				in := publicClient("rm_ok")
				in.RedirectURIs = []string{uri}
				_, err := svc.Create(in)
				Expect(err).NotTo(HaveOccurred(), uri)
			},
			// Every shape in the deployed registry, plus the native-app form RFC 8252 s7.1
			// defines. A rule that rejected any of these would be too strict to ship.
			Entry("https", "https://app.example.com/callback"),
			Entry("https, no path", "https://app.example.com"),
			Entry("loopback http (RFC 8252 s7.3)", "http://localhost:5183/callback"),
			Entry("loopback by address", "http://127.0.0.1:8080/cb"),
			Entry("private-use scheme (RFC 8252 s7.1)", "com.espressif.rainmaker://callback"),
		)

		It("rejects an implicit or password grant for any client (negative)", func() {
			for _, g := range []string{"implicit", "password"} {
				in := publicClient("rm_" + g)
				in.GrantTypes = []string{g}
				_, err := svc.Create(in)
				Expect(err).To(HaveOccurred(), "grant %q must be rejected", g)
			}
		})

		It("rejects client_credentials for a public client, but allows it for a confidential one", func() {
			// The grant is client authentication, and a public client has no credentials to
			// present. It is a legitimate grant for a confidential client.
			pub := publicClient("rm_pub_cc")
			pub.GrantTypes = []string{"client_credentials"}
			_, err := svc.Create(pub)
			Expect(err).To(HaveOccurred())

			_, err = svc.Create(clients.CreateInput{
				ClientID: "rm_conf_cc", ClientName: "Server", ClientType: "confidential",
				GrantTypes: []string{"client_credentials"},
			})
			Expect(err).NotTo(HaveOccurred())
		})

		It("rejects an allowed_resource that is not an absolute URI without a fragment (negative)", func() {
			for _, bad := range []string{"/api", "api.example.com", "https://api.example.com/x#f"} {
				_, err := svc.Create(clients.CreateInput{
					ClientID: "rm_res", ClientName: "S", ClientType: "confidential",
					GrantTypes: []string{"client_credentials"}, AllowedResources: []string{bad},
				})
				Expect(err).To(HaveOccurred(), "RFC 8707 requires an absolute URI: %q", bad)
			}
		})

		It("stores a default_resource that is one of allowed_resources", func() {
			_, err := svc.Create(clients.CreateInput{
				ClientID: "rm_def", ClientName: "S", ClientType: "confidential", GrantTypes: []string{"client_credentials"},
				AllowedResources: []string{"https://api.example.com", "https://account.example.com"}, DefaultResource: "https://api.example.com",
			})
			Expect(err).NotTo(HaveOccurred())
			got, err := svc.Get("rm_def")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.DefaultResource).To(Equal("https://api.example.com"))
		})

		It("rejects a default_resource the client may not request (negative)", func() {
			_, err := svc.Create(clients.CreateInput{
				ClientID: "rm_def", ClientName: "S", ClientType: "confidential", GrantTypes: []string{"client_credentials"},
				AllowedResources: []string{"https://api.example.com"}, DefaultResource: "https://other.example.com",
			})
			Expect(err).To(MatchError(ContainSubstring("default_resource")))
		})

		It("keeps a logo given as an inline PNG, JPEG or WebP image", func() {
			in := publicClient("rm_logo")
			in.LogoURI = "data:image/png;base64,iVBORw0KGgo="
			_, err := svc.Create(in)
			Expect(err).NotTo(HaveOccurred())
			got, err := svc.Get("rm_logo")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.LogoURI).To(Equal(in.LogoURI))
		})

		DescribeTable("rejects a logo the consent page could not show safely (negative)",
			func(logo string) {
				in := publicClient("rm_logo")
				in.LogoURI = logo
				_, err := svc.Create(in)
				Expect(err).To(HaveOccurred())
			},
			Entry("a remote URL, which the page's img-src 'self' data: policy would block", "https://cdn.example.com/logo.png"),
			Entry("SVG, which can carry script", "data:image/svg+xml;base64,PHN2Zz48L3N2Zz4="),
			Entry("not base64", "data:image/png;base64,not base64!"),
			Entry("not an image", "data:text/html;base64,PGgxPmhpPC9oMT4="),
			Entry("larger than the cap", "data:image/png;base64,"+strings.Repeat("A", 64*1024)),
		)

		It("caps a logo at 4 KiB decoded, so the client row the token path reads stays small", func() {
			atCap := publicClient("rm_logo_cap")
			atCap.LogoURI = "data:image/png;base64," + base64.StdEncoding.EncodeToString(make([]byte, 4*1024))
			_, err := svc.Create(atCap)
			Expect(err).NotTo(HaveOccurred())

			overCap := publicClient("rm_logo_over")
			overCap.LogoURI = "data:image/png;base64," + base64.StdEncoding.EncodeToString(make([]byte, 4*1024+1))
			_, err = svc.Create(overCap)
			Expect(err).To(MatchError(ContainSubstring("logo_uri may be at most 4 KiB")))
		})

		It("rejects an unknown client_type (negative)", func() {
			in := publicClient("rm_x")
			in.ClientType = "spaceship"
			_, err := svc.Create(in)
			Expect(err).To(HaveOccurred())
		})

		It("rejects a duplicate client_id (negative, conditional create)", func() {
			_, err := svc.Create(publicClient("rm_dup"))
			Expect(err).NotTo(HaveOccurred())
			_, err = svc.Create(publicClient("rm_dup"))
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("application_type", func() {
		get := func(id string) *clients.ClientResponse {
			c, err := svc.Get(id)
			Expect(err).NotTo(HaveOccurred())
			return c
		}

		It("registers a client as web unless it says native", func() {
			_, err := svc.Create(publicClient("rm_web"))
			Expect(err).NotTo(HaveOccurred())
			native := publicClient("rm_native")
			native.ApplicationType = "native"
			_, err = svc.Create(native)
			Expect(err).NotTo(HaveOccurred())

			Expect([]string{get("rm_web").ApplicationType, get("rm_native").ApplicationType}).To(Equal([]string{"web", "native"}))
			Expect([]bool{get("rm_web").IsNative(), get("rm_native").IsNative()}).To(Equal([]bool{false, true}))
		})

		It("refuses any other value (negative)", func() {
			bad := publicClient("rm_bad")
			bad.ApplicationType = "mobile"
			_, err := svc.Create(bad)
			Expect(err).To(MatchError(ContainSubstring("application_type must be web or native")))
		})

		It("keeps the stored type on an update that omits it, and replaces it on one that names it", func() {
			native := publicClient("rm_native")
			native.ApplicationType = "native"
			_, err := svc.Create(native)
			Expect(err).NotTo(HaveOccurred())

			_, err = svc.Update("rm_native", clients.UpdateInput{ClientName: "Renamed", GrantTypes: []string{"authorization_code"}})
			Expect(err).NotTo(HaveOccurred())
			Expect(get("rm_native").ApplicationType).To(Equal("native"), "a seeded native app must not turn web on an ordinary edit")

			_, err = svc.Update("rm_native", clients.UpdateInput{ClientName: "Renamed", ApplicationType: "web", GrantTypes: []string{"authorization_code"}})
			Expect(err).NotTo(HaveOccurred())
			Expect(get("rm_native").ApplicationType).To(Equal("web"))
		})

		Describe("native clients", func() {
			native := func(id string, redirect string) clients.CreateInput {
				in := publicClient(id)
				in.ApplicationType = "native"
				in.RedirectURIs = []string{redirect}
				return in
			}

			It("refuses a confidential native client, since an app cannot keep a secret (negative)", func() {
				in := native("rm_native_conf", "com.example.app:/cb")
				in.ClientType = "confidential"
				in.RequirePKCE = nil
				_, err := svc.Create(in)
				Expect(err).To(MatchError(ContainSubstring("application_type native requires client_type public")))
			})

			It("refuses turning a confidential client native on update (negative)", func() {
				_, err := svc.Create(clients.CreateInput{ClientID: "rm_conf", ClientName: "S", ClientType: "confidential", GrantTypes: []string{"authorization_code"}})
				Expect(err).NotTo(HaveOccurred())
				_, err = svc.Update("rm_conf", clients.UpdateInput{ClientName: "S", ApplicationType: "native", GrantTypes: []string{"authorization_code"}})
				Expect(err).To(MatchError(ContainSubstring("application_type native requires client_type public")))
			})

			DescribeTable("accepts its own scheme or an http loopback address",
				func(redirect string) {
					_, err := svc.Create(native("rm_native_ok", redirect))
					Expect(err).NotTo(HaveOccurred())
				},
				Entry("a private-use scheme", "com.example.app:/callback"),
				Entry("the shipped Home app scheme", "rainmaker://com.espressif.novahome/success"),
				Entry("127.0.0.1", "http://127.0.0.1:8765/callback"),
				Entry("[::1]", "http://[::1]:8765/callback"),
				Entry("localhost", "http://localhost/callback"),
			)

			DescribeTable("refuses any other redirect (negative)",
				func(redirect, msg string) {
					_, err := svc.Create(native("rm_native_bad", redirect))
					Expect(err).To(MatchError(ContainSubstring(msg)))
				},
				Entry("https", "https://app.example.com/callback", "register a web application for an https redirect"),
				Entry("http off loopback", "http://app.example.com/callback", "may use http only for loopback"),
			)

			It("refuses an https redirect added by update (negative)", func() {
				_, err := svc.Create(native("rm_native_upd", "com.example.app:/cb"))
				Expect(err).NotTo(HaveOccurred())
				_, err = svc.Update("rm_native_upd", clients.UpdateInput{ClientName: "T", RedirectURIs: []string{"https://app.example.com/cb"}, GrantTypes: []string{"authorization_code"}})
				Expect(err).To(MatchError(ContainSubstring("not allowed for a native application")))
			})

			It("leaves post_logout_redirect_uris and web clients' https redirects alone", func() {
				in := native("rm_native_logout", "com.example.app:/cb")
				in.PostLogoutRedirectURIs = []string{"https://app.example.com/bye"}
				_, err := svc.Create(in)
				Expect(err).NotTo(HaveOccurred())

				web := publicClient("rm_web_https")
				web.RedirectURIs = []string{"https://app.example.com/callback"}
				_, err = svc.Create(web)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		It("reads a client registered before the field as web", func() {
			Expect(oauth_clients_db.NewOAuthClientsDB(rmngctx.NewRmngContextWithCtx(context.Background(), nil)).CreateClient(&oauth_clients_db.OAuthClientEntry{
				ClientID: "rm_old", ClientName: "Old", ClientType: "public",
			})).To(Succeed())
			Expect(get("rm_old").ApplicationType).To(Equal("web"))
		})
	})

	Describe("allow_sign_up", func() {
		get := func(id string) *clients.ClientResponse {
			c, err := svc.Get(id)
			Expect(err).NotTo(HaveOccurred())
			return c
		}

		It("allows sign-up unless the client turns it off", func() {
			_, err := svc.Create(publicClient("rm_open"))
			Expect(err).NotTo(HaveOccurred())
			closed := publicClient("rm_closed")
			closed.AllowSignUp = utils.Ptr(false)
			_, err = svc.Create(closed)
			Expect(err).NotTo(HaveOccurred())

			Expect([]bool{get("rm_open").AllowSignUp, get("rm_closed").AllowSignUp}).To(Equal([]bool{true, false}))
		})

		It("keeps a closed sign-up on an update that omits the field, and reopens it only when told (negative)", func() {
			closed := publicClient("rm_closed")
			closed.AllowSignUp = utils.Ptr(false)
			_, err := svc.Create(closed)
			Expect(err).NotTo(HaveOccurred())
			edit := clients.UpdateInput{ClientName: "Renamed", RedirectURIs: []string{"com.example://cb"}, GrantTypes: []string{"authorization_code"}}

			_, err = svc.Update("rm_closed", edit)
			Expect(err).NotTo(HaveOccurred())
			Expect(get("rm_closed").AllowSignUp).To(BeFalse(), "an ordinary edit must not reopen sign-up")

			edit.AllowSignUp = utils.Ptr(true)
			_, err = svc.Update("rm_closed", edit)
			Expect(err).NotTo(HaveOccurred())
			Expect(get("rm_closed").AllowSignUp).To(BeTrue())
		})
	})

	Describe("List", func() {
		It("lists all created clients", func() {
			_, _ = svc.Create(publicClient("rm_a"))
			_, _ = svc.Create(publicClient("rm_b"))
			list, err := svc.List(false)
			Expect(err).NotTo(HaveOccurred())
			Expect(list).To(HaveLen(2))
		})

		It("omits the secret unless get_secret is true", func() {
			_, _ = svc.Create(clients.CreateInput{ClientID: "rm_c", ClientName: "S", ClientType: "confidential", GrantTypes: []string{"authorization_code"}})

			without, _ := svc.List(false)
			Expect(without[0].ClientSecret).To(BeEmpty(), "secret hidden by default")

			with, _ := svc.List(true)
			Expect(with[0].ClientSecret).NotTo(BeEmpty(), "get_secret returns the stored plaintext")
		})
	})

	Describe("Update", func() {
		It("replaces the mutable fields with the supplied full state", func() {
			_, _ = svc.Create(publicClient("rm_p"))
			got, err := svc.Update("rm_p", clients.UpdateInput{
				ClientName:   "Renamed",
				RedirectURIs: []string{"com.example://new"},
				GrantTypes:   []string{"authorization_code"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(got.ClientName).To(Equal("Renamed"))
			Expect(got.RedirectURIs).To(Equal([]string{"com.example://new"}))
		})

		It("resets an omitted field to empty (full replace, not merge)", func() {
			_, _ = svc.Create(publicClient("rm_p"))
			// Update without redirect_uris — full-replace semantics blank it.
			got, err := svc.Update("rm_p", clients.UpdateInput{
				ClientName: "Renamed",
				GrantTypes: []string{"authorization_code"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(got.RedirectURIs).To(BeEmpty())
		})

		It("rejects an update that takes the default_resource out of allowed_resources (negative)", func() {
			_, err := svc.Create(clients.CreateInput{
				ClientID: "rm_def", ClientName: "S", ClientType: "confidential", GrantTypes: []string{"client_credentials"},
				AllowedResources: []string{"https://api.example.com"}, DefaultResource: "https://api.example.com",
			})
			Expect(err).NotTo(HaveOccurred())
			_, err = svc.Update("rm_def", clients.UpdateInput{
				ClientName: "S", GrantTypes: []string{"client_credentials"},
				AllowedResources: []string{"https://account.example.com"}, DefaultResource: "https://api.example.com",
			})
			Expect(err).To(MatchError(ContainSubstring("default_resource")))
		})

		It("rejects a missing client_name (required)", func() {
			_, _ = svc.Create(publicClient("rm_p"))
			_, err := svc.Update("rm_p", clients.UpdateInput{GrantTypes: []string{"authorization_code"}})
			Expect(err).To(HaveOccurred())
		})

		It("rejects an update that would violate an invariant (negative, wildcard redirect)", func() {
			_, _ = svc.Create(publicClient("rm_p"))
			_, err := svc.Update("rm_p", clients.UpdateInput{ClientName: "X", RedirectURIs: []string{"https://x/*"}})
			Expect(err).To(HaveOccurred())
		})

		It("returns not-found for an unknown id (negative)", func() {
			_, err := svc.Update("nope", clients.UpdateInput{ClientName: "x"})
			Expect(err).To(MatchError(oauth_clients_db.ErrOAuthClientNotFound))
		})
	})

	Describe("AddRedirectURIs", func() {
		It("unions new URIs onto the existing set and dedups", func() {
			_, _ = svc.Create(publicClient("rm_r")) // seeds com.example://cb
			got, err := svc.AddRedirectURIs("rm_r", []string{"com.example://cb", "com.example://new"})
			Expect(err).NotTo(HaveOccurred())
			Expect(got.RedirectURIs).To(ConsistOf("com.example://cb", "com.example://new"))
		})

		It("returns not-found for an unknown id (negative)", func() {
			_, err := svc.AddRedirectURIs("nope", []string{"com.example://x"})
			Expect(err).To(HaveOccurred())
		})

		It("refuses a URI registration would refuse, and adds none of the batch (negative)", func() {
			_, _ = svc.Create(publicClient("rm_v"))
			_, err := svc.AddRedirectURIs("rm_v", []string{"https://ok.example.com/cb", "javascript:alert(1)"})
			Expect(err).To(MatchError(clients.ErrInvalidRedirectURI))
			got, err := svc.Get("rm_v")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.RedirectURIs).To(ConsistOf("com.example://cb"))
		})
	})

	Describe("Get", func() {
		It("returns a registered client without its secret", func() {
			_, _ = svc.Create(clients.CreateInput{ClientID: "rm_g", ClientName: "S", ClientType: "confidential", GrantTypes: []string{"authorization_code"}})
			got, err := svc.Get("rm_g")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.ClientID).To(Equal("rm_g"))
			Expect(got.ClientSecret).To(BeEmpty(), "Get never returns the secret")
		})

		It("returns ErrClientNotFound for an unknown client (negative)", func() {
			_, err := svc.Get("ghost")
			Expect(err).To(MatchError(clients.ErrClientNotFound))
		})
	})

	Describe("Delete", func() {
		It("hard-deletes the client", func() {
			_, _ = svc.Create(publicClient("rm_d"))
			_, err := svc.Get("rm_d")
			Expect(err).NotTo(HaveOccurred())

			Expect(svc.Delete("rm_d")).To(Succeed())

			_, err = svc.Get("rm_d")
			Expect(err).To(MatchError(clients.ErrClientNotFound), "a deleted client is gone")
			list, _ := svc.List(false)
			Expect(list).To(BeEmpty())
		})
	})

	Describe("IsRegistered", func() {
		It("reports a registered client, and false (no error) once it is deleted or for an unknown id", func() {
			_, _ = svc.Create(publicClient("rm_d"))
			registered, err := svc.IsRegistered("rm_d")
			Expect(err).NotTo(HaveOccurred())
			Expect(registered).To(BeTrue())

			Expect(svc.Delete("rm_d")).To(Succeed())
			registered, err = svc.IsRegistered("rm_d")
			Expect(err).NotTo(HaveOccurred())
			Expect(registered).To(BeFalse(), "a deleted client is gone")

			registered, err = svc.IsRegistered("ghost")
			Expect(err).NotTo(HaveOccurred())
			Expect(registered).To(BeFalse())
		})
	})
})

var _ = Describe("IsDangerousRedirectScheme", func() {
	DescribeTable("classifies a scheme case-insensitively",
		func(scheme string, dangerous bool) {
			Expect(clients.IsDangerousRedirectScheme(scheme)).To(Equal(dangerous))
		},
		Entry("javascript", "javascript", true),
		Entry("upper-case JavaScript", "JavaScript", true),
		Entry("data", "data", true),
		Entry("https", "https", false),
		Entry("a native app scheme", "com.example.app", false),
	)
})

var _ = Describe("clients registry — fields reserved for later steps", func() {
	var svc *clients.Service
	var db *oauth_clients_db.OAuthClientsDB

	BeforeEach(func() {
		test_utils.SetupEspUserBackend(context.Background())
		ctx := rmngctx.NewRmngContextWithCtx(context.Background(), nil)
		svc = clients.NewService(ctx)
		db = oauth_clients_db.NewOAuthClientsDB(ctx)
	})

	// post_logout_redirect_uris is where /oauth2/logout may return a browser. It is a
	// registry field with a validator behind it, so the rules that keep redirect_uris from
	// becoming an open redirect have to hold here too.
	Describe("post_logout_redirect_uris", func() {
		withPostLogout := func(id string, uris []string) clients.CreateInput {
			in := publicNoProviders(id)
			in.PostLogoutRedirectURIs = uris
			return in
		}

		It("round-trips through create and read", func() {
			_, err := svc.Create(withPostLogout("rm_plo", []string{"https://app.example/bye"}))
			Expect(err).NotTo(HaveOccurred())
			got, err := svc.Get("rm_plo")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.PostLogoutRedirectURIs).To(Equal([]string{"https://app.example/bye"}))
			Expect(got.AllowsPostLogoutRedirectURI("https://app.example/bye")).To(BeTrue())
		})

		It("matches exactly — a near miss is not a match (negative)", func() {
			_, err := svc.Create(withPostLogout("rm_plo_exact", []string{"https://app.example/bye"}))
			Expect(err).NotTo(HaveOccurred())
			got, _ := svc.Get("rm_plo_exact")
			for _, near := range []string{
				"https://app.example/bye/",
				"https://app.example/bye?x=1",
				"https://app.example.evil.test/bye",
				"http://app.example/bye",
			} {
				Expect(got.AllowsPostLogoutRedirectURI(near)).To(BeFalse(), near)
			}
		})

		It("rejects a wildcard at write time, exactly like redirect_uris (negative)", func() {
			// An unusable value must not sit in the registry until the day someone signs out
			// through it. A wildcard here forwards a browser anywhere from the issuer's own
			// hostname, which is the most credible phishing origin this deployment owns.
			_, err := svc.Create(withPostLogout("rm_plo_star", []string{"https://*.example/bye"}))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("post_logout_redirect_uris"))
		})

		It("treats an empty list as none, never as any (negative)", func() {
			_, err := svc.Create(publicNoProviders("rm_plo_absent"))
			Expect(err).NotTo(HaveOccurred())
			got, _ := svc.Get("rm_plo_absent")
			Expect(got.AllowsPostLogoutRedirectURI("https://anywhere.example/")).To(BeFalse())
		})

		It("is replaced wholesale by an update, so a URL can be withdrawn", func() {
			_, err := svc.Create(withPostLogout("rm_plo_upd", []string{"https://old.example/bye"}))
			Expect(err).NotTo(HaveOccurred())
			_, err = svc.Update("rm_plo_upd", clients.UpdateInput{
				ClientName: "App", RedirectURIs: []string{"com.example://cb"},
				PostLogoutRedirectURIs: []string{"https://new.example/bye"},
				GrantTypes:             []string{"authorization_code"}, RequirePKCE: utils.Ptr(true),
			})
			Expect(err).NotTo(HaveOccurred())
			got, _ := svc.Get("rm_plo_upd")
			Expect(got.AllowsPostLogoutRedirectURI("https://old.example/bye")).To(BeFalse(),
				"a withdrawn URL must stop being a valid landing place")
			Expect(got.AllowsPostLogoutRedirectURI("https://new.example/bye")).To(BeTrue())
		})
	})

	Describe("allowed_providers", func() {
		It("round-trips through create and read", func() {
			_, err := svc.Create(clients.CreateInput{
				ClientID: "rm_prov", ClientName: "App", ClientType: "public",
				RedirectURIs: []string{"com.example://cb"}, GrantTypes: []string{"authorization_code"},
				AllowedProviders: []string{"rainmaker-public", "google"},
				RequirePKCE:      utils.Ptr(true),
			})
			Expect(err).NotTo(HaveOccurred())
			got, err := svc.Get("rm_prov")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.AllowedProviders).To(Equal([]string{"rainmaker-public", "google"}))
		})

		It("treats absent as no restriction, not as no providers", func() {
			// The opposite reading of allowed_resources, and deliberately so. A resource is
			// something a client must be entitled to; a provider is a menu. An empty menu
			// would lock out every client that predates the field.
			_, err := svc.Create(publicNoProviders("rm_prov_none"))
			Expect(err).NotTo(HaveOccurred())
			got, _ := svc.Get("rm_prov_none")
			Expect(got.AllowedProviders).To(BeEmpty())
			Expect(got.AllowsProvider("anything")).To(BeTrue(), "unset means every provider")
		})

		It("restricts to the listed providers once set (negative)", func() {
			in := publicNoProviders("rm_prov_one")
			in.AllowedProviders = []string{"rainmaker-public"}
			_, err := svc.Create(in)
			Expect(err).NotTo(HaveOccurred())
			got, _ := svc.Get("rm_prov_one")
			Expect(got.AllowsProvider("rainmaker-public")).To(BeTrue())
			Expect(got.AllowsProvider("google")).To(BeFalse())
		})

		It("rejects a blank provider name at write time (negative)", func() {
			in := publicNoProviders("rm_prov_blank")
			in.AllowedProviders = []string{"rainmaker-public", "  "}
			_, err := svc.Create(in)
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("token_endpoint_auth_method", func() {
		It("takes a stored value over the one derived from client_type", func() {
			row := &oauth_clients_db.OAuthClientEntry{
				ClientID: "rm_auth_stored", ClientName: "Server", ClientType: "confidential",
				GrantTypes:              []string{"client_credentials"},
				TokenEndpointAuthMethod: "private_key_jwt",
			}
			Expect(db.CreateClient(row)).To(Succeed())
			got, err := svc.Get("rm_auth_stored")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.TokenEndpointAuthMethod).To(Equal("private_key_jwt"),
				"a stored value wins; the derived basic/none is only the default")
		})

		It("still derives the auth method when none is stored", func() {
			_, err := svc.Create(clients.CreateInput{
				ClientID: "rm_derived", ClientName: "Server", ClientType: "confidential",
				GrantTypes: []string{"client_credentials"},
			})
			Expect(err).NotTo(HaveOccurred())
			got, _ := svc.Get("rm_derived")
			Expect(got.TokenEndpointAuthMethod).To(Equal("client_secret_basic"))
		})
	})
})

func publicNoProviders(id string) clients.CreateInput {
	return clients.CreateInput{
		ClientID: id, ClientName: "App", ClientType: "public",
		RedirectURIs: []string{"com.example://cb"},
		GrantTypes:   []string{"authorization_code"},
		RequirePKCE:  utils.Ptr(true),
	}
}

const (
	documentURL = "https://app.example.com/oauth/client.json"
	mcpResource = "https://mcp.example.com/v1/mcp"
)

// realSSRFSafeClient is captured before any spec swaps in a mock.
var realSSRFSafeClient = httpclient.GetSSRFSafe()

func documentFor(clientID string, redirects ...string) map[string]any {
	return map[string]any{"client_id": clientID, "client_name": "Example", "redirect_uris": redirects}
}

var _ = Describe("metadata-document clients", func() {
	var (
		svc     *clients.Service
		backend *test_utils.EspUserBackend
		web     *mock.MockHTTPClient
	)

	serve := func(status int, body any) {
		Expect(web.RegisterResponse(documentURL, http.MethodGet, status, body)).To(Succeed())
	}

	BeforeEach(func() {
		backend = test_utils.SetupEspUserBackend(context.Background())
		svc = clients.NewService(rmngctx.NewRmngContextWithCtx(context.Background(), nil))
		// The shared settings row grants more than a metadata-document client may take, so the specs show which fields are read and which are forced.
		_, err := svc.Create(clients.CreateInput{
			ClientID: clients.CIMDClientSettingsID, ClientName: "CIMD client settings", ClientType: "public",
			Scopes: []string{"openid", "email", "offline_access"}, AllowedResources: []string{mcpResource}, DefaultResource: mcpResource,
			AllowedProviders: []string{"google"}, AllowSignUp: utils.Ptr(false), RequirePKCE: utils.Ptr(true),
			FirstParty: true, PostLogoutRedirectURIs: []string{"https://app.example.com/bye"},
		})
		Expect(err).NotTo(HaveOccurred())

		web = mock.NewMockHTTPClient()
		original := httpclient.GetSSRFSafe()
		httpclient.SetSSRFSafe(web)
		DeferCleanup(func() { httpclient.SetSSRFSafe(original) })
	})

	Describe("Get", func() {
		It("holds the client to the shared settings, named by its host, without fetching its document", func() {
			backend.DBMock.ProfileReset()

			got, err := svc.Get(documentURL)

			Expect(err).NotTo(HaveOccurred())
			Expect(*got).To(Equal(clients.ClientResponse{
				ClientID:                documentURL,
				ClientName:              "app.example.com",
				ClientType:              oauth_clients_db.ClientTypePublic,
				ApplicationType:         oauth_clients_db.ApplicationTypeWeb,
				TokenEndpointAuthMethod: "none",
				GrantTypes:              []string{"authorization_code", "refresh_token"},
				ResponseTypes:           []string{"code"},
				Scopes:                  []string{"openid", "email", "offline_access"},
				AllowedResources:        []string{mcpResource},
				DefaultResource:         mcpResource,
				AllowedProviders:        []string{"google"},
				RequirePKCE:             true,
				AllowSignUp:             false,
			}), "first_party and post_logout_redirect_uris are never taken from the row")
			Expect(web.Requests).To(BeEmpty(), "only the start of a sign-in fetches the document")
			Expect(backend.DBMock.ProfileGet().Accesses["espuser-oauth-clients"].ReadCount).To(Equal(1))
		})

		DescribeTable("refuses an id that is not a valid document URL (draft s3)",
			func(clientID string) {
				_, err := svc.Get(clientID)
				Expect(err).To(MatchError(clients.ErrClientNotFound))
			},
			Entry("no path", "https://app.example.com"),
			Entry("root path", "https://app.example.com/"),
			Entry("a dot segment", "https://app.example.com/a/./client.json"),
			Entry("a dot-dot segment", "https://app.example.com/a/../client.json"),
			Entry("credentials", "https://user:pass@app.example.com/client.json"),
			Entry("a fragment", "https://app.example.com/client.json#x"),
			Entry("a homograph host (Cyrillic а)", "https://ch\u0430tgpt.com/oauth/client.json"),
			Entry("a percent-encoded homograph host", "https://ch%D0%B0tgpt.com/oauth/client.json"),
		)

		It("refuses every metadata-document client when the shared settings row is gone", func() {
			Expect(svc.Delete(clients.CIMDClientSettingsID)).To(Succeed())
			_, err := svc.Get(documentURL)
			Expect(err).To(MatchError(clients.ErrClientNotFound))
		})
	})

	Describe("the shared settings row is never a client", func() {
		It("is unknown to Get, AuthenticateClient and IsRegistered", func() {
			_, err := svc.Get(clients.CIMDClientSettingsID)
			Expect(err).To(MatchError(clients.ErrClientNotFound))
			_, err = svc.AuthenticateClient(clients.CIMDClientSettingsID, "")
			Expect(err).To(MatchError(clients.ErrClientNotFound))
			registered, err := svc.IsRegistered(clients.CIMDClientSettingsID)
			Expect(err).NotTo(HaveOccurred())
			Expect(registered).To(BeFalse(), "the OTP direct-token gate must not mint for the shared settings row")
		})

		It("is not registered as a CIMD client either, so the OTP direct-token gate never mints for one, and asking reads nothing (negative)", func() {
			backend.DBMock.ProfileReset()
			registered, err := svc.IsRegistered(documentURL)
			Expect(err).NotTo(HaveOccurred())
			Expect(registered).To(BeFalse())
			Expect(backend.DBMock.ProfileGet().Accesses["espuser-oauth-clients"].ReadCount).To(BeZero())
		})

		It("is never first-party, and asking reads nothing", func() {
			backend.DBMock.ProfileReset()
			Expect(svc.RequireFirstParty(documentURL)).To(MatchError(clients.ErrNotFirstParty))
			Expect(backend.DBMock.ProfileGet().Accesses["espuser-oauth-clients"].ReadCount).To(BeZero())
		})

		It("stays editable through the admin API", func() {
			_, err := svc.Update(clients.CIMDClientSettingsID, clients.UpdateInput{ClientName: "Connectors", Scopes: []string{"openid"}})
			Expect(err).NotTo(HaveOccurred())
			got, err := svc.Get(documentURL)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Scopes).To(Equal([]string{"openid"}))
		})
	})

	Describe("AuthenticateClient", func() {
		It("authenticates a metadata-document client that presents no secret", func() {
			got, err := svc.AuthenticateClient(documentURL, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.ClientID).To(Equal(documentURL))
		})

		It("refuses one that presents a secret (draft s5)", func() {
			_, err := svc.AuthenticateClient(documentURL, "s3cret")
			Expect(err).To(MatchError(clients.ErrClientAuthFailed))
		})
	})

	Describe("GetForAuthorization", func() {
		It("takes the redirect URIs from the document it fetches", func() {
			serve(http.StatusOK, documentFor(documentURL, "https://app.example.com/cb", "http://127.0.0.1/cb"))

			got, err := svc.GetForAuthorization(context.Background(), documentURL)

			Expect(err).NotTo(HaveOccurred())
			Expect(got.RedirectURIs).To(Equal([]string{"https://app.example.com/cb", "http://127.0.0.1/cb"}))
			Expect(got.ClientName).To(Equal("app.example.com"), "the document's own client_name is a claim, the host is proven")
			Expect(got.Display()).To(Equal(clients.Display{Name: "app.example.com", Host: "app.example.com", ClientID: documentURL}), "the document's own client_name is never shown")
			Expect(web.Requests).To(HaveLen(1))
		})

		It("fetches nothing for a registered client, which is shown by its own name and never by host or id", func() {
			_, err := svc.Create(publicNoProviders("rm_app"))
			Expect(err).NotTo(HaveOccurred())
			got, err := svc.GetForAuthorization(context.Background(), "rm_app")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Display()).To(Equal(clients.Display{Name: "App"}))
			Expect(web.Requests).To(BeEmpty())
		})

		It("reads the shared settings row before the network, so an unknown client costs no fetch", func() {
			Expect(svc.Delete(clients.CIMDClientSettingsID)).To(Succeed())
			_, err := svc.GetForAuthorization(context.Background(), documentURL)
			Expect(err).To(MatchError(clients.ErrClientNotFound))
			Expect(web.Requests).To(BeEmpty())
		})

		DescribeTable("refuses a document that breaks the draft",
			func(status int, body any) {
				serve(status, body)
				_, err := svc.GetForAuthorization(context.Background(), documentURL)
				Expect(err).To(MatchError(clients.ErrInvalidMetadataDocument))
			},
			Entry("not served with 200", http.StatusNotFound, documentFor(documentURL, "https://app.example.com/cb")),
			Entry("a redirect, which the SSRF-safe client never follows", http.StatusFound, ""),
			Entry("not JSON", http.StatusOK, "<html>"),
			Entry("another client's id (s4)", http.StatusOK, documentFor("https://other.example.com/client.json", "https://app.example.com/cb")),
			Entry("a client_secret (s4.1)", http.StatusOK, map[string]any{"client_id": documentURL, "redirect_uris": []string{"https://app.example.com/cb"}, "client_secret": "x"}),
			Entry("a client_secret_expires_at (s4.1)", http.StatusOK, map[string]any{"client_id": documentURL, "redirect_uris": []string{"https://app.example.com/cb"}, "client_secret_expires_at": 0}),
			Entry("a confidential auth method (s5)", http.StatusOK, map[string]any{"client_id": documentURL, "redirect_uris": []string{"https://app.example.com/cb"}, "token_endpoint_auth_method": "client_secret_basic"}),
			Entry("a supported-methods list without none", http.StatusOK, map[string]any{"client_id": documentURL, "redirect_uris": []string{"https://app.example.com/cb"}, "token_endpoint_auth_methods_supported": []string{"private_key_jwt"}}),
			Entry("grant_types without authorization_code (s6)", http.StatusOK, map[string]any{"client_id": documentURL, "redirect_uris": []string{"https://app.example.com/cb"}, "grant_types": []string{"client_credentials"}}),
			Entry("response_types without code (s6)", http.StatusOK, map[string]any{"client_id": documentURL, "redirect_uris": []string{"https://app.example.com/cb"}, "response_types": []string{"token"}}),
			Entry("no redirect URI", http.StatusOK, documentFor(documentURL)),
			Entry("a javascript: redirect", http.StatusOK, documentFor(documentURL, "javascript:alert(1)")),
			Entry("plain http off loopback", http.StatusOK, documentFor(documentURL, "http://app.example.com/cb")),
			Entry("larger than 5 KB (s10.11)", http.StatusOK, map[string]any{"client_id": documentURL, "redirect_uris": []string{"https://app.example.com/cb"}, "padding": strings.Repeat("x", 5*1024)}),
		)

		It("accepts a document that states the defaults and a native app's own scheme", func() {
			serve(http.StatusOK, map[string]any{
				"client_id": documentURL, "redirect_uris": []string{"com.example.app:/cb"},
				"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
			})
			_, err := svc.GetForAuthorization(context.Background(), documentURL)
			Expect(err).NotTo(HaveOccurred())
		})

		It("accepts ChatGPT's live document, which prefers private_key_jwt but also offers none, as a public client", func() {
			const chatGPTDocumentURL = "https://chatgpt.com/oauth/client.json"
			const chatGPTDocument = `{"client_id":"https://chatgpt.com/oauth/client.json","client_uri":"https://chatgpt.com/","redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"],"token_endpoint_auth_method":"private_key_jwt","token_endpoint_auth_methods_supported":["none","private_key_jwt"],"grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:jwt-bearer"],"response_types":["code"],"client_name":"ChatGPT","logo_uri":"https://persistent.oaistatic.com/sonic/misc/openai-logo.png","token_endpoint_auth_signing_alg":"RS256","jwks_uri":"https://chatgpt.com/oauth/jwks.json"}`
			Expect(web.RegisterResponse(chatGPTDocumentURL, http.MethodGet, http.StatusOK, chatGPTDocument)).To(Succeed())

			got, err := svc.GetForAuthorization(context.Background(), chatGPTDocumentURL)

			Expect(err).NotTo(HaveOccurred())
			Expect(got.TokenEndpointAuthMethod).To(Equal("none"))
			Expect(got.RedirectURIs).To(Equal([]string{"https://chatgpt.com/connector_platform_oauth_redirect"}))
		})
	})

	Describe("the real SSRF-safe client", func() {
		BeforeEach(func() { httpclient.SetSSRFSafe(realSSRFSafeClient) })

		DescribeTable("refuses a document URL that resolves to a non-public address, before connecting",
			func(clientID string) {
				_, err := svc.GetForAuthorization(context.Background(), clientID)
				Expect(err).To(MatchError(clients.ErrInvalidMetadataDocument))
			},
			Entry("loopback", "https://127.0.0.1/client.json"),
			Entry("cloud metadata", "https://169.254.169.254/latest/client.json"),
			Entry("private", "https://10.0.0.1/client.json"),
		)
	})

	Describe("AllowsRedirectURI", func() {
		var client *clients.ClientResponse

		BeforeEach(func() {
			serve(http.StatusOK, documentFor(documentURL, "http://127.0.0.1/cb", "http://localhost:8080/cb", "https://app.example.com/cb"))
			var err error
			client, err = svc.GetForAuthorization(context.Background(), documentURL)
			Expect(err).NotTo(HaveOccurred())
		})

		DescribeTable("lets a loopback redirect differ from the document in its port alone (RFC 8252 s7.3)",
			func(requested string, allowed bool) {
				Expect(client.AllowsRedirectURI(requested)).To(Equal(allowed))
			},
			Entry("exact", "https://app.example.com/cb", true),
			Entry("any port on a portless loopback entry", "http://127.0.0.1:53127/cb", true),
			Entry("another port on a loopback entry with one", "http://localhost:9999/cb", true),
			Entry("a loopback host the document does not list", "http://[::1]:53127/cb", false),
			Entry("another path", "http://127.0.0.1:53127/other", false),
			Entry("an added query", "http://127.0.0.1:53127/cb?x=1", false),
			Entry("credentials", "http://user@127.0.0.1:53127/cb", false),
			Entry("https on another port", "https://app.example.com:8443/cb", false),
		)

		It("keeps exact matching for a registered client", func() {
			in := publicNoProviders("rm_native")
			in.RedirectURIs = []string{"http://127.0.0.1/cb"}
			_, err := svc.Create(in)
			Expect(err).NotTo(HaveOccurred())
			registered, err := svc.Get("rm_native")
			Expect(err).NotTo(HaveOccurred())
			Expect(registered.AllowsRedirectURI("http://127.0.0.1:53127/cb")).To(BeFalse())
		})
	})

	DescribeTable("refuses to register a client under an https:// id, in any case (draft s9.1)",
		func(clientID string) {
			_, err := svc.Create(publicNoProviders(clientID))
			Expect(err).To(HaveOccurred())
		},
		Entry("lower case", documentURL),
		Entry("upper case", "HTTPS://app.example.com/oauth/client.json"),
	)

	It("names a metadata-document client by its host in Displays, with no registry read for it", func() {
		_, err := svc.Create(publicNoProviders("rm_app"))
		Expect(err).NotTo(HaveOccurred())
		backend.DBMock.ProfileReset()

		displays, err := svc.Displays([]string{documentURL})

		Expect(err).NotTo(HaveOccurred())
		Expect(displays).To(Equal(map[string]clients.Display{documentURL: {Name: "app.example.com", Host: "app.example.com", ClientID: documentURL}}))
		Expect(backend.DBMock.ProfileGet().Accesses["espuser-oauth-clients"].ReadCount).To(BeZero())
	})
})
