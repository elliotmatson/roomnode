package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

// raw sends a request with full control over headers and body.
func (h *harness) raw(method, path, ctype string, body io.Reader, hdr ...string) (*http.Response, string) {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.ts.URL+path, body)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func jsonBody(v any) io.Reader {
	b, _ := json.Marshal(v)
	return bytes.NewReader(b)
}

// Finding 1: the admin API takes the cookie only with an Origin check and
// the CSRF header, and only JSON bodies.
func TestAPICookieNeedsCSRF(t *testing.T) {
	h := newHarness(t)
	cookie := "roomnode_admin=" + h.admin
	csrf := session{token: h.admin}.CSRF()
	rel := release{Version: "1", BundleURL: "https://x/b"}

	cases := []struct {
		name  string
		ctype string
		hdr   []string
		want  int
	}{
		{"cookie, no CSRF header", "application/json", []string{"Cookie", cookie}, 403},
		{"cookie, text/plain", "text/plain", []string{"Cookie", cookie, "X-CSRF-Token", csrf}, 415},
		{"cookie, cross-site origin", "application/json", []string{"Cookie", cookie, "X-CSRF-Token", csrf, "Origin", "https://other.tail1.ts.net"}, 403},
		{"cookie, wrong CSRF", "application/json", []string{"Cookie", cookie, "X-CSRF-Token", "nope"}, 403},
		{"cookie, same origin, CSRF", "application/json", []string{"Cookie", cookie, "X-CSRF-Token", csrf, "Origin", h.ts.URL}, 201},
		{"bearer, text/plain", "text/plain", []string{"Authorization", "Bearer " + h.admin}, 415},
		{"bearer, JSON", "application/json; charset=utf-8", []string{"Authorization", "Bearer " + h.admin}, 201},
	}
	for _, tc := range cases {
		resp, body := h.raw("POST", "/api/v1/releases", tc.ctype, jsonBody(rel), tc.hdr...)
		if resp.StatusCode != tc.want {
			t.Errorf("%s: %d %s", tc.name, resp.StatusCode, body)
		}
	}
	// Reads with the cookie need nothing extra.
	if resp, _ := h.raw("GET", "/api/v1/releases", "", nil, "Cookie", cookie); resp.StatusCode != 200 {
		t.Errorf("cookie GET: %d", resp.StatusCode)
	}
	// Device endpoints want JSON too.
	er := h.enroll(h.token(false))
	if resp, _ := h.raw("POST", "/api/v1/device/heartbeat", "text/plain", strings.NewReader(`{}`), "Authorization", "Bearer "+er.APIKey); resp.StatusCode != 415 {
		t.Errorf("text/plain heartbeat: %d", resp.StatusCode)
	}
}

func (h *harness) upload(name, ctype string, data []byte) {
	h.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	hdr := make(map[string][]string)
	hdr["Content-Disposition"] = []string{fmt.Sprintf(`form-data; name="file"; filename=%q`, name)}
	hdr["Content-Type"] = []string{ctype}
	fw, _ := mw.CreatePart(hdr)
	fw.Write(data)
	mw.WriteField("name", name)
	mw.Close()
	resp, body := h.raw("POST", "/api/v1/content", mw.FormDataContentType(), &buf, "Authorization", "Bearer "+h.admin)
	if resp.StatusCode != 201 {
		h.t.Fatalf("upload %s: %d %s", name, resp.StatusCode, body)
	}
}

