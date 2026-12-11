package web

import (
	"bytes"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/media"
)

func withMedia(lib **media.Library) func(*env, *Options) {
	return func(e *env, o *Options) {
		d := e.t.TempDir()
		*lib = media.New(filepath.Join(d, "presentations"), filepath.Join(d, "logos"), filepath.Join(d, "backgrounds"))
		o.Media = *lib
	}
}

func upload(t *testing.T, e *env, csrf, area, name string, data []byte) *http.Response {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("csrf_token", csrf)
	mw.WriteField("area", area)
	fw, _ := mw.CreateFormFile("files", name)
	fw.Write(data)
	mw.Close()
	req, _ := http.NewRequest("POST", e.srv.URL+"/media/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", e.srv.URL)
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func TestMediaUploadListDelete(t *testing.T) {
	var lib *media.Library
	e := newEnv(t, withMedia(&lib))
	csrf := e.setupAndLogin()
	var pic bytes.Buffer
	png.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 2, 2)))

	resp := upload(t, e, csrf, media.Logos, "Welcome.png", pic.Bytes())
	if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusSeeOther || !strings.Contains(loc, "msg=uploaded") {
		t.Fatalf("upload: %d %s", resp.StatusCode, loc)
	}
	if !strings.HasPrefix(resp.Header.Get("Location"), "/display/idle?") {
		t.Fatalf("upload should go back to the Idle screen page: %s", resp.Header.Get("Location"))
	}
	resp, _ = e.do("GET", "/media/logos/Welcome.png", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("thumbnail: %d", resp.StatusCode)
	}
	resp = upload(t, e, csrf, media.Logos, "x.html", []byte("<html><script>alert(1)</script>"))
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "error=media-type") {
		t.Fatalf("non-picture: %s", loc)
	}
	resp = upload(t, e, "wrong", media.Logos, "a.png", pic.Bytes())
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("csrf: %d", resp.StatusCode)
	}
	// The presentations' folder is the presentation player's: only its
	// own pages put pictures there.
	resp = upload(t, e, csrf, media.Presentations, "a.png", pic.Bytes())
	if fs, _ := lib.List(media.Presentations); len(fs) != 0 || resp.StatusCode == http.StatusSeeOther && !strings.Contains(resp.Header.Get("Location"), "error=") {
		t.Fatalf("upload to presentations: %d %v", resp.StatusCode, fs)
	}
	resp, _ = e.postForm("/media/delete", map[string][]string{"csrf_token": {csrf}, "area": {"logos"}, "name": {"Welcome.png"}})
	if fs, _ := lib.List(media.Logos); len(fs) != 0 || !strings.Contains(resp.Header.Get("Location"), "msg=deleted") {
		t.Fatalf("delete: %v", fs)
	}
}
