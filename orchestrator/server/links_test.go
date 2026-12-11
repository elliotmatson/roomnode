package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
	"github.com/elliotmatson/roomnode/internal/remoteui"
)

// linkRoom enrolls a room with tags and reports that it takes remote
// commands.
func (h *harness) linkRoom(name string, tags ...string) string {
	h.t.Helper()
	id, _ := h.linkRoomKey(name, tags...)
	return id
}

func (h *harness) linkRoomKey(name string, tags ...string) (string, string) {
	h.t.Helper()
	er := h.enroll(h.token(false, tags...))
	st := fleetapi.Status{Version: "2.0.0", Hostname: name, CurrentSource: "Presentation",
		Capabilities: []string{fleetapi.CmdPresentation},
		Sources:      []fleetapi.Source{{Name: "Presentation", Kind: "presentation"}, {Name: "AirPlay", Kind: "airplay"}},
		Presentation: &fleetapi.PresentationStatus{Playing: "Welcome",
			Slide: &fleetapi.SlideStatus{Label: "2 of 5 · Picture", Number: 2, Count: 5}}}
	h.do("POST", "/api/v1/device/heartbeat", er.APIKey, st, 200, nil)
	return er.DeviceID, er.APIKey
}

// phone is a browser with its own cookies.
func phone(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

func phoneGet(t *testing.T, c *http.Client, url string, out any) int {
	t.Helper()
	r, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if out != nil {
		json.NewDecoder(r.Body).Decode(out)
	}
	return r.StatusCode
}

func TestRemoteLinks(t *testing.T) {
	h := newHarness(t)
	h.do("PUT", "/api/v1/global-config", h.admin, map[string]any{"remote": map[string]any{"enabled": true}}, 200, nil)
	hall := h.linkRoom("hall", "kids")
	h.linkRoom("annex", "kids")
	h.linkRoom("office")
	ctx := t.Context()
	end := time.Now().Add(time.Hour)

	// One room.
	tok, err := h.srv.createLink(ctx, linkRoom, hall, "Sam", "admin", end)
	if err != nil {
		t.Fatal(err)
	}
	c := phone(t)
	if code := phoneGet(t, c, h.ts.URL+"/r/"+tok, nil); code != 200 {
		t.Fatalf("open: %d", code)
	}
	var st remoteui.State
	if code := phoneGet(t, c, h.ts.URL+"/r/api/state", &st); code != 200 || st.Room != "hall" || st.Playing != "Welcome" ||
		st.Slide == nil || st.Slide.Label != "2 of 5 · Picture" || len(st.Rooms) != 0 || len(st.Sources) != 1 {
		t.Fatalf("state %d %+v", code, st)
	}
	r, _ := c.Post(h.ts.URL+"/r/api/do", "application/json", strings.NewReader(`{"action":"next"}`))
	r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatalf("do: %d", r.StatusCode)
	}
	var cmds []commandInfo
	h.do("GET", "/api/v1/devices/"+hall+"/commands", h.admin, nil, 200, &cmds)
	if len(cmds) != 1 || cmds[0].CreatedBy != "link: Sam" {
		t.Fatalf("commands: %+v", cmds)
	}
	// A room the link doesn't reach.
	r, _ = c.Post(h.ts.URL+"/r/api/do", "application/json", strings.NewReader(`{"action":"next","room":"other"}`))
	r.Body.Close()
	if r.StatusCode != 403 {
		t.Fatalf("other room: %d", r.StatusCode)
	}

	// A tag: both kids rooms, by name, and either can be picked.
	tok2, _ := h.srv.createLink(ctx, linkTag, "kids", "", "admin", end)
	c2 := phone(t)
	phoneGet(t, c2, h.ts.URL+"/r/"+tok2, nil)
	phoneGet(t, c2, h.ts.URL+"/r/api/state", &st)
	if len(st.Rooms) != 2 || st.Rooms[0].Name != "annex" || st.Rooms[1].Name != "hall" || st.Room != "annex" {
		t.Fatalf("tag rooms: %+v", st.Rooms)
	}
	phoneGet(t, c2, h.ts.URL+"/r/api/state?room="+hall, &st)
	if st.Room != "hall" || st.RoomID != hall {
		t.Fatalf("picked: %+v", st)
	}
	d, _ := h.srv.loadDevice(ctx, hall)
	if rows := h.srv.roomLinkRows(ctx, d, time.Local); len(rows) != 2 {
		t.Fatalf("hall's links: %+v", rows)
	}

	// Revoked: the link ends.
	l, _ := h.srv.linkByToken(ctx, tok)
	h.srv.revokeLink(ctx, l.ID)
	if code := phoneGet(t, c, h.ts.URL+"/r/api/state", nil); code != 401 {
		t.Fatalf("revoked: %d", code)
	}
	// Remote off: refused.
	h.do("PUT", "/api/v1/global-config", h.admin, map[string]any{}, 200, nil)
	if code := phoneGet(t, c2, h.ts.URL+"/r/api/state", nil); code != 403 {
		t.Fatalf("remote off: %d", code)
	}
}

