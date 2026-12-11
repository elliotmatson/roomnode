package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"

	roompres "github.com/elliotmatson/roomnode/internal/presentation"
)

// A presentation is made and edited on its page, chosen in fleet settings,
// and sent to rooms with each file's checksum; files rooms can't show are
// left out, and unassigning sends an empty section so rooms stop.
func TestPresentationFlow(t *testing.T) {
	h := newHarness(t)
	er := h.enroll(h.token(false))
	h.upload("hold me.png", "image/png", tinyPNG())
	h.upload("clip.mp4", "video/mp4", []byte("not really a video"))
	h.upload("notes.pdf", "application/pdf", []byte("%PDF"))

	resp, _ := h.ui("POST", "/ui/presentations", url.Values{"name": {"Lobby"}}, true)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create: %d", resp.StatusCode)
	}
	at := resp.Header.Get("Location")
	id := strings.TrimPrefix(at, "/ui/presentations/")
	add := func(v url.Values) {
		t.Helper()
		v.Set("do", "add")
		resp, _ := h.ui("POST", at, v, true)
		if loc := resp.Header.Get("Location"); strings.Contains(loc, "error=") {
			t.Fatalf("add %v: %s", v, loc)
		}
	}
	add(url.Values{"type": {"media"}, "content": {"hold me.png"}})
	add(url.Values{"type": {"media"}, "content": {"clip.mp4"}})
	add(url.Values{"type": {"web"}, "url": {"https://example.org/"}, "seconds": {"30"}})
	add(url.Values{"type": {"ndi"}, "source": {"PC (Output 1)"}})
	add(url.Values{"type": {"media"}, "content": {"notes.pdf"}}) // can't be shown: skipped
	resp, _ = h.ui("POST", at, url.Values{"do": {"add"}, "type": {"web"}, "url": {"file:///etc/passwd"}}, true)
	if !strings.Contains(resp.Header.Get("Location"), "error=") {
		t.Fatal("a file: URL was accepted")
	}
	h.ui("POST", at, url.Values{"do": {"up"}, "i": {"1"}}, true) // video first

	_, body := h.ui("GET", at, nil, false)
	for _, want := range []string{"<h1>Lobby</h1>", "Not playing anywhere", "hold me.png", "file missing or can't be shown"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}

	config := func() map[string]any {
		t.Helper()
		var dc fleetapi.DesiredConfig
		h.do("GET", "/api/v1/device/config", er.APIKey, nil, 200, &dc)
		var doc map[string]any
		json.Unmarshal(dc.Config, &doc)
		sec, _ := doc["presentation"].(map[string]any)
		return sec
	}
	if sec := config(); sec["playing"] != "" {
		t.Fatalf("unassigned: %v", sec)
	}

	// Choose it for every room.
	h.ui("POST", "/ui/config", url.Values{"presentation": {id}}, true)
	sec := config()
	if sec["playing"] != id {
		t.Fatalf("assigned: %v", sec)
	}
	pr := sec["presentations"].([]any)[0].(map[string]any)
	slides := pr["slides"].([]any)
	if pr["name"] != "Lobby" || len(slides) != 4 {
		t.Fatalf("presentation = %v", pr)
	}
	first, second := slides[0].(map[string]any), slides[1].(map[string]any)
	if first["type"] != "video" || first["content"] != "clip.mp4" || len(first["sha256"].(string)) != 64 {
		t.Fatalf("first slide = %v", first)
	}
	if second["type"] != "image" || second["content"] != "hold me.png" {
		t.Fatalf("second slide = %v", second)
	}
	if w := slides[2].(map[string]any); w["url"] != "https://example.org/" || w["seconds"] != 30.0 {
		t.Fatalf("web slide = %v", w)
	}
	_, body = h.ui("GET", "/ui/presentations", nil, false)
	if !strings.Contains(body, "every room") {
		t.Error("list doesn't say where it plays")
	}

	// A room's own "Nothing" wins over every room's choice.
	h.ui("POST", "/ui/devices/"+er.DeviceID+"/layer", url.Values{"presentation": {""}}, true)
	if sec := config(); sec["playing"] != "" {
		t.Fatalf("room's own choice: %v", sec)
	}
	h.ui("POST", "/ui/devices/"+er.DeviceID+"/layer", url.Values{"presentation": {presNotSet}}, true)
	if sec := config(); sec["playing"] != id {
		t.Fatalf("not set here: %v", sec)
	}

	// A room's schedule: Sundays the second presentation, Christmas Eve
	// nothing, Lobby any other time. Rooms get both presentations.
	resp, _ = h.ui("POST", "/ui/presentations", url.Values{"name": {"Worship"}}, true)
	worship := strings.TrimPrefix(resp.Header.Get("Location"), "/ui/presentations/")
	layer := "/ui/devices/" + er.DeviceID + "/layer"
	resp, body = h.ui("POST", layer, url.Values{"presentation": {id}, "sched_rows": {"3"},
		"s0.kind": {"weekly"}, "s0.days": {"sun"}, "s0.start": {"08:00"}, "s0.end": {"12:30"}, "s0.playing": {worship},
		"s1.kind": {"dates"}, "s1.from": {"2026-12-24"}, "s1.to": {"2026-12-24"}, "s1.start": {"00:00"}, "s1.end": {"00:00"}, "s1.playing": {""},
		"s2.kind": {"weekly"}, "s2.playing": {""}, // the empty line
	}, true)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("schedule save: %d %s", resp.StatusCode, body)
	}
	sec = config()
	sched, _ := sec["schedule"].([]any)
	if sec["playing"] != id || len(sched) != 2 || len(sec["presentations"].([]any)) != 2 {
		t.Fatalf("scheduled: %v", sec)
	}
	if e := sched[1].(map[string]any); e["from"] != "2026-12-24" || e["to"] != nil || e["playing"] != "" {
		t.Fatalf("dated line = %v", e)
	}
	if _, err := roompres.Parse(mustJSON(t, sec)); err != nil {
		t.Fatalf("rooms refuse it: %v", err)
	}
	_, body = h.ui("GET", layer, nil, false)
	for _, want := range []string{"Any other time", "Line 2", `value="2026-12-24"`, "New line"} {
		if !strings.Contains(body, want) {
			t.Errorf("settings page lacks %q", want)
		}
	}
	// Down on line 1 swaps it with line 2; Up on line 2 swaps them back.
	lines := func() []string {
		var out []string
		for _, e := range config()["schedule"].([]any) {
			m := e.(map[string]any)
			out = append(out, fmt.Sprint(m["start"]))
		}
		return out
	}
	// form is the page's form with the weekly line at row w and the dated
	// one at row 1-w, and a click on move.
	form := func(w int, move string) url.Values {
		v := url.Values{"presentation": {id}, "sched_rows": {"3"}, "move": {move}}
		x, y := fmt.Sprintf("s%d.", w), fmt.Sprintf("s%d.", 1-w)
		for k, val := range map[string]string{"kind": "weekly", "days": "sun", "start": "08:00", "end": "12:30", "playing": worship} {
			v.Set(x+k, val)
		}
		for k, val := range map[string]string{"kind": "dates", "from": "2026-12-24", "start": "00:00", "end": "00:00", "playing": ""} {
			v.Set(y+k, val)
		}
		return v
	}
	h.ui("POST", layer, form(0, "down:0"), true)
	if got := fmt.Sprint(lines()); got != "[00:00 08:00]" {
		t.Fatalf("after Down: %s", got)
	}
	h.ui("POST", layer, form(1, "up:1"), true)
	if got := fmt.Sprint(lines()); got != "[08:00 00:00]" {
		t.Fatalf("after Up: %s", got)
	}
	_, body = h.ui("GET", layer, nil, false)
	if !strings.Contains(body, `value="down:0"`) || strings.Contains(body, `value="up:0"`) || strings.Contains(body, `value="down:1"`) {
		t.Error("Up/Down shown on the wrong lines")
	}
	// A bad line saves nothing.
	resp, body = h.ui("POST", layer, url.Values{"presentation": {id}, "sched_rows": {"1"},
		"s0.kind": {"weekly"}, "s0.start": {"08:00"}, "s0.end": {"09:00"}}, true)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "Schedule line 1 has no days or dates") {
		t.Fatalf("bad line: %d", resp.StatusCode)
	}
	// Removing the lines and "Not set here" clears the room's choice.
	h.ui("POST", layer, url.Values{"presentation": {presNotSet}, "sched_rows": {"2"}, "s0.remove": {"1"}, "s1.remove": {"1"}}, true)
	if sec := config(); sec["playing"] != id || len(sec["schedule"].([]any)) != 0 {
		t.Fatalf("cleared: %v", sec)
	}

	// Deleting it stops every room.
	h.ui("POST", at, url.Values{"do": {"delete"}}, true)
	if sec := config(); sec["playing"] != "" || len(sec["presentations"].([]any)) != 0 {
		t.Fatalf("deleted: %v", sec)
	}
}