// Finding 2 and 15: hosted content can't run script on this site, and
// awkward names still work.
func TestContentServedSafely(t *testing.T) {
	h := newHarness(t)
	h.upload("evil.html", "text/html", []byte("<script>alert(1)</script>"))
	h.upload("pic #1?.png", "image/png", []byte("\x89PNG fake"))
	h.upload("index.html", "text/html", []byte("<p>hi</p>"))

	resp, _ := h.raw("GET", "/content/evil.html", "", nil, "Authorization", "Bearer "+h.admin)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Security-Policy") != "sandbox; default-src 'none'" ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("html served as: %d %v", resp.StatusCode, resp.Header)
	}
	var list []contentInfo
	h.do("GET", "/api/v1/content", h.admin, nil, 200, &list)
	var picURL string
	for _, c := range list {
		if c.Name == "pic #1?.png" {
			picURL = c.URL
		}
	}
	if picURL != "/content/pic%20%231%3F.png" {
		t.Fatalf("url = %q", picURL)
	}
	resp, body := h.raw("GET", picURL, "", nil, "Authorization", "Bearer "+h.admin)
	if resp.StatusCode != 200 || body != "\x89PNG fake" || resp.Header.Get("Content-Disposition") != "" || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("png: %d %q %v", resp.StatusCode, body, resp.Header)
	}
	// ServeFile used to redirect any .../index.html.
	resp, body = h.raw("GET", "/content/index.html", "", nil, "Authorization", "Bearer "+h.admin)
	if resp.StatusCode != 200 || body != "<p>hi</p>" {
		t.Fatalf("index.html: %d %q", resp.StatusCode, body)
	}
	// The UI page links the escaped URL.
	_, page := h.ui("GET", "/ui/content", nil, false)
	if !strings.Contains(page, `href="/content/pic%20%231%3F.png"`) {
		t.Errorf("content page link not escaped")
	}
}

// Finding 3: anonymous login posts are capped, and the UI caps forms before
// the CSRF check parses them.
func TestBodyCaps(t *testing.T) {
	h := newHarness(t)
	big := "password=" + strings.Repeat("x", 200<<10)
	resp, _ := h.raw("POST", "/ui/login", "application/x-www-form-urlencoded", strings.NewReader(big))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized login: %d", resp.StatusCode)
	}
	resp, _ = h.raw("POST", "/api/v1/login", "application/json", strings.NewReader(`{"password":"`+strings.Repeat("x", 200<<10)+`"}`))
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized API login: %d", resp.StatusCode)
	}
	huge := url.Values{"label": {strings.Repeat("x", 5<<20)}, "csrf": {session{token: h.admin}.CSRF()}}
	resp, _ = h.raw("POST", "/ui/tokens", "application/x-www-form-urlencoded", strings.NewReader(huge.Encode()), "Cookie", "roomnode_admin="+h.admin)
	if resp.StatusCode < 400 {
		t.Fatalf("oversized UI form accepted: %d", resp.StatusCode)
	}
}

// Finding 4: growing delays per client, the client taken from
// X-Forwarded-For only behind a trusted proxy.
func TestThrottleGrowingDelay(t *testing.T) {
	now := time.Unix(1000, 0)
	clock := func() time.Time { return now }
	g := newLoginGuard(clock)
	for i := range 3 {
		if d := g.wait("a"); d != 0 {
			t.Fatalf("attempt %d delayed %v", i, d)
		}
		g.fail("a")
	}
	if d := g.wait("a"); d != 0 {
		t.Fatalf("3 failures should be free, got %v", d)
	}
	g.fail("a")
	if d := g.wait("a"); d != time.Second {
		t.Fatalf("4th failure: %v", d)
	}
	g.fail("a")
	if d := g.wait("a"); d != 2*time.Second {
		t.Fatalf("5th failure: %v", d)
	}
	for range 20 {
		g.fail("a")
	}
	if d := g.wait("a"); d != time.Minute {
		t.Fatalf("delay not capped: %v", d)
	}
	if d := g.wait("b"); d != 0 {
		t.Fatalf("other client delayed: %v", d)
	}
	now = now.Add(30 * time.Second)
	if d := g.wait("a"); d != 30*time.Second {
		t.Fatalf("delay doesn't count down: %v", d)
	}
	g.reset("a")
	if g.wait("a") != 0 {
		t.Fatal("reset didn't clear")
	}
	// A spray from many addresses slows everyone a little, never for long.
	for i := range 60 {
		g.fail(fmt.Sprint("ip", i))
	}
	if d := g.wait("fresh"); d <= 0 || d > 10*time.Second {
		t.Fatalf("global delay: %v", d)
	}
	if waitText(1500*time.Millisecond) != "2 seconds" || waitText(time.Second) != "a second" {
		t.Fatal(waitText(1500 * time.Millisecond))
	}
}

