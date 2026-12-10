package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// ui sends a UI request as the harness admin. Forms get the CSRF token
// unless csrf is false.
func (h *harness) ui(method, path string, form url.Values, csrf bool, hdr ...string) (*http.Response, string) {
	h.t.Helper()
	var body io.Reader
	if form != nil {
		if csrf {
			form.Set("csrf", session{token: h.admin}.CSRF())
		}
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, h.ts.URL+path, body)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: h.admin})
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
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

func TestUIDeviceControl(t *testing.T) {
	h := newHarness(t)
	d := h.startDevice(t)

	resp, body := h.ui("GET", "/ui/devices/"+d.id, nil, false)
	if resp.StatusCode != 200 {
		t.Fatalf("device page: %d %s", resp.StatusCode, body)
	}
	for _, want := range []string{"HDMI 1", "AirPlay", "Show on screen", "/settings/display", "Restart the screen", "Identify</button>"} {
		if !strings.Contains(body, want) {
			t.Errorf("device page lacks %q", want)
		}
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Errorf("CSP = %q", csp)
	}

	// One-click command, as the page script sends it.
	resp, body = h.ui("POST", "/ui/devices/"+d.id+"/command", url.Values{"type": {"select_source"}, "source": {"AirPlay"}}, true, "Accept", "application/json")
	var res struct {
		OK      bool
		Message string
	}
	json.Unmarshal([]byte(body), &res)
	if resp.StatusCode != 200 || !res.OK || res.Message != "Now showing AirPlay." {
		t.Fatalf("ui command: %d %s", resp.StatusCode, body)
	}

	// CSRF: missing token, or a cross-site Origin, is refused.
	if resp, _ := h.ui("POST", "/ui/devices/"+d.id+"/command", url.Values{"type": {"identify"}}, false); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no csrf token: %d", resp.StatusCode)
	}
	if resp, _ := h.ui("POST", "/ui/devices/"+d.id+"/command", url.Values{"type": {"identify"}}, true, "Origin", "https://evil.example"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site post: %d", resp.StatusCode)
	}

	// Settings form: the shared renderer's controls (list, table, choices),
	// the secret never sent to the browser, unknown types left out.
	resp, body = h.ui("GET", "/ui/devices/"+d.id+"/settings/display", nil, false)
	if resp.StatusCode != 200 {
		t.Fatalf("settings page: %d %s", resp.StatusCode, body)
	}
	for _, want := range []string{`name="hostname"`, `value="hall"`, `<select id="f-rotation" name="rotation"`, `<textarea id="f-tags" name="tags"`, `name="ports.0.port"`, `class="rn-rows"`, "/ui-static/form.js", "(required)", "Saved. Leave blank to keep it"} {
		if !strings.Contains(body, want) {
			t.Errorf("settings page lacks %q", want)
		}
	}
	if strings.Contains(body, `name="layout"`) {
		t.Error("settings page renders a field type it doesn't know")
	}
	if strings.Contains(body, "topsecret") || strings.Contains(body, "********") {
		t.Fatal("settings page leaks the secret")
	}
	// Bad input is caught before it's sent, and marked on its field.
	resp, body = h.ui("POST", "/ui/devices/"+d.id+"/settings/display", url.Values{"hostname": {""}, "rotation": {"45"}, "ports.0.name": {"x"}, "ports.0.port": {"many"}}, true)
	if resp.StatusCode != 400 || !strings.Contains(body, "Name is required.") || !strings.Contains(body, "please pick one of the choices") || !strings.Contains(body, "Row 1: Port: please enter a whole number.") || !strings.Contains(body, "rn-invalid") {
		t.Fatalf("invalid form: %d %s", resp.StatusCode, body)
	}
	// A good save goes to the device; the empty password keeps the secret,
	// lists and tables arrive as JSON arrays, and a key the form doesn't
	// draw is never sent even if posted.
	resp, _ = h.ui("POST", "/ui/devices/"+d.id+"/settings/display", url.Values{
		"hostname": {"lobby"}, "rotation": {"180"}, "overscan": {"on"}, "api_key": {""},
		"tags": {"stage\r\n\r\nfront "}, "ports.0.name": {"camera"}, "ports.0.port": {"9000"}, "ports.1.name": {""}, "ports.1.port": {""},
		"layout": {"clobbered"},
	}, true)
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "The+room+is+using+the+new+settings") {
		t.Fatalf("save: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	got := d.display.stored()
	if got["hostname"] != "lobby" || got["rotation"] != "180" || got["overscan"] != true || got["api_key"] != "topsecret" {
		t.Fatalf("device settings: %v", got)
	}
	if b, _ := json.Marshal([]any{got["tags"], got["ports"], got["layout"]}); string(b) != `[["stage","front"],[{"name":"camera","port":9000}],{"a":1}]` {
		t.Fatalf("list/table/unknown after save: %s", b)
	}

	// Name and tags.
	resp, _ = h.ui("POST", "/ui/devices/"+d.id+"/info", url.Values{"label": {"Fellowship Hall"}, "new_tags": {"north, lobby"}}, true)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("info: %d", resp.StatusCode)
	}
	dev, _ := h.srv.loadDevice(t.Context(), d.id)
	if dev.Label != "Fellowship Hall" || strings.Join(dev.Groups, ",") != "lobby,north" {
		t.Fatalf("label/tags: %q %v", dev.Label, dev.Groups)
	}
	if _, body := h.ui("GET", "/ui/", nil, false); !strings.Contains(body, "Fellowship Hall") {
		t.Fatal("fleet page lacks the room name")
	}
}

