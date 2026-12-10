package server

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// The UX review's page-level fixes: wording, labels, confirmations and
// the script and stylesheet behaviour the pages rely on.
func TestUXPages(t *testing.T) {
	h := newHarness(t)
	contains := func(page, body string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("%s lacks %q", page, w)
			}
		}
	}

	_, body := h.ui("GET", "/ui/", nil, false)
	contains("rooms", body, `href="/ui/" class="active" aria-current="page"`, "Sign out everywhere", `action="/ui/logout-all"`,
		"rn-menu-btn", `aria-controls="rn-nav"`, `id="rn-stale"`, "Add a room</a>: make a joining code", "Orchestrator</span>")
	if strings.Contains(body, `href="/ui/groups" class="active"`) {
		t.Error("nav marks the wrong page")
	}

	// Add a room: numbered steps with Copy buttons, plain names, revoke.
	resp, body := h.ui("POST", "/ui/tokens", url.Values{"label": {"Room 204"}, "new_groups": {"North"}}, true)
	if resp.StatusCode != 200 {
		t.Fatalf("make code: %d", resp.StatusCode)
	}
	contains("new code", body, "System → Orchestrator", "Orchestrator address", "Joining code", `data-copy="copy-code"`, `id="copy-code"`,
		"Note (e.g. Room 204)", `<label for="new_groups"`, "<legend>Put the room in these groups</legend>",
		`/delete" data-confirm="Remove the joining code Room 204?`)

	// Login: Show/Hide and a forgot hint.
	req, _ := http.NewRequest("GET", h.ts.URL+"/ui/login", nil)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	contains("login", string(b), `data-showpw="password"`, "Forgot the password?", "ROOMNODE_ADMIN_PASSWORD")

	// Groups and content wording; names with spaces are escaped in links.
	h.ui("POST", "/ui/groups", url.Values{"name": {"North campus"}}, true)
	_, body = h.ui("GET", "/ui/groups", nil, false)
	contains("groups", body, "<th>Controls</th>", "Wins ties", `href="/ui/groups/North%20campus"`, `class="rn-scroll"`)
	h.upload("hold me.png", "image/png", tinyPNG())
	_, body = h.ui("GET", "/ui/content", nil, false)
	contains("content", body, "slides and pictures", "A file with the same name is replaced.", `action="/ui/content/hold%20me.png/delete"`)

	// Script and stylesheet.
	get := func(p string) string {
		r, err := http.Get(h.ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return string(b)
	}
	contains("orchestrator.js", get("/ui/static/orchestrator.js"), "The orchestrator had a problem. Try again.",
		"Can't reach the orchestrator. Trying again…", "X-CSRF-Token", "data-warn-off", "navigator.clipboard")
	contains("orchestrator.css", get("/ui/static/orchestrator.css"), "minmax(min(26rem, 100%), 1fr)", ":focus-visible", ".rn-scroll")
	// Colours come from the design system's tokens, which pass WCAG AA.
	contains("roomnode.css", get("/ui-static/roomnode.css"), `@import url("brand/device-tokens.css")`, "--warn:var(--status-warn)")
	contains("device-tokens.css", get("/ui-static/brand/device-tokens.css"), "--status-warn:#8A5A00", "--ink-muted:#57524A")
	contains("form.js", get("/ui-static/form.js"), "data-rn-add")

	// Tailscale: turning it off from a room's settings asks first.
	h2 := newHarness(t)
	er := h2.enroll(h2.token(false))
	h2.do("POST", "/api/v1/device/schema", er.APIKey, map[string]any{"hash": "x", "sections": []map[string]any{{
		"name": "tailscale", "title": "Tailscale", "fields": []map[string]any{{"key": "enabled", "label": "Connect to Tailscale", "type": "bool"}},
		"values": map[string]any{"enabled": true}}}}, 204, nil)
	_, body = h2.ui("GET", "/ui/devices/"+er.DeviceID+"/settings/tailscale", nil, false)
	contains("tailscale settings", body, `data-warn-off="enabled"`, "Turn off Tailscale in")
	_, body = h2.ui("GET", "/ui/config", nil, false)
	contains("every room", body, `data-warn-on="on.tailscale.enabled"`, "Turn off Tailscale for every room?")
}