// Groups with settings become profiles for their tag, in the same order
// (higher priority first); empty groups stay as tags only.
func TestGroupsMigrateToProfiles(t *testing.T) {
	path := t.TempDir() + "/o.db"
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DELETE FROM profiles`,
		`INSERT INTO groups(name,priority,config_json) VALUES('Low',1,'{"display":{"rotation":90}}'),('High',10,'{"display":{"rotation":270}}'),('Empty',5,'{}')`,
		`ALTER TABLE content DROP COLUMN media_json`,
		`ALTER TABLE presentations DROP COLUMN tags_json`,
		`ALTER TABLE presentations DROP COLUMN options_json`,
		`PRAGMA user_version=3`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	s := &Server{db: db}
	ps, err := s.listProfiles(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 || ps[0].Name != "High" || ps[0].Position != 1 || ps[1].Name != "Low" || ps[0].Tags[0] != "High" || string(ps[1].Config) != `{"display":{"rotation":90}}` {
		t.Fatalf("profiles = %+v", ps)
	}
	var cfg string
	db.QueryRow(`SELECT config_json FROM groups WHERE name='High'`).Scan(&cfg)
	if cfg != "{}" {
		t.Fatalf("group still has settings: %s", cfg)
	}
	db.Close()
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A presentation tagged for a room is sent to it, unscheduled, and the
// phone remote can play it.
func TestTaggedPresentations(t *testing.T) {
	h := newHarness(t)
	kids := h.enroll(h.token(false, "kids"))
	other := h.enroll(h.token(false))
	h.upload("a.png", "image/png", tinyPNG())
	resp, _ := h.ui("POST", "/ui/presentations", url.Values{"name": {"Welcome"}}, true)
	at := resp.Header.Get("Location")
	id := strings.TrimPrefix(at, "/ui/presentations/")
	h.ui("POST", at, url.Values{"do": {"add"}, "type": {"media"}, "content": {"a.png"}}, true)
	h.ui("POST", at, url.Values{"do": {"tags"}, "tag": {"kids", "nonsense"}}, true)
	_, body := h.ui("GET", at, nil, false)
	if !strings.Contains(body, `value="kids" checked`) || strings.Contains(body, "nonsense") {
		t.Fatal("tags not saved, or an unknown tag kept")
	}
	sent := func(key string) map[string]any {
		var dc fleetapi.DesiredConfig
		h.do("GET", "/api/v1/device/config", key, nil, 200, &dc)
		var doc map[string]any
		json.Unmarshal(dc.Config, &doc)
		return doc["presentation"].(map[string]any)
	}
	sec := sent(kids.APIKey)
	pres := sec["presentations"].([]any)
	if sec["playing"] != "" || len(sec["schedule"].([]any)) != 0 || len(pres) != 1 || pres[0].(map[string]any)["id"] != id {
		t.Fatalf("kids room: %v", sec)
	}
	if _, err := roompres.Parse(mustJSON(t, sec)); err != nil {
		t.Fatalf("rooms refuse it: %v", err)
	}
	if n := len(sent(other.APIKey)["presentations"].([]any)); n != 0 {
		t.Fatalf("untagged room got %d", n)
	}
	d, _ := h.srv.loadDevice(t.Context(), kids.DeviceID)
	if ps := h.srv.roomPresentations(t.Context(), d); len(ps) != 1 || ps[0].Name != "Welcome" {
		t.Fatalf("phone can play: %v", ps)
	}
	// Deleting the tag takes it off the presentation.
	if err := h.srv.deleteTag(t.Context(), "kids"); err != nil {
		t.Fatal(err)
	}
	if p, _ := h.srv.loadPresentation(t.Context(), id); len(p.Tags) != 0 {
		t.Fatalf("tags after delete: %v", p.Tags)
	}
}

// How a presentation plays, and placeholders, reach rooms in their format.
func TestPresentationOptionsAndPlaceholders(t *testing.T) {
	h := newHarness(t)
	er := h.enroll(h.token(false))
	h.upload("a.png", "image/png", tinyPNG())
	resp, _ := h.ui("POST", "/ui/presentations", url.Values{"name": {"Talk"}}, true)
	at := resp.Header.Get("Location")
	id := strings.TrimPrefix(at, "/ui/presentations/")
	post := func(v url.Values) string {
		t.Helper()
		resp, _ := h.ui("POST", at, v, true)
		return resp.Header.Get("Location")
	}
	post(url.Values{"do": {"add"}, "type": {"media"}, "content": {"a.png"}})
	if loc := post(url.Values{"do": {"add"}, "type": {"placeholder"}, "note": {" "}}); !strings.Contains(loc, "error=") {
		t.Fatal("a blank note was accepted")
	}
	post(url.Values{"do": {"add"}, "type": {"placeholder"}, "note": {"Christmas times"}})
	if loc := post(url.Values{"do": {"settings"}, "name": {"Talk"}, "seconds": {"0.5"}}); !strings.Contains(loc, "error=") {
		t.Fatal("half a second per picture was accepted")
	}
	post(url.Values{"do": {"settings"}, "name": {"Sermon"}, "seconds": {"20"}, "transition": {"none"}, "advance": {"manual"}, "fit": {"fill"}})
	post(url.Values{"do": {"save"}, "i": {"0"}, "seconds": {""}, "fit": {"stretch"}})
	if loc := post(url.Values{"do": {"fill"}, "i": {"0"}, "content": {"a.png"}}); !strings.Contains(loc, "error=") {
		t.Fatal("filled a picture")
	}
	_, body := h.ui("GET", at, nil, false)
	for _, want := range []string{"<h1>Sermon</h1>", "Christmas times", "skipped until filled", `value="manual" selected`, `value="none" selected`, `value="20"`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	h.ui("POST", "/ui/config", url.Values{"presentation": {id}}, true)
	sent := func() map[string]any {
		var dc fleetapi.DesiredConfig
		h.do("GET", "/api/v1/device/config", er.APIKey, nil, 200, &dc)
		var doc map[string]any
		json.Unmarshal(dc.Config, &doc)
		return doc["presentation"].(map[string]any)
	}
	sec := sent()
	set, err := roompres.Parse(mustJSON(t, sec))
	if err != nil {
		t.Fatalf("rooms refuse it: %v", err)
	}
	pr := set.Presentations[0]
	if !pr.Manual() || pr.Seconds != 20 || pr.Transition != "none" || pr.Fit != roompres.FitFill || pr.Slides[0].Fit != roompres.FitStretch || len(pr.Slides) != 2 ||
		pr.Slides[1].Type != roompres.TypePlaceholder || pr.Slides[1].Content != "Christmas times" {
		t.Fatalf("sent: %+v", pr)
	}
	// Filled, it's a picture in the same place.
	post(url.Values{"do": {"fill"}, "i": {"1"}, "content": {"a.png"}})
	set, _ = roompres.Parse(mustJSON(t, sent()))
	if sl := set.Presentations[0].Slides; len(sl) != 2 || sl[1].Type != roompres.TypeImage {
		t.Fatalf("filled: %+v", sl)
	}
}

// A room's presentation problems and storage show on Rooms and its page.
func TestRoomProblems(t *testing.T) {
	h := newHarness(t)
	id, key := h.linkRoomKey("hall")
	st := fleetapi.Status{Version: "2.0.0", Hostname: "hall", Capabilities: []string{fleetapi.CmdPresentation},
		Presentation: &fleetapi.PresentationStatus{Playing: "Welcome",
			Problems: []string{"Not enough space to download Christmas.", "Couldn't download a.jpg for Welcome: 404."},
			Storage:  &fleetapi.StorageStatus{Used: 3 << 30, Free: 1 << 29, Total: 32 << 30, Reserve: 1 << 30}}}
	h.do("POST", "/api/v1/device/heartbeat", key, st, 200, nil)
	_, list := h.ui("GET", "/ui/", nil, false)
	if !strings.Contains(list, ">2 problems</a>") {
		t.Error("Rooms doesn't count the problems")
	}
	_, page := h.ui("GET", "/ui/devices/"+id, nil, false)
	for _, want := range []string{"Not enough space to download Christmas.", "3.0 GB used · 512.0 MB free of 32.0 GB"} {
		if !strings.Contains(page, want) {
			t.Errorf("room page lacks %q", want)
		}
	}
}

// A stream slide reaches rooms in their format, with its scaling.
func TestStreamSlide(t *testing.T) {
	h := newHarness(t)
	er := h.enroll(h.token(false))
	resp, _ := h.ui("POST", "/ui/presentations", url.Values{"name": {"Lobby"}}, true)
	at := resp.Header.Get("Location")
	id := strings.TrimPrefix(at, "/ui/presentations/")
	if resp, _ := h.ui("POST", at, url.Values{"do": {"add"}, "type": {"stream"}, "url": {"rtmp://x/live"}}, true); !strings.Contains(resp.Header.Get("Location"), "error=") {
		t.Fatal("an rtmp stream was accepted")
	}
	const u = "https://live.example/hls/live.m3u8"
	h.ui("POST", at, url.Values{"do": {"add"}, "type": {"stream"}, "url": {u}, "seconds": {"60"}}, true)
	h.ui("POST", at, url.Values{"do": {"save"}, "i": {"0"}, "seconds": {"60"}, "fit": {"fill"}, "sound": {"1"}}, true)
	_, page := h.ui("GET", at, nil, false)
	if !strings.Contains(page, ">Stream<") || !strings.Contains(page, u) {
		t.Fatal("the page doesn't list the stream")
	}
	h.ui("POST", "/ui/config", url.Values{"presentation": {id}}, true)
	var dc fleetapi.DesiredConfig
	h.do("GET", "/api/v1/device/config", er.APIKey, nil, 200, &dc)
	var doc map[string]any
	json.Unmarshal(dc.Config, &doc)
	set, err := roompres.Parse(mustJSON(t, doc["presentation"]))
	if err != nil {
		t.Fatal(err)
	}
	if sl := set.Presentations[0].Slides; len(sl) != 1 || sl[0].Type != roompres.TypeStream || sl[0].URL != u || sl[0].Seconds != 60 || sl[0].Fit != "fill" || !sl[0].Sound {
		t.Fatalf("sent: %+v", sl)
	}
}
