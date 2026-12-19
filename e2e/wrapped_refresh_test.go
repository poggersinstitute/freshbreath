//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

// ── The wrapped token's refresh, through the real stack ──────────────
//
// The app page's own session, a real Chromium holding real cookies, and
// the fake provider's token endpoint. Two behaviors from the wrapped
// token commits: fat upstream tokens must not push the refresh cookie
// past the browser's silent 4096-byte limit (the parts land instead —
// and the browser itself is the enforcer here), and a wrapper refresh
// must re-seal an upstream token that outlives the cycle without
// spending it — rotating the one that would die inside it.

// wrappedRefreshApp wires the standard shape both tests drive: an app
// behind a GitHub login, with a virtual GitHub service the page signs
// in to.
func wrappedRefreshApp(t *testing.T, gh *fakeGitHub) (*freshbreath, app, service, int64) {
	t.Helper()
	fb := startFreshbreath(t)
	gate := githubAuth(fb, gh)
	svc := githubVirtual(t, fb, gh, gate)
	a := fb.createApp("e2e-wrapped-refresh", gate, testdata(t, "app.html", nil), svc)
	fb.createUser("Octo", githubUser["email"].(string), "Member")
	return fb, a, svc, gate
}

// wrappedRefreshResult is what the page scenario reports back: whether
// each forced session refresh re-issued the wrapper, which record the
// session is under, and that the resealed credential still serves.
type wrappedRefreshResult struct {
	Rotated [2]bool        `json:"rotated"`
	AuthID  int64          `json:"authID"`
	User    map[string]any `json:"user"`
}

// driveWrappedRefresh signs in through the service (one GitHub popup),
// forces two session refreshes — the browser's HttpOnly cookies carry
// the refresh token, so this spends exactly what the wrapper spends —
// and calls a tool on the resealed credential. The browser stays alive
// so the caller can inspect the jar.
func driveWrappedRefresh(t *testing.T, fb *freshbreath, a app, svc service) (wrappedRefreshResult, context.Context) {
	t.Helper()
	browser := newBrowser(t)
	raw := runScenario(t, browser, fb.URL+a.Route, "refresh", map[string]string{"service": svc.URL})

	var got wrappedRefreshResult
	json.Unmarshal(raw, &got)
	if !got.Rotated[0] || !got.Rotated[1] {
		t.Errorf("wrapper rotations = %v, want both refreshes to re-issue", got.Rotated)
	}
	if got.User["login"] != githubUser["login"] {
		t.Errorf("whoami on the resealed credential = %v, want the fixture user", got.User)
	}
	return got, browser
}

// A fat token pair — Entra-shaped sizes — pushes the sealed refresh
// payload past the browser's 4096-byte cookie limit. The parts must land
// in Chromium's jar under the limit, on the record's own refresh path,
// and carry both rotations; and because the hour-long upstream token
// outlives every 15-minute wrapper, neither refresh may spend it.
func TestWrappedRefreshCookiePartsThroughTheBrowser(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.accessLen = 2100
	gh.refreshLen = 900
	fb, a, svc, gate := wrappedRefreshApp(t, gh)

	_, browser := driveWrappedRefresh(t, fb, a, svc)
	if n := gh.RefreshGrants(); n != 0 {
		t.Errorf("upstream refresh grants = %d, want 0 while the hour-long token outlives the wrapper", n)
	}
	if n := gh.Logins(); n != 1 {
		t.Errorf("GitHub logins = %d, want the one sign-in", n)
	}

	// The jar as Chromium itself kept it: no monolithic refresh_token a
	// 4096-drop would have eaten, parts under the limit on the record's
	// own refresh path.
	cookies, err := chromedp.Run(browser, chromedp.Action[[]*network.Cookie](
		func(ctx context.Context, tgt *chromedp.Target) ([]*network.Cookie, error) {
			var res network.GetCookiesResult
			// Cookies for the refresh route itself: the parts are path-scoped
			// to it, so asking for the app page would filter them out — the
			// same scoping that keeps them off every other request.
			refreshURL := fb.URL + "/oauth/token/" + strconv.FormatInt(gate, 10)
			if err := tgt.Call(ctx, network.GetCookies.Method,
				network.GetCookiesParams{URLs: []string{refreshURL}}, &res); err != nil {
				return nil, err
			}
			return res.Cookies, nil
		}))
	if err != nil {
		t.Fatalf("read the cookie jar: %v", err)
	}
	wantPath := "/oauth/token/" + strconv.FormatInt(gate, 10)
	parts := 0
	for _, c := range cookies {
		switch {
		case c.Name == "refresh_token":
			t.Errorf("a monolithic refresh_token cookie survived in the jar: %d bytes", c.Size)
		case strings.HasPrefix(c.Name, "refresh_token_"):
			parts++
			if c.Size > 4096 {
				t.Errorf("part %s is %d bytes, over the browser limit", c.Name, c.Size)
			}
			if c.Path != wantPath {
				t.Errorf("part %s path = %q, want %q", c.Name, c.Path, wantPath)
			}
			if !c.HTTPOnly || c.SameSite != network.CookieSameSiteStrict {
				t.Errorf("part %s: httpOnly=%v sameSite=%v, want HttpOnly Strict", c.Name, c.HTTPOnly, c.SameSite)
			}
		}
	}
	if parts < 2 {
		t.Errorf("refresh cookie parts = %d, want the fat token chunked", parts)
	}
}

// A five-minute upstream token dies inside the wrapper's 15-minute
// cycle, so every wrapper refresh spends the sealed refresh token
// upstream — and the resealed credential the page then uses is the
// rotated one, which the fake validates.
func TestWrappedRefreshRotatesShortLivedUpstream(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.expiresIn = 300 // dies well inside the coming cycle
	fb, a, svc, gate := wrappedRefreshApp(t, gh)

	got, _ := driveWrappedRefresh(t, fb, a, svc)
	if n := gh.RefreshGrants(); n != 2 {
		t.Errorf("upstream refresh grants = %d, want each of the two cycles to rotate", n)
	}
	if n := gh.Logins(); n != 1 {
		t.Errorf("GitHub logins = %d, want the one sign-in", n)
	}
	if got.AuthID != gate {
		t.Errorf("session authID = %d, want the gate record %d", got.AuthID, gate)
	}
}
