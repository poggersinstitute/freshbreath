package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"poggers.institute/freshbreath/internal/db"
)

// ── The wrapped token's refresh lifecycle, against an Entra-shaped IdP ──
//
// A Fresh Breath access token wraps the upstream provider's credential,
// sealed inside. When the 15-minute wrapper expires, the refresh grant
// remakes it — and the question this section answers mechanically is what
// the remade wrapper carries: a genuinely refreshed upstream token, or the
// same one sealed again.
//
// fakeEntraIdP models Entra ID's token endpoint: with offline_access every
// redemption returns a fresh access/refresh pair (Entra rotates its
// refresh tokens); without it the endpoint never issues a refresh token at
// all — which is what happens when the auth record's scopes never ask for
// offline_access, no matter what the app registration allows.

type fakeEntraIdP struct {
	srv *httptest.Server

	mu        sync.Mutex
	n         int          // redemptions served
	refreshes []url.Values // refresh_token grants, in order
	noRefresh bool         // model a record whose scopes lack offline_access

	// expiresIn is the expires_in the token endpoint reports — Entra's
	// 60-90 minute access tokens. 0 omits the field entirely (an opaque
	// provider that says nothing about its token's life).
	expiresIn int64
}

func newFakeEntraIdP(t *testing.T, noRefresh bool) *fakeEntraIdP {
	t.Helper()
	f := &fakeEntraIdP{noRefresh: noRefresh}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		f.mu.Lock()
		f.n++
		n := f.n
		if r.PostForm.Get("grant_type") == "refresh_token" {
			f.refreshes = append(f.refreshes, r.PostForm)
		}
		f.mu.Unlock()
		resp := map[string]interface{}{
			"access_token": "ent-access-" + strconv.Itoa(n),
			"token_type":   "Bearer",
		}
		if f.expiresIn > 0 {
			resp["expires_in"] = f.expiresIn
		}
		if !f.noRefresh {
			resp["refresh_token"] = "ent-refresh-" + strconv.Itoa(n)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"id": 42, "login": "entuser", "email": knownEmail, "email_verified": true,
		})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEntraIdP) tokenURL() string { return f.srv.URL + "/token" }

// entraGate registers the IdP as an oauth2-kind record — the shape a
// manually-configured Entra app takes — and makes it the admin auth, so
// the central MCP's door is this SSO.
func entraGate(t *testing.T, srv *Server, f *fakeEntraIdP, scopes string) *db.AuthRecord {
	t.Helper()
	rec := newAuthRecord(t, srv, "Microsoft", db.AuthOAuth2, db.AuthDescriptor{
		AuthorizeURL: f.srv.URL + "/authorize",
		TokenURL:     f.tokenURL(),
		UserInfoURL:  f.srv.URL + "/user",
		ClientID:     "az-client",
		ClientSecret: "az-secret",
		Scopes:       scopes,
		Provider:     "entra",
	})
	makeAdminAuth(t, srv, rec)
	knownUser(t, srv)
	return rec
}