// Attempts racing in together can't all see a zero wait: each is counted
// when it starts, so no more get evaluated than one after another would.
func TestThrottleConcurrent(t *testing.T) {
	now := time.Unix(1000, 0)
	g := newLoginGuard(func() time.Time { return now })
	var wg sync.WaitGroup
	var mu sync.Mutex
	evaluated := 0
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if g.begin("a") == 0 {
				mu.Lock()
				evaluated++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if evaluated != 4 { // 3 free, then one per delay
		t.Fatalf("%d attempts evaluated at once", evaluated)
	}
	now = now.Add(time.Second)
	if g.begin("a") != 0 || g.begin("a") == 0 {
		t.Fatal("not one attempt per delay")
	}
	// A right password takes its attempt back from the fleet-wide count.
	before := g.global.keys[globalKey].fails
	if g.begin("b") != 0 {
		t.Fatal("other client delayed")
	}
	g.ok("b")
	if g.global.keys[globalKey].fails != before || g.perIP.keys["b"] != nil {
		t.Fatal("success still counted")
	}

	// Over HTTP: many wrong passwords at once from one address.
	h := newHarness(t)
	codes := make(chan int, 30)
	for range 30 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("POST", h.ts.URL+"/api/v1/login", strings.NewReader(`{"password":"wrong"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Forwarded-For", "100.64.0.77")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				codes <- 0
				return
			}
			resp.Body.Close()
			codes <- resp.StatusCode
		}()
	}
	wg.Wait()
	close(codes)
	n := 0
	for c := range codes {
		switch c {
		case http.StatusUnauthorized:
			n++
		case http.StatusTooManyRequests:
		default:
			t.Errorf("login: %d", c)
		}
	}
	if n < 4 || n > 5 { // 5 only if the test took over a second
		t.Fatalf("%d of 30 concurrent guesses checked", n)
	}
}

func TestClientIP(t *testing.T) {
	def := &Server{trusted: defaultTrustedProxies}
	none, _ := ParseTrustedProxies("none")
	strict := &Server{trusted: none}
	custom, err := ParseTrustedProxies("203.0.113.0/24, 198.51.100.7")
	if err != nil || len(custom) != 2 {
		t.Fatal(custom, err)
	}
	cus := &Server{trusted: custom}
	if p, _ := ParseTrustedProxies(""); p != nil {
		t.Fatal("empty should mean defaults")
	}
	if _, err := ParseTrustedProxies("nonsense"); err == nil {
		t.Fatal("bad entry accepted")
	}
	cases := []struct {
		s      *Server
		remote string
		xff    string
		want   string
	}{
		{def, "172.18.0.5:1234", "100.101.1.2", "100.101.1.2"},           // tsdproxy on the Docker network
		{def, "172.18.0.5:1234", "6.6.6.6, 100.101.1.2", "100.101.1.2"},  // left part is client-supplied
		{def, "172.18.0.5:1234", "100.101.1.2, 10.0.0.9", "100.101.1.2"}, // skip trusted hops
		{def, "100.101.1.2:1234", "6.6.6.6", "100.101.1.2"},              // a tailnet client is not a proxy
		{def, "8.8.8.8:1234", "1.2.3.4", "8.8.8.8"},                      // untrusted peer
		{def, "127.0.0.1:1234", "", "127.0.0.1"},                         // no header
		{def, "127.0.0.1:1234", "garbage", "127.0.0.1"},                  // unreadable
		{strict, "127.0.0.1:1234", "1.2.3.4", "127.0.0.1"},               // "none"
		{cus, "198.51.100.7:1", "9.9.9.9", "9.9.9.9"},                    // custom single address
		{cus, "172.18.0.5:1", "9.9.9.9", "172.18.0.5"},                   // defaults replaced
		{def, "[::1]:1", "2001:db8::1", "2001:db8::1"},                   // IPv6
		{def, "[::ffff:127.0.0.1]:1", "1.2.3.4", "1.2.3.4"},              // mapped loopback
	}
	for _, tc := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.remote
		if tc.xff != "" {
			r.Header.Set("X-Forwarded-For", tc.xff)
		}
		if got := tc.s.clientIP(r); got != tc.want {
			t.Errorf("%s via %q: got %s want %s", tc.remote, tc.xff, got, tc.want)
		}
	}
}

// Behind a proxy, one guesser doesn't lock out the real admin.
func TestLoginThrottleIsPerClient(t *testing.T) {
	h := newHarness(t) // httptest clients come from 127.0.0.1, a trusted proxy by default
	try := func(ip, pw string) int {
		resp, _ := h.raw("POST", "/ui/login", "application/x-www-form-urlencoded", strings.NewReader("password="+pw), "X-Forwarded-For", ip)
		return resp.StatusCode
	}
	for range 4 {
		if c := try("100.64.0.66", "wrong"); c != http.StatusUnauthorized {
			t.Fatalf("wrong password: %d", c)
		}
	}
	if c := try("100.64.0.66", "hunter2"); c != http.StatusTooManyRequests {
		t.Fatalf("guesser not slowed: %d", c)
	}
	if c := try("100.64.0.10", "hunter2"); c != http.StatusSeeOther {
		t.Fatalf("real admin locked out: %d", c)
	}
}

// Finding 4 (SSO): the sign-in state lives in a signed cookie, so there is
// no table to fill, and a forged or stale cookie is refused.
func TestOIDCStateCookie(t *testing.T) {
	now := time.Unix(5000, 0)
	o, err := newOIDC(OIDCConfig{Issuer: "https://i", ClientID: "c", RedirectURL: "https://o/cb", AllowAll: true}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	v := o.sealState(oidcState{State: "s1", Nonce: "n", Verifier: "v", Next: "/ui/x", Expires: now.Add(time.Minute).Unix()})
	st, ok := o.openState(v)
	if !ok || st.State != "s1" || st.Next != "/ui/x" {
		t.Fatalf("round trip: %+v %v", st, ok)
	}
	p, sig, _ := strings.Cut(v, ".")
	forged, _ := json.Marshal(oidcState{State: "s1", Next: "//evil", Expires: now.Add(time.Hour).Unix()})
	for name, bad := range map[string]string{
		"tampered payload": strings.Replace(p, p[:4], "AAAA", 1) + "." + sig,
		"forged":           base64.RawURLEncoding.EncodeToString(forged) + "." + sig,
		"no signature":     p,
		"garbage":          "x.y",
	} {
		if _, ok := o.openState(bad); ok {
			t.Errorf("%s accepted", name)
		}
	}
	now = now.Add(2 * time.Minute)
	if _, ok := o.openState(v); ok {
		t.Error("expired state accepted")
	}
	// Another instance (or a restart) has another key.
	o2, _ := newOIDC(OIDCConfig{Issuer: "https://i", ClientID: "c", RedirectURL: "https://o/cb", AllowAll: true}, func() time.Time { return now })
	if _, ok := o2.openState(v); ok {
		t.Error("state from another key accepted")
	}
}

// Many sign-ins in progress (or anonymous starts) never block a new one.
func TestOIDCManyStarts(t *testing.T) {
	iss := newFakeIssuer(t)
	_, ts := newSSOHarness(t, iss, OIDCConfig{AllowedDomains: []string{"example.org"}})
	iss.claims = map[string]any{"email": "ana@example.org", "email_verified": true}
	nc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for range 1200 {
		resp, err := nc.Get(ts.URL + "/ui/auth/start")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("start: %d", resp.StatusCode)
		}
	}
	resp, body := get(t, browser(), ts.URL+"/ui/auth/start?next=/ui/tags")
	if resp.StatusCode != 200 || resp.Request.URL.Path != "/ui/tags" {
		t.Fatalf("sign-in after many starts: %d %s %s", resp.StatusCode, resp.Request.URL, body)
	}
}

// Finding 11: the recorded user is a verified e-mail, else the subject.
func TestOIDCIdentity(t *testing.T) {
	o, _ := newOIDC(OIDCConfig{Issuer: "https://i", ClientID: "c", RedirectURL: "https://o/cb", AllowedDomains: []string{"example.org"}, AllowedGroups: []string{"av"}}, time.Now)
	id, err := o.authorize(map[string]any{"email": "a@example.org", "email_verified": true, "sub": "123"})
	if err != nil || id.User != "a@example.org" || id.Subject != "123" {
		t.Fatalf("%+v %v", id, err)
	}
	// Let in by group, but the e-mail isn't verified: it isn't the name.
	id, err = o.authorize(map[string]any{"email": "boss@example.org", "sub": "456", "groups": []any{"av"}})
	if err != nil || !strings.HasPrefix(id.User, "456") || !strings.Contains(id.User, "not verified") {
		t.Fatalf("%+v %v", id, err)
	}
	if _, err := o.authorize(map[string]any{"email": "a@example.org", "sub": "1"}); !errors.Is(err, ErrOIDCDenied) {
		t.Fatalf("missing email_verified passed the domain rule: %v", err)
	}
	o.cfg.SkipEmailVerified = true
	if _, err := o.authorize(map[string]any{"email": "a@example.org", "sub": "1"}); err != nil {
		t.Fatalf("opt-out: %v", err)
	}
	if _, err := o.authorize(map[string]any{"email": "a@example.org", "sub": "1", "email_verified": false}); !errors.Is(err, ErrOIDCDenied) {
		t.Fatalf("explicit false passed with the opt-out: %v", err)
	}
}

// Finding 9 and 13: only a device that was sent an update can report on
// it; devices that can't update are skipped; reporting the version counts
// as success; bundles must be https.
func TestRolloutSafety(t *testing.T) {
	h := newHarness(t)
	h.do("POST", "/api/v1/releases", h.admin, release{Version: "2.0", BundleURL: "http://plain/b"}, 400, nil)
	h.do("POST", "/api/v1/releases", h.admin, release{Version: "2.0", BundleURL: "file:///etc/passwd"}, 400, nil)
	h.do("POST", "/api/v1/releases", h.admin, release{Version: "2.0", BundleURL: "https://x/b", SHA256: "abc"}, 400, nil)
	var rel release
	h.do("POST", "/api/v1/releases", h.admin, release{Version: "2.0", BundleURL: "https://x/b"}, 201, &rel)
	tok := h.token(true, "g")
	a, b, plain := h.enroll(tok), h.enroll(tok), h.enroll(tok)
	outsider := h.enroll(h.token(false))
	var ro rollout
	h.do("POST", "/api/v1/rollouts", h.admin, map[string]any{"release_id": rel.ID, "group": "g", "stages": []int{100}, "failure_threshold": 0.01}, 201, &ro)

	hb := func(er fleetapi.EnrollResponse, body map[string]any) *fleetapi.Update {
		var resp fleetapi.HeartbeatResponse
		h.do("POST", "/api/v1/device/heartbeat", er.APIKey, body, 200, &resp)
		return resp.Update
	}
	img := func(ver, osver string) map[string]any {
		return map[string]any{"hostname": "n", "version": ver, "os_version": osver, "capabilities": []string{"os_update", "identify"}}
	}
	// No os_update capability: skipped, not failed.
	if u := hb(plain, map[string]any{"hostname": "n", "version": "1.0"}); u != nil {
		t.Fatal("device without os_update was offered an update")
	}
	// A device outside the rollout can't halt it.
	h.do("POST", "/api/v1/device/update/result", outsider.APIKey, fleetapi.UpdateResult{RolloutID: ro.ID, Success: false}, 409, nil)
	h.do("POST", "/api/v1/device/update/result", a.APIKey, fleetapi.UpdateResult{RolloutID: ro.ID, Success: false}, 409, nil) // not offered yet

	if u := hb(a, img("1.0", "1.0")); u == nil || u.BundleURL != "https://x/b" {
		t.Fatalf("update = %+v", u)
	}
	if u := hb(b, img("1.0", "1.0")); u == nil {
		t.Fatal("b not offered")
	}
	// a rebooted into 2.0 before its result went out: the heartbeat's OS
	// version settles it.
	if u := hb(a, img("1.0", "2.0")); u != nil {
		t.Fatal("update re-offered after installing it")
	}
	// A late duplicate result can't change it.
	h.do("POST", "/api/v1/device/update/result", a.APIKey, fleetapi.UpdateResult{RolloutID: ro.ID, Success: false}, 409, nil)

	var ros []rollout
	h.do("GET", "/api/v1/rollouts", h.admin, nil, 200, &ros)
	if ros[0].State != "active" || ros[0].Counts["succeeded"] != 1 || ros[0].Counts["skipped"] != 1 || ros[0].Counts["pending"] != 1 || ros[0].Counts["failed"] != 0 {
		t.Fatalf("rollout = %+v", ros[0])
	}
}

// Finding 10: tokens can be revoked (API and UI).
func TestTokenRevoke(t *testing.T) {
	h := newHarness(t)
	var ti tokenInfo
	h.do("POST", "/api/v1/enrollment-tokens", h.admin, tokenReq{Reusable: true}, 201, &ti)
	h.do("DELETE", "/api/v1/enrollment-tokens/"+fmt.Sprint(ti.ID), h.admin, nil, 204, nil)
	h.do("DELETE", "/api/v1/enrollment-tokens/"+fmt.Sprint(ti.ID), h.admin, nil, 404, nil)
	h.do("POST", "/api/v1/enroll", "", fleetapi.EnrollRequest{Token: ti.Token}, 403, nil)

	h.do("POST", "/api/v1/enrollment-tokens", h.admin, tokenReq{Reusable: true}, 201, &ti)
	resp, _ := h.ui("POST", fmt.Sprintf("/ui/tokens/%d/delete", ti.ID), url.Values{}, true)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("UI revoke: %d", resp.StatusCode)
	}
	h.do("POST", "/api/v1/enroll", "", fleetapi.EnrollRequest{Token: ti.Token}, 403, nil)
}

// Finding 12: a retried enrolment (same nonce) gets the same device, not a
// spent token, and only until the device first checks in.
func TestEnrollRetry(t *testing.T) {
	h := newHarness(t)
	tok := h.token(false)
	req := enrollRequest{EnrollRequest: fleetapi.EnrollRequest{Token: tok, Hostname: "nuc"}, Nonce: "0123456789abcdef0123"}
	var first, second fleetapi.EnrollResponse
	h.do("POST", "/api/v1/enroll", "", req, 200, &first)
	h.do("POST", "/api/v1/enroll", "", req, 200, &second)
	if first.DeviceID != second.DeviceID || first.APIKey == second.APIKey {
		t.Fatalf("retry: %+v %+v", first, second)
	}
	h.do("POST", "/api/v1/device/heartbeat", first.APIKey, fleetapi.Heartbeat{}, 401, nil) // replaced key
	h.do("POST", "/api/v1/enroll", "", enrollRequest{EnrollRequest: fleetapi.EnrollRequest{Token: tok}, Nonce: "another-nonce-0000000"}, 403, nil)
	h.do("POST", "/api/v1/device/heartbeat", second.APIKey, fleetapi.Heartbeat{}, 200, nil)
	h.do("POST", "/api/v1/enroll", "", req, 403, nil) // checked in: retry window closed
	h.do("POST", "/api/v1/enroll", "", enrollRequest{EnrollRequest: fleetapi.EnrollRequest{Token: h.token(false)}, Nonce: "short"}, 400, nil)
	var devs []fleetapi.Device
	h.do("GET", "/api/v1/devices", h.admin, nil, 200, &devs)
	if len(devs) != 1 {
		t.Fatalf("%d devices", len(devs))
	}
}

type failWriter struct{ h http.Header }

func (f *failWriter) Header() http.Header       { return f.h }
func (f *failWriter) WriteHeader(int)           {}
func (f *failWriter) Write([]byte) (int, error) { return 0, errors.New("connection reset") }

// Finding 14: a command counts as sent only once the poll answer is written.
func TestCommandsSentAfterWrite(t *testing.T) {
	h := newHarness(t)
	er := h.enroll(h.token(false))
	c, err := h.srv.EnqueueCommand(context.Background(), er.DeviceID, fleetapi.CmdRestart, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v1/device/commands?wait=0s", nil)
	r = r.WithContext(context.WithValue(r.Context(), deviceIDKey, er.DeviceID))
	h.srv.deviceCommands(&failWriter{h: http.Header{}}, r)
	got, _ := h.srv.loadCommand(context.Background(), c.ID)
	if got.State != "queued" {
		t.Fatalf("after a failed write: %s", got.State)
	}
	var poll fleetapi.CommandPoll
	h.do("GET", "/api/v1/device/commands?wait=0s", er.APIKey, nil, 200, &poll)
	if len(poll.Commands) != 1 || poll.Commands[0].ID != c.ID {
		t.Fatalf("redelivery: %+v", poll)
	}
	got, _ = h.srv.loadCommand(context.Background(), c.ID)
	if got.State != "sent" {
		t.Fatalf("after delivery: %s", got.State)
	}
	// Concurrent polls never both take a command.
	c2, _ := h.srv.EnqueueCommand(context.Background(), er.DeviceID, fleetapi.CmdPreview, nil, "test")
	var mu sync.Mutex
	seen := 0
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var p fleetapi.CommandPoll
			h.do("GET", "/api/v1/device/commands?wait=0s", er.APIKey, nil, 200, &p)
			mu.Lock()
			for _, x := range p.Commands {
				if x.ID == c2.ID {
					seen++
				}
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if seen != 1 {
		t.Fatalf("command delivered %d times", seen)
	}
}

// Finding 17: "sign out everywhere".
func TestSignOutEverywhere(t *testing.T) {
	h := newHarness(t)
	var other struct{ Token string }
	h.do("POST", "/api/v1/login", "", map[string]string{"password": "hunter2"}, 200, &other)
	resp, _ := h.ui("POST", "/ui/logout-all", url.Values{}, true)
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "error=signout") {
		t.Fatalf("logout-all: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	h.do("GET", "/api/v1/devices", h.admin, nil, 401, nil)
	h.do("GET", "/api/v1/devices", other.Token, nil, 401, nil)
	// New sign-ins work, and the old generation stays dead.
	var fresh struct{ Token string }
	h.do("POST", "/api/v1/login", "", map[string]string{"password": "hunter2"}, 200, &fresh)
	h.do("GET", "/api/v1/devices", fresh.Token, nil, 200, nil)
	h.do("POST", "/api/v1/sessions/revoke-all", fresh.Token, nil, 204, nil)
	h.do("GET", "/api/v1/devices", fresh.Token, nil, 401, nil)
	// The sign-in page shows only known messages.
	resp2, body := h.raw("GET", "/ui/login?error=Your+account+was+hacked,+call+555", "", nil)
	if resp2.StatusCode != 200 || strings.Contains(body, "hacked") {
		t.Fatal("free text shown on the sign-in page")
	}
}

// Finding 17: device reports are bounded.
func TestDeviceReportsBounded(t *testing.T) {
	h := newHarness(t)
	er := h.enroll(h.token(false))
	ips := make([]string, 8000)
	for i := range ips {
		ips[i] = "10.0.0.1"
	}
	h.do("POST", "/api/v1/device/heartbeat", er.APIKey, fleetapi.Heartbeat{Status: fleetapi.Status{IPs: ips}}, 413, nil)
	vals := map[string]any{"x": strings.Repeat("y", 1200<<10)}
	h.do("POST", "/api/v1/device/schema", er.APIKey, fleetapi.SchemaReport{Hash: "h", Sections: []fleetapi.SectionSchema{{Name: "s", Values: vals}}}, 413, nil)
	h.do("POST", "/api/v1/device/heartbeat", er.APIKey, fleetapi.Heartbeat{Status: fleetapi.Status{Hostname: "ok"}}, 200, nil)
}