func TestUILayerForms(t *testing.T) {
	h := newHarness(t)
	h.startDevice(t) // reports the display schema
	h.do("PUT", "/api/v1/global-config", h.admin, map[string]any{"display": map[string]any{"api_key": "fleetsecret", "rotation": "90", "layout": map[string]any{"a": 1}}, "custom": map[string]any{"token": "abc", "x": 1}}, 200, nil)

	resp, body := h.ui("GET", "/ui/config", nil, false)
	if resp.StatusCode != 200 {
		t.Fatalf("global settings page: %d %s", resp.StatusCode, body)
	}
	for _, want := range []string{`name="L.display.rotation"`, `name="on.display.rotation" value="1" checked`, "Set for every room", `name="L.display.ports.0.port"`, "2 controlled from here", "Also set here, in the text editor below: layout", "Advanced: edit as text (JSON)"} {
		if !strings.Contains(body, want) {
			t.Errorf("layer page lacks %q", want)
		}
	}
	if strings.Contains(body, `name="L.display.layout"`) || strings.Contains(body, `rn-override`) {
		t.Error("layer page renders an unknown type or the old unlabeled switch")
	}
	if strings.Contains(body, "fleetsecret") || strings.Contains(body, `"abc"`) {
		t.Fatal("layer page leaks a secret")
	}

	// Form save: rotation stays set, hostname and a list get set, the
	// secret is kept (empty password), values of unticked fields are
	// ignored, and the key of unknown type and the "custom" section are
	// untouched.
	form := url.Values{"sec|display": {"1"},
		"on.display.rotation": {"1"}, "L.display.rotation": {"270"},
		"on.display.hostname": {"1"}, "L.display.hostname": {"hall"},
		"on.display.api_key": {"1"}, "L.display.api_key": {""},
		"on.display.tags": {"1"}, "L.display.tags": {"a\nb"},
		"L.display.overscan": {"on"}, "L.display.layout": {"clobbered"}}
	resp, body = h.ui("POST", "/ui/config", form, true)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("layer save: %d %s", resp.StatusCode, body)
	}
	var g map[string]map[string]any
	h.do("GET", "/api/v1/global-config", h.admin, nil, 200, &g)
	if g["display"]["rotation"] != "270" || g["display"]["hostname"] != "hall" || g["display"]["api_key"] != "fleetsecret" || g["custom"]["token"] != "abc" {
		t.Fatalf("global after form: %v", g)
	}
	if b, _ := json.Marshal([]any{g["display"]["tags"], g["display"]["layout"], g["display"]["overscan"]}); string(b) != `[["a","b"],{"a":1},null]` {
		t.Fatalf("list/unknown/unticked after form: %s", b)
	}

	// Unticking removes the key.
	form = url.Values{"sec|display": {"1"}, "on.display.api_key": {"1"}}
	h.ui("POST", "/ui/config", form, true)
	h.do("GET", "/api/v1/global-config", h.admin, nil, 200, &g)
	if _, ok := g["display"]["rotation"]; ok || g["display"]["api_key"] != "fleetsecret" {
		t.Fatalf("global after unset: %v", g)
	}

	// A ticked setting with nothing in it, or bad input, saves nothing and
	// shows the form again as it was sent, marked.
	form = url.Values{"sec|display": {"1"}, "on.display.hostname": {"1"}, "L.display.hostname": {""},
		"on.display.ports": {"1"}, "L.display.ports.0.name": {"cam"}, "L.display.ports.0.port": {"x"}}
	resp, body = h.ui("POST", "/ui/config", form, true)
	if resp.StatusCode != 400 || !strings.Contains(body, "Nothing was saved.") || !strings.Contains(body, "Name is required.") || !strings.Contains(body, "Row 1: Port: please enter a whole number.") || !strings.Contains(body, `name="on.display.ports" value="1" checked`) {
		t.Fatalf("bad layer form: %d %s", resp.StatusCode, body)
	}
	form = url.Values{"sec|display": {"1"}, "on.display.overscan": {"1"}, "on.display.api_key": {"1"}, "on.display.rotation": {"1"}, "L.display.rotation": {"90"}}
	h.ui("POST", "/ui/config", form, true) // keeps the stored secret
	delete(g, "display")
	h.do("GET", "/api/v1/global-config", h.admin, nil, 200, &g)
	if g["display"]["overscan"] != false || g["display"]["rotation"] != "90" {
		t.Fatalf("global after ticked bool: %v", g)
	}
	h.do("PUT", "/api/v1/global-config", h.admin, map[string]any{"display": map[string]any{"rotation": "90"}}, 200, nil)
	resp, body = h.ui("POST", "/ui/config", url.Values{"sec|display": {"1"}, "on.display.api_key": {"1"}, "L.display.api_key": {""}}, true)
	if resp.StatusCode != 400 || !strings.Contains(body, "API key: type the value to use") {
		t.Fatalf("ticked empty secret: %d %s", resp.StatusCode, body)
	}
	h.do("PUT", "/api/v1/global-config", h.admin, map[string]any{"display": map[string]any{"api_key": "fleetsecret"}, "custom": map[string]any{"token": "abc"}}, 200, nil)

	// JSON mode: masked values sent back keep the stored secrets.
	_, body = h.ui("GET", "/ui/config", nil, false)
	if !strings.Contains(body, "********") {
		t.Fatal("JSON view should show masked secrets")
	}
	resp, _ = h.ui("POST", "/ui/config", url.Values{"mode": {"json"}, "json": {`{"display":{"api_key":"********","rotation":"0"},"custom":{"token":"********"}}`}}, true)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("json save: %d", resp.StatusCode)
	}
	h.do("GET", "/api/v1/global-config", h.admin, nil, 200, &g)
	if g["display"]["api_key"] != "fleetsecret" || g["custom"]["token"] != "abc" || g["display"]["rotation"] != "0" {
		t.Fatalf("global after json: %v", g)
	}

	// Profiles: create, then the same form editor, plus its rooms.
	resp, _ = h.ui("POST", "/ui/profiles", url.Values{"name": {"Classrooms"}}, true)
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(loc, "/ui/profiles/") {
		t.Fatalf("profile create: %d %s", resp.StatusCode, loc)
	}
	prof := strings.SplitN(strings.TrimPrefix(loc, "/ui/profiles/"), "?", 2)[0]
	if resp, _ = h.ui("POST", "/ui/profiles", url.Values{"name": {""}}, true); !strings.Contains(resp.Header.Get("Location"), "error=") {
		t.Fatal("empty profile name accepted")
	}
	if resp, _ = h.ui("POST", "/ui/profiles/"+prof+"/edit", url.Values{"do": {"targets"}, "new_tags": {"../bad"}}, true); !strings.Contains(resp.Header.Get("Location"), "error=") {
		t.Fatal("bad tag accepted")
	}
	h.ui("POST", "/ui/profiles/"+prof+"/edit", url.Values{"do": {"targets"}, "new_tags": {"North campus"}}, true)
	for _, p := range []string{"/ui/profiles/" + prof, "/ui/profiles", "/ui/tags", "/ui/tokens", "/ui/releases", "/ui/content"} {
		if resp, body := h.ui("GET", p, nil, false); resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", p, resp.StatusCode, body)
		}
	}
	_, body = h.ui("GET", "/ui/profiles/"+prof, nil, false)
	for _, want := range []string{"Set for this profile", `value="North campus" checked`, "Delete the profile Classrooms?"} {
		if !strings.Contains(body, want) {
			t.Errorf("profile page lacks %q", want)
		}
	}
	_, body = h.ui("GET", "/ui/tags", nil, false)
	if !strings.Contains(body, "Delete the tag North campus? Profiles using it (Classrooms) stop applying to those rooms.") {
		t.Error("tags page lacks the delete question")
	}
}
