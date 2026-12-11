package server

import (
	"net/url"
	"strings"
	"testing"
)

func TestPresentationExportImport(t *testing.T) {
	h := newHarness(t)
	h.upload("star.png", "image/png", []byte("\x89PNG star"))
	resp, _ := h.ui("POST", "/ui/presentations", url.Values{"name": {"Lobby"}}, true)
	at := resp.Header.Get("Location")
	h.ui("POST", at, url.Values{"do": {"add"}, "type": {"media"}, "content": {"star.png"}}, true)
	h.ui("POST", at, url.Values{"do": {"add"}, "type": {"stream"}, "url": {"https://live.example/hls/live.m3u8"}}, true)
	_, page := h.ui("GET", at, nil, false)
	if !strings.Contains(page, at+"/export") {
		t.Fatal("no Export link")
	}
	resp, zip := h.ui("GET", at+"/export", nil, false)
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Disposition"), "Lobby.zip") {
		t.Fatalf("export: %d %q", resp.StatusCode, resp.Header.Get("Content-Disposition"))
	}

	// Without the token: refused.
	csrf := session{token: h.admin}.CSRF()
	if resp, _ := h.raw("PUT", "/ui/presentations/import", "application/zip", strings.NewReader(zip), "Cookie", sessionCookie+"="+h.admin); resp.StatusCode != 403 {
		t.Fatalf("import without the token: %d", resp.StatusCode)
	}
	resp, out := h.raw("PUT", "/ui/presentations/import", "application/zip", strings.NewReader(zip), "Cookie", sessionCookie+"="+h.admin, "X-CSRF-Token", csrf, "Origin", h.ts.URL)
	if resp.StatusCode != 200 || !strings.Contains(out, `"next":"/ui/presentations/`) {
		t.Fatalf("import: %d %s", resp.StatusCode, out)
	}
	// The picture is already in Content: nothing new, and the copy uses it.
	if !strings.Contains(out, "notice=Imported.\"") {
		t.Fatalf("import added files: %s", out)
	}
	list, _ := h.srv.listPresentations(t.Context())
	if len(list) != 2 || len(list[0].Slides) != 2 || len(list[1].Slides) != 2 {
		t.Fatalf("presentations: %+v", list)
	}
	for _, p := range list {
		if p.Slides[0].Content != "star.png" {
			t.Fatalf("slide: %+v", p.Slides[0])
		}
	}
	if resp, out := h.raw("PUT", "/ui/presentations/import", "application/zip", strings.NewReader("hello"), "Cookie", sessionCookie+"="+h.admin, "X-CSRF-Token", csrf, "Origin", h.ts.URL); resp.StatusCode != 400 || !strings.Contains(out, "Not a roomnode presentation file") {
		t.Fatalf("bad file: %d %s", resp.StatusCode, out)
	}
}
