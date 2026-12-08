package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestSetupNeedsCode(t *testing.T) {
	e := newEnv(t)
	code := e.auth.SetupCode()
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	resp, body := e.postForm("/setup", url.Values{"code": {wrong}, "password": {"supersecret"}, "confirm": {"supersecret"}})
	if resp.StatusCode != http.StatusForbidden || !e.auth.NeedsSetup() || !strings.Contains(body, "setup code is not right") {
		t.Fatalf("wrong code: %d", resp.StatusCode)
	}
	resp, _ = e.postForm("/setup", url.Values{"password": {"supersecret"}, "confirm": {"supersecret"}})
	if resp.StatusCode != http.StatusForbidden || !e.auth.NeedsSetup() {
		t.Fatalf("no code: %d", resp.StatusCode)
	}
	e.setupAndLogin()
	_, body = e.do("GET", "/display/sources?msg=setup", nil, nil)
	if !strings.Contains(body, "Password saved. Now choose what this screen shows.") {
		t.Fatal("no setup notice on Sources")
	}
}

func TestPasswordChangeNeedsCurrent(t *testing.T) {
	e := newEnv(t)
	csrf := e.setupAndLogin()
	h := map[string]string{"X-CSRF-Token": csrf, "Content-Type": "application/json"}

	resp, _ := e.do("PUT", "/api/sections/auth", strings.NewReader(`{"password":"stolen123"}`), h)
	if resp.StatusCode != http.StatusForbidden || !e.auth.CheckPassword("supersecret") {
		t.Fatalf("API without current: %d", resp.StatusCode)
	}
	resp, _ = e.do("PUT", "/api/sections/auth", strings.NewReader(`{"password_hash":"pbkdf2-sha256$1000$AAAA$AAAA","current_password":"wrong"}`), h)
	if resp.StatusCode != http.StatusForbidden || !e.auth.CheckPassword("supersecret") {
		t.Fatalf("API hash with wrong current: %d", resp.StatusCode)
	}
	resp, _ = e.do("PUT", "/api/config", strings.NewReader(`{"auth":{"password":"stolen123"}}`), h)
	if resp.StatusCode != http.StatusForbidden || !e.auth.CheckPassword("supersecret") {
		t.Fatalf("import without current: %d", resp.StatusCode)
	}
	// Other auth settings need no password.
	resp, _ = e.do("PUT", "/api/sections/auth", strings.NewReader(`{"session_hours":6}`), h)
	if resp.StatusCode != 200 {
		t.Fatalf("session hours: %d", resp.StatusCode)
	}
	resp, _ = e.do("PUT", "/api/sections/auth", strings.NewReader(`{"password":"newsecret1","current_password":"supersecret"}`), h)
	if resp.StatusCode != 200 || !e.auth.CheckPassword("newsecret1") {
		t.Fatalf("API with current: %d", resp.StatusCode)
	}
}

func TestErrorParamNotReflected(t *testing.T) {
	e := newEnv(t)
	e.setupAndLogin()
	_, body := e.do("GET", "/?error="+url.QueryEscape("Call 555-0100 for support"), nil, nil)
	if strings.Contains(body, "555-0100") {
		t.Fatal("?error= text shown on the page")
	}
	_, body = e.do("GET", "/?error=switch", nil, nil)
	if !strings.Contains(body, "Couldn&#39;t switch to that source") && !strings.Contains(body, "Couldn't switch to that source") {
		t.Fatal("known error code not shown")
	}
}
