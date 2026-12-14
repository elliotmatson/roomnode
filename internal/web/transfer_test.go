package web

import (
	"bytes"
	"image"
	"image/png"
	"io"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/media"
	"github.com/elliotmatson/roomnode/internal/presentation"
)

// shortServer serves h with read and write timeouts far shorter than the
// transfers sent to it.
func shortServer(t *testing.T, h http.Handler) *httptest.Server {
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ReadTimeout = 200 * time.Millisecond
	srv.Config.WriteTimeout = 200 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

// slowly sends b in pieces over about 800ms.
func slowly(b []byte) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		const n = 8
		step := (len(b) + n - 1) / n
		for i := 0; i < len(b); i += step {
			time.Sleep(100 * time.Millisecond)
			if _, err := pw.Write(b[i:min(i+step, len(b))]); err != nil {
				return
			}
		}
		pw.Close()
	}()
	return pr
}

func TestLongTransfer(t *testing.T) {
	handler := func(long bool) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if long {
				longTransfer(w)
			}
			n, err := io.Copy(io.Discard, r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			time.Sleep(300 * time.Millisecond) // past WriteTimeout
			io.WriteString(w, strings.Repeat("x", int(n)))
		})
	}
	body := bytes.Repeat([]byte("b"), 4096)
	for _, long := range []bool{true, false} {
		srv := shortServer(t, handler(long))
		resp, err := http.Post(srv.URL, "application/octet-stream", slowly(body))
		var got []byte
		if err == nil {
			got, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		ok := err == nil && resp.StatusCode == http.StatusOK && len(got) == len(body)
		if long && !ok {
			t.Fatalf("with longTransfer: %v", err)
		}
		if !long && ok {
			t.Fatal("without longTransfer the slow transfer got through: the test proves nothing")
		}
	}
}

// A slow picture upload from a signed-in session gets past the server's
// timeouts, though Require reads the whole body for its CSRF token.
func TestSlowUpload(t *testing.T) {
	var lib *media.Library
	e := newEnv(t, withMedia(&lib))
	csrf := e.setupAndLogin()
	srv := shortServer(t, e.srv.Config.Handler)

	var pic bytes.Buffer
	png.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 64, 64)))
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("csrf_token", csrf)
	mw.WriteField("area", media.Logos)
	fw, _ := mw.CreateFormFile("files", "Slow.png")
	fw.Write(pic.Bytes())
	mw.Close()

	send := func(path string) (*http.Response, error) {
		req, _ := http.NewRequest("POST", srv.URL+path, slowly(body.Bytes()))
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Origin", srv.URL)
		return e.client.Do(req)
	}
	resp, err := send("/media/upload")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusSeeOther || !strings.Contains(loc, "msg=uploaded") {
		t.Fatalf("slow upload: %d %s", resp.StatusCode, loc)
	}
	// Signed out, the server's timeouts stand.
	e.client.Jar = nil
	if resp, err := send("/media/upload"); err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusSeeOther && strings.Contains(resp.Header.Get("Location"), "uploaded") {
			t.Fatal("a signed-out upload was taken")
		}
	}
}

// A presentation's pictures may be as big as the Idle screen's: its
// uploads aren't held to the 1 MB form limit.
func TestPresentationBigPicture(t *testing.T) {
	e := newEnv(t, func(e *env, o *Options) {
		d := e.t.TempDir()
		o.Media = media.New(filepath.Join(d, "presentations"), filepath.Join(d, "logos"), filepath.Join(d, "backgrounds"))
		o.Presentations = presentation.New(presentation.Options{Dir: filepath.Join(d, "presentations"), LocalPath: filepath.Join(d, "local.json")})
	})
	csrf := e.setupAndLogin()
	resp, _ := e.postForm(presentationsPath, url.Values{"csrf_token": {csrf}, "op": {"new"}, "name": {"Lobby"}})
	page := resp.Header.Get("Location")
	img := image.NewRGBA(image.Rect(0, 0, 800, 800))
	rand.New(rand.NewSource(1)).Read(img.Pix) // noise doesn't compress: about 2.5 MB
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("csrf_token", csrf)
	fw, _ := mw.CreateFormFile("files", "Big.png")
	png.Encode(fw, img)
	mw.Close()
	if body.Len() < 2*maxBody {
		t.Fatalf("the picture is only %d bytes", body.Len())
	}
	req, _ := http.NewRequest("POST", e.srv.URL+page, &body)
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
}