func TestRemoteHost(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Options{DBPath: filepath.Join(dir, "o.db"), ContentDir: filepath.Join(dir, "c"), AdminPassword: "x",
		RemoteURL: "https://remote.example.org/", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := s.Handler()
	get := func(host, path string) int {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if get("remote.example.org", "/ui/") != 404 || get("remote.example.org", "/api/v1/devices") != 404 {
		t.Fatal("admin pages on the remote address")
	}
	if get("remote.example.org", "/r/") != 200 || get("remote.example.org", "/r/remote.js") != 200 {
		t.Fatal("remote page missing on the remote address")
	}
	if get("admin.example.org", "/r/") != 404 {
		t.Fatal("remote page on the admin address")
	}
}

func TestRemoteLinkPages(t *testing.T) {
	h := newHarness(t)
	h.do("PUT", "/api/v1/global-config", h.admin, map[string]any{"remote": map[string]any{"enabled": true}}, 200, nil)
	hall := h.linkRoom("hall", "kids")
	page := "/ui/devices/" + hall
	_, body := h.ui("GET", page, nil, false)
	for _, want := range []string{"Send a remote link", `value="tag:kids"`, "Every room tagged kids"} {
		if !strings.Contains(body, want) {
			t.Fatalf("room page lacks %q", want)
		}
	}
	resp, body := h.ui("POST", page+"/links", url.Values{"name": {"Sam"}, "rooms": {"tag:kids"}, "for": {"1"}}, true)
	if resp.StatusCode != 200 || !strings.Contains(body, h.ts.URL+"/r/") || !strings.Contains(body, "Tag: kids") {
		t.Fatalf("make: %d", resp.StatusCode)
	}
	resp, _ = h.ui("POST", page+"/links", url.Values{"rooms": {"tag:other"}}, true)
	if !strings.Contains(resp.Header.Get("Location"), "error=") {
		t.Fatal("a tag the room doesn't have was accepted")
	}
	_, body = h.ui("GET", "/ui/links", nil, false)
	if !strings.Contains(body, "Sam") || !strings.Contains(body, "/ui/links/1/revoke") {
		t.Fatal("links page")
	}
	resp, _ = h.ui("POST", "/ui/links/1/revoke", url.Values{}, true)
	if !strings.Contains(resp.Header.Get("Location"), "/ui/links") {
		t.Fatalf("revoke: %s", resp.Header.Get("Location"))
	}
	if links, _ := h.srv.activeLinks(t.Context()); len(links) != 0 {
		t.Fatal("still live")
	}
}

// With no orchestrator setting, the room's own Phone remote setting counts.
func TestRemoteOnInRoom(t *testing.T) {
	h := newHarness(t)
	id, key := h.linkRoomKey("hall")
	d, _ := h.srv.loadDevice(t.Context(), id)
	if h.srv.roomRemote(t.Context(), d).On {
		t.Fatal("on with nothing set")
	}
	rep := fleetapi.SchemaReport{Hash: "x", Sections: []fleetapi.SectionSchema{{Name: "remote", Values: map[string]any{"enabled": true}}}}
	h.do("POST", "/api/v1/device/schema", key, rep, 204, nil)
	if !h.srv.roomRemote(t.Context(), d).On {
		t.Fatal("the room's own setting was ignored")
	}
	// The orchestrator's setting wins.
	h.do("PUT", "/api/v1/global-config", h.admin, map[string]any{"remote": map[string]any{"enabled": false}}, 200, nil)
	if h.srv.roomRemote(t.Context(), d).On {
		t.Fatal("the orchestrator's off was ignored")
	}
}
