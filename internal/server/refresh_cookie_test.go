package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"poggers.institute/freshbreath/internal/db"
)

// ── The refresh cookie under the browser's 4096-byte limit ──────────
//
// Browsers silently drop a Set-Cookie over 4096 bytes — no error, no log
// — and a wrapped session sealing fat upstream tokens sails past that:
// an Entra access token plus its refresh token, base64'd twice inside
// the refresh JWT, is over 6KB. The cookie chunks instead: parts named
// refresh_token_0…, each under the limit, all sharing the record's own
// /oauth/token/{authID} path so they ride only on the endpoint that
// spends them. A token that fits stays the single cookie it always was.

// fatRefreshLegs builds upstream legs the size of real Entra material.
func fatRefreshLegs(recID int64, legs int) map[string]upstreamRefreshLeg {
	ups := map[string]upstreamRefreshLeg{}
	for i := 0; i < legs; i++ {
		ups["entra"+strconv.Itoa(i)] = upstreamRefreshLeg{
			AuthID:       recID,
			RefreshToken: strings.Repeat("R", 900),
			AccessToken:  strings.Repeat("A", 2100),
			TokenURL:     "https://login.microsoftonline.com/tenant/oauth2/v2.0/token",
			Scopes:       "openid profile email offline_access Mail.ReadWrite",
			ExpiresAt:    time.Now().Add(time.Hour).Unix(),
		}
	}
	return ups
}

// cookieRecorder runs makeRefreshCookie over a request that presents the
// cookies the browser already holds (extra, in "a=b" form).
func cookieRecorder(t *testing.T, srv *Server, data freshbreathRefreshData, presented ...string) (*httptest.ResponseRecorder, *http.Request, string) {
	t.Helper()
	req := httptest.NewRequest("POST", "/oauth/token/"+strconv.FormatInt(data.AuthID, 10), nil)
	if len(presented) > 0 {
		req.Header.Set("Cookie", strings.Join(presented, "; "))
	}
	rr := httptest.NewRecorder()
	rt, err := srv.makeRefreshCookie(rr, req, data)
	if err != nil {
		t.Fatalf("makeRefreshCookie: %v", err)
	}
	return rr, req, rt
}

func recorderCookies(rr *httptest.ResponseRecorder) []*http.Cookie {
	return rr.Result().Cookies()
}

// A refresh token that fits a cookie stays one cookie, exactly as before.
func TestRefreshCookieSingleWhenItFits(t *testing.T) {
	srv := newTestServer(t)
	data := freshbreathRefreshData{Subject: "frbr:3", UserEmail: "j@example.com", AuthID: 8, FamilyID: "fam", JTI: strings.Repeat("a", 32)}

	rr, _, rt := cookieRecorder(t, srv, data)
	cookies := recorderCookies(rr)
	if len(cookies) != 1 || cookies[0].Name != "refresh_token" {
		t.Fatalf("cookies = %v, want the one refresh_token cookie", cookies)
	}
	if cookies[0].Value != rt || cookies[0].Path != "/oauth/token/8" || cookies[0].MaxAge != int(refreshTokenTTL.Seconds()) {
		t.Errorf("cookie = %+v, want the minted token on the record path", cookies[0])
	}
}