// mcpClientLogin walks an MCP client's whole OAuth flow — DCR, the
// authorize interstitial, the SSO leg, the code exchange — and returns the
// token response the client keeps.
func mcpClientLogin(t *testing.T, srv *Server) map[string]interface{} {
	t.Helper()
	clientID, secret := registerOAuthClient(t, srv, "https://client.example/callback")
	verifier, challenge := pkcePair()
	q := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {"https://client.example/callback"},
		"state":                 {"mcp-state"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {"/mcp"},
	}
	rr := testRequest(t, srv, "GET", "/oauth/authorize?"+q.Encode(), nil, nil)
	if rr.Code != 200 {
		t.Fatalf("authorize: %d %s", rr.Code, rr.Body.String())
	}
	browser := setCookies(rr)
	rr = testRequest(t, srv, "POST", "/oauth/authorize",
		strings.NewReader(`{"state":"`+interstitialState(t, rr.Body.String())+`","tokens":[]}`), browser)
	var cont map[string]string
	json.Unmarshal(rr.Body.Bytes(), &cont)
	if cont["redirect"] == "" {
		t.Fatalf("authorize continue: %s", rr.Body.String())
	}
	leg, _ := url.Parse(cont["redirect"])
	rr = testRequest(t, srv, "GET", "/service/callback?code=ent-code&state="+leg.Query().Get("state"), nil, browser)
	if rr.Code != http.StatusFound {
		t.Fatalf("callback: %d %s", rr.Code, rr.Body.String())
	}
	back, _ := url.Parse(rr.Header().Get("Location"))
	if code := back.Query().Get("code"); code == "" {
		t.Fatalf("no auth code in %q", rr.Header().Get("Location"))
	} else {
		q = url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"code_verifier": {verifier},
			"client_id":     {clientID},
			"client_secret": {secret},
		}
	}
	rr = postForm(t, srv, "/oauth/token", q)
	if rr.Code != 200 {
		t.Fatalf("code grant: %d %s", rr.Code, rr.Body.String())
	}
	return decodeMap(rr)
}

// sealedCred opens the wrapper and returns the upstream credential it
// carries for provider "entra".
func sealedCred(t *testing.T, srv *Server, at string) sealedUpstreamData {
	t.Helper()
	claims, err := srv.verifyFreshbreathToken(at)
	if err != nil || claims == nil {
		t.Fatalf("verify access token: %v", err)
	}
	cred, ok := claims.Creds["entra"]
	if !ok {
		t.Fatalf("the wrapped token carries no sealed entra credential (creds %v)", claims.Creds)
	}
	return cred
}

func refreshTokenGrant(t *testing.T, srv *Server, rt string) map[string]interface{} {
	t.Helper()
	rr := postForm(t, srv, "/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rt},
	})
	if rr.Code != 200 {
		t.Fatalf("refresh grant: %d %s", rr.Code, rr.Body.String())
	}
	return decodeMap(rr)
}

// With offline_access and a short-lived upstream token, each remade
// wrapper carries a genuinely new upstream token: the refresh grant
// redeems the sealed Entra refresh token, Entra answers a new pair, and
// the new access token is what gets sealed. The client's own refresh
// token rides the whole way in the body.
func TestWrappedTokenRefreshRotatesUpstream(t *testing.T) {
	srv := newTestServer(t)
	idp := newFakeEntraIdP(t, false)
	idp.expiresIn = 300 // dies well inside the next 15-minute cycle
	entraGate(t, srv, idp, "Sites.ReadWrite.All User.Read offline_access")

	resp := mcpClientLogin(t, srv)
	rt1, _ := resp["refresh_token"].(string)
	if rt1 == "" {
		t.Fatal("the code grant handed the MCP client no refresh token — every later refresh dies \"missing refresh_token\"")
	}
	at1, _ := resp["access_token"].(string)
	if cred := sealedCred(t, srv, at1); cred.UpstreamToken != "ent-access-1" || cred.UpstreamRefresh != "ent-refresh-1" {
		t.Fatalf("login sealed %q / %q, want the IdP's first pair", cred.UpstreamToken, cred.UpstreamRefresh)
	}

	// First 15-minute cycle.
	resp2 := refreshTokenGrant(t, srv, rt1)
	rt2, _ := resp2["refresh_token"].(string)
	if rt2 == "" {
		t.Fatal("the refresh grant returned no rotated refresh token")
	}
	at2, _ := resp2["access_token"].(string)
	if cred := sealedCred(t, srv, at2); cred.UpstreamToken != "ent-access-2" {
		t.Fatalf("the remade wrapper carries %q — the SAME token would be ent-access-1", cred.UpstreamToken)
	}
	if cred := sealedCred(t, srv, at2); cred.UpstreamRefresh != "ent-refresh-2" {
		t.Fatalf("the remade wrapper sealed upstream refresh %q, want the rotated ent-refresh-2", cred.UpstreamRefresh)
	}
	if len(idp.refreshes) != 1 {
		t.Fatalf("the IdP saw %d refresh grants, want 1", len(idp.refreshes))
	}
	if got := idp.refreshes[0].Get("refresh_token"); got != "ent-refresh-1" {
		t.Errorf("upstream refresh spent %q, want ent-refresh-1", got)
	}
	if sc := idp.refreshes[0].Get("scope"); !strings.Contains(sc, "offline_access") {
		t.Errorf("upstream refresh scope = %q, want it to keep offline_access (Entra only rotates RTs for a scope that asks)", sc)
	}

	// And the cycle after that: the chain holds across rotations.
	resp3 := refreshTokenGrant(t, srv, rt2)
	at3, _ := resp3["access_token"].(string)
	if cred := sealedCred(t, srv, at3); cred.UpstreamToken != "ent-access-3" {
		t.Fatalf("second remade wrapper carries %q, want ent-access-3", cred.UpstreamToken)
	}
}

