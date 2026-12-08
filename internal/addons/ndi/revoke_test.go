package ndi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type gatedDownloader struct {
	body    []byte
	started chan struct{}
	release chan struct{}
}

func (g *gatedDownloader) Fetch(ctx context.Context, _ string, w io.Writer) (int64, error) {
	n, err := io.Copy(w, bytes.NewReader(g.body))
	close(g.started)
	<-g.release
	return n, err
}

// Revoking the license while a download finishes must leave nothing
// installed.
func TestRevokeDuringInstall(t *testing.T) {
	g := &gatedDownloader{body: fakeSDK(t), started: make(chan struct{}), release: make(chan struct{})}
	dir := t.TempDir()
	r := New(dir, g)
	if err := setJSON(t, r, map[string]any{"accept_license": true, "url": "https://x/sdk.tgz", "arch_dir": "x86_64-linux-gnu"}); err != nil {
		t.Fatal(err)
	}
	<-g.started
	if err := setJSON(t, r, map[string]any{"accept_license": false}); err != nil {
		t.Fatal(err)
	}
	close(g.release)
	r.Wait()
	if _, err := os.Stat(filepath.Join(dir, "lib")); err == nil {
		t.Fatal("library installed after the license was revoked")
	}
	if _, err := os.Stat(filepath.Join(dir, "installed.json")); err == nil {
		t.Fatal("installed.json written after revoke")
	}
	if st := r.Status().(Status); st.State != StateNotAccepted {
		t.Fatalf("status = %+v", st)
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".lib-*"))
	if len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
}

func TestExtractLimits(t *testing.T) {
	var many []entry
	for i := 0; i <= MaxLibFiles; i++ {
		many = append(many, entry{name: fmt.Sprintf("x/lib/x86_64-linux-gnu/libndi.so.6.%d", i), body: "ELF"})
	}
	_, err := extract(bytes.NewReader(tgz(t, many)), "x86_64-linux-gnu", t.TempDir(), 0, &extractLimit{bytes: MaxExtract, files: MaxLibFiles})
	if err == nil || !strings.Contains(err.Error(), "too many") {
		t.Fatalf("many files: %v", err)
	}
	big := []entry{{name: "x/lib/x86_64-linux-gnu/libndi.so.6", body: strings.Repeat("A", 100)}}
	_, err = extract(bytes.NewReader(tgz(t, big)), "x86_64-linux-gnu", t.TempDir(), 0, &extractLimit{bytes: 50, files: MaxLibFiles})
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("big file: %v", err)
	}
	// A regular file after a link of the same name replaces the link,
	// not the link's target.
	dst := t.TempDir()
	os.WriteFile(filepath.Join(dst, "libndi.so.6.1"), []byte("keep"), 0o644)
	swap := tgz(t, []entry{
		{name: "x/lib/x86_64-linux-gnu/libndi.so.6", link: "libndi.so.6.1"},
		{name: "x/lib/x86_64-linux-gnu/libndi.so.6", body: "new"},
	})
	if _, err := extract(bytes.NewReader(swap), "x86_64-linux-gnu", dst, 0, &extractLimit{bytes: MaxExtract, files: MaxLibFiles}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "libndi.so.6.1")); string(b) != "keep" {
		t.Fatalf("wrote through a link: %q", b)
	}
}