// A fat one chunks: every part under the browser limit, part 0 naming
// the count, the join reproducing the token — and the plain
// refresh_token cookie explicitly deleted so it can't shadow the parts.
func TestRefreshCookiePartsWhenFat(t *testing.T) {
	srv := newTestServer(t)
	rec := newAuthRecord(t, srv, "Microsoft", db.AuthOAuth2, db.AuthDescriptor{Provider: "entra"})
	data := freshbreathRefreshData{
		Subject: "frbr:3", UserEmail: "j@example.com", AuthID: rec.ID,
		Upstreams: fatRefreshLegs(rec.ID, 1), FamilyID: "fam", JTI: strings.Repeat("a", 32),
	}

	rr, _, rt := cookieRecorder(t, srv, data)
	if len(rt) <= refreshCookieChunk {
		t.Fatalf("test setup: token is %d bytes, want one too fat for a cookie", len(rt))
	}
	cookies := recorderCookies(rr)
	var parts []*http.Cookie
	for _, c := range cookies {
		if c.Name == "refresh_token" {
			if c.Value != "" || c.MaxAge >= 0 {
				t.Errorf("the plain refresh_token cookie should be deleted, got %+v", c)
			}
			continue
		}
		parts = append(parts, c)
	}
	if len(parts) < 2 {
		t.Fatalf("parts = %d, want the fat token chunked", len(parts))
	}
	for i, c := range parts {
		if c.Name != refreshCookiePartPrefix+strconv.Itoa(i) {
			t.Errorf("part %d name = %q", i, c.Name)
		}
		if len(c.Name)+len(c.Value) > 4096 {
			t.Errorf("part %d is %d bytes over the 4096 limit", i, len(c.Name)+len(c.Value))
		}
		if c.Path != "/oauth/token/"+strconv.FormatInt(rec.ID, 10) || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
			t.Errorf("part %d attributes = %+v, want the record path, HttpOnly, Strict", i, c)
		}
	}
	var join strings.Builder
	for i, c := range parts {
		n, idx, chunk, ok := parseRefreshPart(c.Value)
		if !ok || n != len(parts) || idx != i {
			t.Fatalf("part %d value %q does not name the set", i, c.Value[:24])
		}
		join.WriteString(chunk)
	}
	if join.String() != rt {
		t.Error("joining the parts does not reproduce the minted token")
	}

	// The reader agrees, straight from a request's Cookie header.
	var presented []string
	for _, c := range parts {
		presented = append(presented, c.Name+"="+c.Value)
	}
	req := httptest.NewRequest("POST", "/oauth/token/8", nil)
	req.Header.Set("Cookie", strings.Join(presented, "; "))
	if got := refreshTokenFromRequest(req); got != rt {
		t.Error("refreshTokenFromRequest did not rejoin the parts")
	}

	// A missing middle part reads as no token at all; a stale surplus
	// part from an older, fatter rotation is inert.
	presented[1] = "x=1"
	req.Header.Set("Cookie", strings.Join(presented, "; "))
	if got := refreshTokenFromRequest(req); got != "" {
		t.Errorf("dropping a middle part yielded %d bytes, want nothing", len(got))
	}
	presented[1] = parts[1].Name + "=" + parts[1].Value
	stale := parts[len(parts)-1].Name + "=v2.99.99." + strings.Repeat("Z", 100)
	req.Header.Set("Cookie", strings.Join(append(presented, stale), "; "))
	if got := refreshTokenFromRequest(req); got != rt {
		t.Errorf("a stale surplus part corrupted the join (got %d bytes)", len(got))
	}
}