// Without an upstream refresh token — the record's scopes never asked for
// offline_access — the remade wrapper seals the SAME upstream access token
// again. The wrapper keeps refreshing quietly while the sealed credential
// ages to its 60-90 minute death; no error names it until the upstream
// starts refusing it.
func TestWrappedTokenWithoutUpstreamRefreshRewrapsSameToken(t *testing.T) {
	srv := newTestServer(t)
	idp := newFakeEntraIdP(t, true)
	entraGate(t, srv, idp, "Sites.ReadWrite.All User.Read")

	resp := mcpClientLogin(t, srv)
	rt1, _ := resp["refresh_token"].(string)
	if rt1 == "" {
		t.Fatal("the client still gets a Fresh Breath refresh token even when the upstream issued none")
	}
	at1, _ := resp["access_token"].(string)

	// The wrapper refreshes fine — nothing upstream is consulted.
	resp2 := refreshTokenGrant(t, srv, rt1)
	at2, _ := resp2["access_token"].(string)
	if len(idp.refreshes) != 0 {
		t.Fatalf("the IdP saw %d refresh grants, want none — there is no sealed refresh token to spend", len(idp.refreshes))
	}
	if cred := sealedCred(t, srv, at2); cred.UpstreamToken != "ent-access-1" {
		t.Fatalf("the remade wrapper carries %q, want the same ent-access-1", cred.UpstreamToken)
	}
	if cred := sealedCred(t, srv, at2); cred.UpstreamRefresh != "" {
		t.Errorf("the remade wrapper sealed an upstream refresh %q, want none", cred.UpstreamRefresh)
	}
	if at1 == at2 {
		t.Error("the wrapper itself was not remade")
	}
}

