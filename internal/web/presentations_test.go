package web

import (
	"bytes"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/media"
	"github.com/elliotmatson/roomnode/internal/presentation"
)

func TestLocalPresentationPages(t *testing.T) {
	var pres *presentation.Player
	e := newEnv(t, func(e *env, o *Options) {
		d := e.t.TempDir()
		o.Media = media.New(filepath.Join(d, "presentations"), filepath.Join(d, "logos"), filepath.Join(d, "backgrounds"))
		pres = presentation.New(presentation.Options{Dir: filepath.Join(d, "presentations"), LocalPath: filepath.Join(d, "local.json")})
		o.Presentations = pres
	})
	csrf := e.setupAndLogin()

	// The old Slides page leads to Presentations.
	resp, _ := e.do("GET", "/display/slides", nil, nil)
	if resp.Header.Get("Location") != "/display/presentations" {
		t.Fatalf("old page: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	_, body := e.do("GET", "/display/presentations", nil, nil)
	if !strings.Contains(body, "None yet.") || !strings.Contains(body, "New presentation") {
		t.Fatal("empty list page")
	}
	resp, _ = e.postForm("/display/presentations", map[string][]string{"csrf_token": {csrf}, "op": {"new"}, "name": {"Lobby"}})
	page := resp.Header.Get("Location")
	if !strings.HasPrefix(page, "/display/presentations/"+presentation.LocalPrefix) {
		t.Fatalf("new: %s", page)
	}
	id := strings.TrimPrefix(page, "/display/presentations/")

	// Upload two pictures.
	var pic bytes.Buffer
	png.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	var other bytes.Buffer
	png.Encode(&other, image.NewRGBA(image.Rect(0, 0, 3, 3)))
	var body2 bytes.Buffer
	mw := multipart.NewWriter(&body2)
	mw.WriteField("csrf_token", csrf)
	for name, b := range map[string][]byte{"Welcome.png": pic.Bytes(), "Second.png": other.Bytes()} {
		fw, _ := mw.CreateFormFile("files", name)
		fw.Write(b)
	}
	mw.Close()
	req, _ := http.NewRequest("POST", e.srv.URL+page, &body2)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", e.srv.URL)
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !strings.Contains(resp.Header.Get("Location"), "msg=uploaded") {
		t.Fatalf("upload: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	pr, _ := pres.Local(id)
	if len(pr.Slides) != 2 {
		t.Fatalf("slides: %+v", pr.Slides)
	}
	_, body = e.do("GET", page, nil, nil)
	if !strings.Contains(body, "/presentations/media/"+pr.Slides[0].SHA256) || !strings.Contains(body, "Delete presentation") {
		t.Fatal("presentation page lacks its pictures")
	}
	resp, _ = e.do("GET", "/presentations/media/"+pr.Slides[0].SHA256, nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("thumbnail: %d", resp.StatusCode)
	}

	// Settings, a slide off, moved and removed.
	resp, _ = e.postForm(page, map[string][]string{"csrf_token": {csrf}, "op": {"save"}, "name": {"Lobby loop"}, "seconds": {"6"}, "transition": {"none"}})
	if !strings.Contains(resp.Header.Get("Location"), "msg=saved") {
		t.Fatalf("save: %s", resp.Header.Get("Location"))
	}
	resp, _ = e.postForm(page, map[string][]string{"csrf_token": {csrf}, "op": {"save"}, "name": {"Lobby loop"}, "seconds": {"0"}})
	if !strings.Contains(resp.Header.Get("Location"), "error=pres-seconds") {
		t.Fatalf("bad seconds: %s", resp.Header.Get("Location"))
	}
	e.postForm(page, map[string][]string{"csrf_token": {csrf}, "op": {"off"}, "slide": {"0"}})
	e.postForm(page, map[string][]string{"csrf_token": {csrf}, "op": {"down"}, "slide": {"0"}})
	pr, _ = pres.Local(id)
	if pr.Name != "Lobby loop" || pr.Seconds != 6 || pr.Transition != presentation.TransitionNone || !pr.Slides[1].Off || pr.Slides[0].Off {
		t.Fatalf("after edits: %+v", pr)
	}
	e.postForm(page, map[string][]string{"csrf_token": {csrf}, "op": {"remove"}, "slide": {"1"}})
	if pr, _ = pres.Local(id); len(pr.Slides) != 1 {
		t.Fatalf("after remove: %+v", pr.Slides)
	}

	// The default plays it.
	e.postForm("/display/presentations", map[string][]string{"csrf_token": {csrf}, "op": {"default"}, "default": {id}})
	if pres.PlayingID() != id {
		t.Fatal("default not set")
	}
	_, body = e.do("GET", "/display/presentations", nil, nil)
	if !strings.Contains(body, ">Lobby loop</a>") || !strings.Contains(body, "Playing") {
		t.Fatal("list page")
	}

	// Delete.
	resp, _ = e.postForm(page, map[string][]string{"csrf_token": {csrf}, "op": {"delete"}})
	if !strings.Contains(resp.Header.Get("Location"), "msg=deleted") || len(pres.List()) != 0 {
		t.Fatalf("delete: %s", resp.Header.Get("Location"))
	}
	resp, _ = e.do("GET", page, nil, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("deleted page: %d", resp.StatusCode)
	}
}

func TestLocalSchedulePage(t *testing.T) {
	var pres *presentation.Player
	e := newEnv(t, func(e *env, o *Options) {
		d := e.t.TempDir()
		o.Media = media.New(filepath.Join(d, "presentations"), filepath.Join(d, "logos"), filepath.Join(d, "backgrounds"))
		pres = presentation.New(presentation.Options{Dir: filepath.Join(d, "presentations"), LocalPath: filepath.Join(d, "local.json")})
		o.Presentations = pres
	})
	csrf := e.setupAndLogin()
	id, _ := pres.CreateLocal("Lobby")
	_, body := e.do("GET", "/display/presentations", nil, nil)
	if !strings.Contains(body, `name="s0.start"`) || strings.Contains(body, "This week") {
		t.Fatal("schedule form missing, or a week view with nothing set")
	}
	form := map[string][]string{"csrf_token": {csrf}, "op": {"schedule"}, "default": {""}, "sched_rows": {"1"},
		"s0.kind": {"weekly"}, "s0.days": {"sun", "mon"}, "s0.start": {"09:00"}, "s0.end": {"12:00"}, "s0.playing": {id}}
	resp, _ := e.postForm("/display/presentations", form)
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "msg=saved") {
		t.Fatalf("save: %d %s", resp.StatusCode, loc)
	}
	if s := pres.LocalSchedule(); len(s) != 1 || s[0].Playing != id {
		t.Fatalf("schedule: %+v", s)
	}
	_, body = e.do("GET", "/display/presentations", nil, nil)
	if !strings.Contains(body, "This week") || !strings.Contains(body, "Lobby 09:00–12:00") {
		t.Fatal("week view missing")
	}
	form["s0.end"] = []string{""}
	resp, _ = e.postForm("/display/presentations", form)
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "error=pres-sched-1") {
		t.Fatalf("bad line: %s", loc)
	}
	_, body = e.do("GET", "/display/presentations?error=pres-sched-1", nil, nil)
	if !strings.Contains(body, "Check schedule line 1") {
		t.Fatal("error text missing")
	}
}

func TestPlaceholderPage(t *testing.T) {
	var pres *presentation.Player
	e := newEnv(t, func(e *env, o *Options) {
		d := e.t.TempDir()
		o.Media = media.New(filepath.Join(d, "presentations"), filepath.Join(d, "logos"), filepath.Join(d, "backgrounds"))
		pres = presentation.New(presentation.Options{Dir: filepath.Join(d, "presentations"), LocalPath: filepath.Join(d, "local.json")})
		o.Presentations = pres
	})
	csrf := e.setupAndLogin()
	id, _ := pres.CreateLocal("Lobby")
	page := "/display/presentations/" + id
	resp, _ := e.postForm(page, map[string][]string{"csrf_token": {csrf}, "op": {"placeholder"}, "note": {"Christmas times"}})
	if !strings.Contains(resp.Header.Get("Location"), "msg=saved") {
		t.Fatalf("add: %s", resp.Header.Get("Location"))
	}
	_, body := e.do("GET", page, nil, nil)
	if !strings.Contains(body, "Christmas times") || !strings.Contains(body, `name="fill" value="0"`) || strings.Contains(body, "data-carousel") {
		t.Fatal("placeholder not listed, or a preview with no pictures")
	}
	// Fill it with a picture.
	var pic bytes.Buffer
	png.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("csrf_token", csrf)
	mw.WriteField("fill", "0")
	fw, _ := mw.CreateFormFile("files", "Christmas.png")
	fw.Write(pic.Bytes())
	mw.Close()
	req, _ := http.NewRequest("POST", e.srv.URL+page, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", e.srv.URL)
	r, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if !strings.Contains(r.Header.Get("Location"), "msg=uploaded") {
		t.Fatalf("fill: %s", r.Header.Get("Location"))
	}
	if pr, _ := pres.Local(id); len(pr.Slides) != 1 || pr.Slides[0].Type != presentation.TypeImage {
		t.Fatalf("slides: %+v", pr.Slides)
	}
}

func TestScalingPage(t *testing.T) {
	var pres *presentation.Player
	e := newEnv(t, func(e *env, o *Options) {
		d := e.t.TempDir()
		o.Media = media.New(filepath.Join(d, "presentations"), filepath.Join(d, "logos"), filepath.Join(d, "backgrounds"))
		pres = presentation.New(presentation.Options{Dir: filepath.Join(d, "presentations"), LocalPath: filepath.Join(d, "local.json")})
		o.Presentations = pres
	})
	csrf := e.setupAndLogin()
	id, _ := pres.CreateLocal("Lobby")
	pic := filepath.Join(t.TempDir(), "a.jpg")
	os.WriteFile(pic, []byte("a"), 0o644)
	if err := pres.AddPicture(id, pic, "a.jpg"); err != nil {
		t.Fatal(err)
	}
	page := "/display/presentations/" + id
	e.postForm(page, map[string][]string{"csrf_token": {csrf}, "op": {"save"}, "name": {"Lobby"}, "transition": {"fade"}, "fit": {"fill"}})
	e.postForm(page, map[string][]string{"csrf_token": {csrf}, "op": {"fit"}, "slide": {"0"}, "fit": {"stretch"}})
	pr, _ := pres.Local(id)
	if pr.Fit != presentation.FitFill || pr.Slides[0].Fit != presentation.FitStretch {
		t.Fatalf("fit %q, slide %q", pr.Fit, pr.Slides[0].Fit)
	}
	_, body := e.do("GET", page, nil, nil)
	if !strings.Contains(body, `<option value="fill" selected>Fill</option>`) || !strings.Contains(body, `<option value="stretch" selected>Stretch</option>`) {
		t.Fatal("page doesn't show the scaling")
	}
}

func TestStoragePage(t *testing.T) {
	var pres *presentation.Player
	e := newEnv(t, func(e *env, o *Options) {
		d := e.t.TempDir()
		o.Media = media.New(filepath.Join(d, "presentations"), filepath.Join(d, "logos"), filepath.Join(d, "backgrounds"))
		pres = presentation.New(presentation.Options{Dir: filepath.Join(d, "presentations"), LocalPath: filepath.Join(d, "local.json")})
		o.Presentations = pres
	})
	csrf := e.setupAndLogin()
	pres.Set([]byte(`{"playing":"p","presentations":[{"id":"p","name":"Lobby","slides":[{"type":"image","content":"a.jpg","sha256":"` + strings.Repeat("a", 64) + `"}]}]}`))
	_, body := e.do("GET", "/display/presentations", nil, nil)
	for _, want := range []string{"Problems", "Lobby is playing but has no slides that can play.", `name="keep_free"`, `value="1"`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	resp, _ := e.postForm("/display/presentations", map[string][]string{"csrf_token": {csrf}, "op": {"storage"}, "keep_free": {"2.5"}})
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "msg=saved") || pres.Reserve() != 5<<29 {
		t.Fatalf("keep free: %s, %d", loc, pres.Reserve())
	}
	resp, _ = e.postForm("/display/presentations", map[string][]string{"csrf_token": {csrf}, "op": {"storage"}, "keep_free": {"-1"}})
	if !strings.Contains(resp.Header.Get("Location"), "error=pres-keep") {
		t.Fatal("a negative Keep free was accepted")
	}
}

func TestStreamOnRoomPage(t *testing.T) {
	var pres *presentation.Player
	e := newEnv(t, func(e *env, o *Options) {
		d := e.t.TempDir()
		o.Media = media.New(filepath.Join(d, "presentations"), filepath.Join(d, "logos"), filepath.Join(d, "backgrounds"))
		pres = presentation.New(presentation.Options{Dir: filepath.Join(d, "presentations"), LocalPath: filepath.Join(d, "local.json")})
		o.Presentations = pres
	})
	csrf := e.setupAndLogin()
	id, _ := pres.CreateLocal("Lobby")
	page := "/display/presentations/" + id
	resp, _ := e.postForm(page, map[string][]string{"csrf_token": {csrf}, "op": {"stream"}, "url": {"live.m3u8"}})
	if !strings.Contains(resp.Header.Get("Location"), "error=pres-stream") {
		t.Fatalf("bad address: %s", resp.Header.Get("Location"))
	}
	e.postForm(page, map[string][]string{"csrf_token": {csrf}, "op": {"stream"}, "url": {"https://live.example/hls/live.m3u8"}})
	_, body := e.do("GET", page, nil, nil)
	if !strings.Contains(body, "Stream · live.example") || strings.Contains(body, "data-carousel") {
		t.Fatal("stream not listed, or a picture preview with no pictures")
	}
	if !strings.Contains(body, `<option value="" selected>Muted</option>`) {
		t.Error("a new stream isn't muted")
	}
	e.postForm(page, map[string][]string{"csrf_token": {csrf}, "op": {"sound"}, "slide": {"0"}, "sound": {"1"}})
	if pr, _ := pres.Local(id); !pr.Slides[0].Sound {
		t.Fatal("sound not saved")
	}
	if _, body = e.do("GET", page, nil, nil); !strings.Contains(body, `<option value="1" selected>Sound on</option>`) {
		t.Error("the page doesn't show the sound on")
	}
	_, list := e.do("GET", "/display/presentations", nil, nil)
	if !strings.Contains(list, "used by presentations") {
		t.Error("Storage doesn't count presentations")
	}
}

func TestExportImportPages(t *testing.T) {
	var pres *presentation.Player
	e := newEnv(t, func(e *env, o *Options) {
		d := e.t.TempDir()
		o.Media = media.New(filepath.Join(d, "presentations"), filepath.Join(d, "logos"), filepath.Join(d, "backgrounds"))
		pres = presentation.New(presentation.Options{Dir: filepath.Join(d, "presentations"), LocalPath: filepath.Join(d, "local.json")})
		o.Presentations = pres
	})
	csrf := e.setupAndLogin()
	id, _ := pres.CreateLocal("Lobby: main/side")
	pres.AddStream(id, "https://live.example/hls/live.m3u8")
	resp, body := e.do("GET", "/display/presentations/"+id+"/export", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Disposition"), `filename="Lobby- main-side.zip"`) {
		t.Fatalf("export: %d %q", resp.StatusCode, resp.Header.Get("Content-Disposition"))
	}
	resp, out := e.do("PUT", "/display/presentations/import", strings.NewReader(body), map[string]string{"X-CSRF-Token": csrf, "Content-Type": "application/zip"})
	if resp.StatusCode != 200 || !strings.Contains(out, `"next":"/display/presentations/local-`) {
		t.Fatalf("import: %d %s", resp.StatusCode, out)
	}
	if n := len(pres.List()); n != 2 {
		t.Fatalf("%d presentations after import", n)
	}
	resp, out = e.do("PUT", "/display/presentations/import", strings.NewReader("hello"), map[string]string{"X-CSRF-Token": csrf})
	if resp.StatusCode != 400 || !strings.Contains(out, "Not a roomnode presentation file") {
		t.Fatalf("bad file: %d %s", resp.StatusCode, out)
	}
	resp, _ = e.do("PUT", "/display/presentations/import", strings.NewReader(body), nil)
	if resp.StatusCode != 403 {
		t.Fatalf("import without the token: %d", resp.StatusCode)
	}
}