// The whole grant, on the cookie path, with a fat token: the parts ride
// in on /oauth/token/{authID}, the rotation answers 200, and the new
// parts it sets are each under the limit too. The fat upstream leg would
// die within the hour, so the morning's skip-reseal carries it without
// an upstream call — no IdP needed here.
func TestFatRefreshCookieRoundTripThroughTheGrant(t *testing.T) {
	srv := newTestServer(t)
	user, err := srv.store.CreateUser("Fat User", "fat@example.com", "Member", "Active")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	subject := subjectForUser(user)
	rec := newAuthRecord(t, srv, "Microsoft", db.AuthOAuth2, db.AuthDescriptor{Provider: "entra"})
	nonce := createApp(t, srv, "fat-app")
	setAppGate(t, srv, nonce, rec.ID)

	jti := strings.Repeat("b", 32)
	famID := createRefreshFamily(t, srv.store, subject, rec.ID, jti)
	data := freshbreathRefreshData{
		Subject: subject, UserEmail: user.Email, AuthID: rec.ID,
		Upstreams: fatRefreshLegs(rec.ID, 1), FamilyID: famID, JTI: jti,
	}
	rr, _, _ := cookieRecorder(t, srv, data)
	var presented []string
	for _, c := range recorderCookies(rr) {
		if c.Value != "" || c.MaxAge >= 0 {
			presented = append(presented, c.Name+"="+c.Value)
		}
	}

	form := url.Values{"grant_type": {"refresh_token"}}
	req := httptest.NewRequest("POST", "/oauth/token/"+strconv.FormatInt(rec.ID, 10), strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", strings.Join(presented, "; "))
	req.Header.Set("X-App-Nonce", nonce)
	res := httptest.NewRecorder()
	srv.ServeHTTP(res, req)

	if res.Code != 200 {
		t.Fatalf("refresh status = %d, body = %s", res.Code, res.Body.String())
	}
	var newParts int
	for _, c := range res.Result().Cookies() {
		if strings.HasPrefix(c.Name, refreshCookiePartPrefix) && c.MaxAge >= 0 {
			newParts++
			if len(c.Name)+len(c.Value) > 4096 {
				t.Errorf("rotated part %s is %d bytes over the limit", c.Name, len(c.Name)+len(c.Value))
			}
		}
	}
	if newParts < 2 {
		t.Errorf("rotation set %d parts, want the fat pair again", newParts)
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(res.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if resp["access_token"] == nil || resp["refresh_token"] != nil {
		t.Errorf("cookie-path body = %v, want the access token and no refresh copy", resp)
	}
}

// The sizes that made this necessary, as a standing regression: identity
// sessions and small legs stay one cookie; wrapped Entra-shaped
// material chunks; no part ever crosses the limit.
func TestRefreshCookieSizeRegression(t *testing.T) {
	srv := newTestServer(t)
	rec := newAuthRecord(t, srv, "Microsoft", db.AuthOAuth2, db.AuthDescriptor{Provider: "entra"})
	base := freshbreathRefreshData{Subject: "frbr:3", UserEmail: "j@example.com", AuthID: rec.ID, FamilyID: "fam", JTI: strings.Repeat("a", 32)}

	cases := []struct {
		name string
		data freshbreathRefreshData
		min  int // fewest parts that can hold it
	}{
		{"identity session", base, 1},
		{"one leg, RT only", func() freshbreathRefreshData {
			d := base
			d.Upstreams = map[string]upstreamRefreshLeg{"entra": {AuthID: rec.ID, RefreshToken: strings.Repeat("R", 900), TokenURL: "https://login.microsoftonline.com/t/oauth2/v2.0/token"}}
			return d
		}(), 1},
		{"one leg, RT+AT", func() freshbreathRefreshData {
			d := base
			d.Upstreams = fatRefreshLegs(rec.ID, 1)
			return d
		}(), 2},
		{"two legs, RT+AT each", func() freshbreathRefreshData {
			d := base
			d.Upstreams = fatRefreshLegs(rec.ID, 2)
			return d
		}(), 3},
	}
	for _, c := range cases {
		rr, _, _ := cookieRecorder(t, srv, c.data)
		var parts int
		for _, ck := range recorderCookies(rr) {
			if ck.MaxAge < 0 && ck.Value == "" {
				continue // the deleted plain-cookie marker
			}
			if ck.Name == "refresh_token" || strings.HasPrefix(ck.Name, refreshCookiePartPrefix) {
				parts++
				if len(ck.Name)+len(ck.Value) > 4096 {
					t.Errorf("%s: cookie %s is %d bytes, over the browser limit", c.name, ck.Name, len(ck.Name)+len(ck.Value))
				}
			}
		}
		if parts < c.min {
			t.Errorf("%s: %d cookie(s), want at least %d", c.name, parts, c.min)
		}
		t.Logf("%-22s %d cookie(s)", c.name, parts)
	}
}