// A sealed upstream token that outlives the wrapper's next expiry rides
// on unchanged — no upstream call, the same token and refresh token
// sealed again. The upstream refresh is spent only by the cycle the
// token would die inside.
func TestWrappedTokenSkipsUpstreamRefreshWhileItLasts(t *testing.T) {
	srv := newTestServer(t)
	idp := newFakeEntraIdP(t, false)
	idp.expiresIn = 5400 // Entra's 90-minute token against a 15-minute wrapper
	rec := entraGate(t, srv, idp, "openid profile email offline_access Mail.ReadWrite")

	resp := mcpClientLogin(t, srv)
	rt1, _ := resp["refresh_token"].(string)
	at1, _ := resp["access_token"].(string)

	// Two 15-minute cycles pass; neither spends the Entra refresh token.
	resp2 := refreshTokenGrant(t, srv, rt1)
	rt2, _ := resp2["refresh_token"].(string)
	at2, _ := resp2["access_token"].(string)
	if len(idp.refreshes) != 0 {
		t.Fatalf("the IdP saw %d refresh grants, want none while its token outlives the wrapper (%v)", len(idp.refreshes), idp.refreshes)
	}
	if cred := sealedCred(t, srv, at2); cred.UpstreamToken != "ent-access-1" || cred.UpstreamRefresh != "ent-refresh-1" {
		t.Fatalf("the resealed wrapper carries %q / %q, want the same pair", cred.UpstreamToken, cred.UpstreamRefresh)
	}
	if cred := sealedCred(t, srv, at2); cred.UpstreamExpiresAt <= time.Now().Unix() {
		t.Errorf("the resealed wrapper lost the upstream expiry: %d", cred.UpstreamExpiresAt)
	}
	if at1 == at2 {
		t.Error("the wrapper itself was not remade")
	}
	if rt2 == "" || rt2 == rt1 {
		t.Error("the client's own refresh token did not rotate")
	}

	// A third cycle would still skip; prove the boundary from the leg
	// instead of waiting out the clock. refreshLegs answers directly.
	claims, err := srv.verifyFreshbreathToken(at2)
	if err != nil {
		t.Fatal(err)
	}
	leg := upstreamRefreshLeg{
		AuthID: rec.ID, AccessToken: "ent-access-1", RefreshToken: "ent-refresh-1",
		TokenURL: idp.tokenURL(), Scopes: "offline_access",
	}
	// Unknown expiry: nothing to lean on, so the refresh token is spent.
	if _, _, err := srv.oauthSrv.refreshLegs(context.Background(), &freshbreathRefreshData{
		Subject: claims.Subject, AuthID: rec.ID,
		Upstreams: map[string]upstreamRefreshLeg{"entra": leg},
	}); err != nil {
		t.Fatal(err)
	}
	if n := len(idp.refreshes); n != 1 {
		t.Fatalf("an unknown-expiry leg saw %d upstream refreshes, want 1", n)
	}
	idp.refreshes = nil

	// A token that dies inside the coming cycle: the refresh token is
	// spent, and the remade leg carries the rotated pair with the new
	// expiry stamped from the response.
	leg.ExpiresAt = time.Now().Add(5 * time.Minute).Unix()
	_, rd, err := srv.oauthSrv.refreshLegs(context.Background(), &freshbreathRefreshData{
		Subject: claims.Subject, AuthID: rec.ID,
		Upstreams: map[string]upstreamRefreshLeg{"entra": leg},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(idp.refreshes); n != 1 {
		t.Fatalf("a dying token saw %d upstream refreshes, want 1", n)
	}
	if got := idp.refreshes[0].Get("refresh_token"); got != "ent-refresh-1" {
		t.Errorf("the dying cycle spent %q, want ent-refresh-1", got)
	}
	next := rd.Upstreams["entra"]
	if next.AccessToken != "ent-access-3" || next.RefreshToken != "ent-refresh-3" {
		t.Fatalf("the remade leg carries %q / %q, want the rotated pair", next.AccessToken, next.RefreshToken)
	}
	if next.ExpiresAt <= time.Now().Unix() || next.ExpiresAt > time.Now().Add(2*time.Hour).Unix() {
		t.Errorf("the remade leg expires_at = %d, want it stamped from the response's expires_in", next.ExpiresAt)
	}

	// A token with an hour left: skipped, the leg untouched.
	idp.refreshes = nil
	leg.ExpiresAt = time.Now().Add(time.Hour).Unix()
	_, rd, err = srv.oauthSrv.refreshLegs(context.Background(), &freshbreathRefreshData{
		Subject: claims.Subject, AuthID: rec.ID,
		Upstreams: map[string]upstreamRefreshLeg{"entra": leg},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(idp.refreshes); n != 0 {
		t.Fatalf("an hour-left token saw %d upstream refreshes, want none", n)
	}
	if next := rd.Upstreams["entra"]; next != leg {
		t.Fatalf("the skipped leg changed: %+v, want it carried as-is", next)
	}
}
