package addons

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type member struct {
	name, body, link string
	typ              byte
	mode             int64
}

func tarGz(t *testing.T, ms []member) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, m := range ms {
		typ := m.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		mode := m.mode
		if mode == 0 {
			mode = 0o644
		}
		h := &tar.Header{Name: m.name, Typeflag: typ, Mode: mode, Linkname: m.link}
		if typ == tar.TypeReg {
			h.Size = int64(len(m.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(m.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// testRelease is a Release served from data by a fake fetcher.
func testRelease(t *testing.T, version string, data []byte) (*Release, Fetcher) {
	sum := sha256.Sum256(data)
	r := &Release{
		Name: "companion", Title: "Companion", Version: version, Unit: CompanionUnit,
		Assets: map[string]Asset{"amd64": {URL: "https://example.invalid/c-" + version + ".tgz", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}},
		Check:  []string{companionNode, companionMain},
	}
	return r, func(_ context.Context, u string, w io.Writer) error {
		if u != r.Assets["amd64"].URL {
			t.Errorf("fetched %s", u)
		}
		_, err := w.Write(data)
		return err
	}
}

func companionTree(extra ...member) []member {
	ms := []member{
		{name: "companion-x64/", typ: tar.TypeDir},
		{name: "companion-x64/resources/main.js", body: "console.log(1)"},
		{name: "companion-x64/resources/node-runtimes/node26/bin/node", body: "ELF", mode: 0o755},
		{name: "companion-x64/resources/node-runtimes/main", typ: tar.TypeSymlink, link: "node26"},
		{name: "companion-x64/chrome-sandbox", body: "x", mode: 0o4755},
	}
	return append(ms, extra...)
}

func newTestInstaller(t *testing.T, r *Release, fetch Fetcher) (*LocalInstaller, *FakeServices) {
	tmp := t.TempDir()
	svc := NewFakeServices()
	l := &LocalInstaller{BaseDir: filepath.Join(tmp, "addons"), UnitDir: filepath.Join(tmp, "unit"), Services: svc,
		Fetch: fetch, GOARCH: "amd64", Releases: map[string]*Release{r.Name: r}}
	return l, svc
}

func installNow(t *testing.T, l *LocalInstaller, name string) InstallStatus {
	t.Helper()
	if err := l.Install(context.Background(), name, Want{}); err != nil {
		t.Fatal(err)
	}
	l.Wait()
	st, err := l.InstallStatus(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestInstallReleaseAndSwapVersions(t *testing.T) {
	r, fetch := testRelease(t, "5.1.4", tarGz(t, companionTree()))
	l, svc := newTestInstaller(t, r, fetch)
	dir := filepath.Join(l.BaseDir, "companion")
	// Data an older roomnode kept here survives version pruning.
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o700); err != nil {
		t.Fatal(err)
	}

	st := installNow(t, l, "companion")
	if st.State != InstallDone || st.Installed != "5.1.4" || st.Summary() != "Companion 5.1.4 installed" {
		t.Fatalf("status = %+v", st)
	}
	if target, _ := os.Readlink(filepath.Join(dir, "current")); target != "5.1.4" {
		t.Errorf("current -> %q", target)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "current", companionNode)); err != nil || string(b) != "ELF" {
		t.Errorf("node through main link: %q %v", b, err)
	}
	fi, err := os.Stat(filepath.Join(dir, "5.1.4", "chrome-sandbox"))
	if err != nil || fi.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 || fi.Mode().Perm() != 0o755 {
		t.Errorf("setuid not dropped: %v %v", fi.Mode(), err)
	}
	if len(svc.Calls) != 0 {
		t.Errorf("restarted a unit that isn't there: %v", svc.Calls)
	}
	// Installing again is a no-op (nothing fetched).
	l.Fetch = func(context.Context, string, io.Writer) error { t.Error("fetched again"); return nil }
	if st := installNow(t, l, "companion"); st.State != InstallDone {
		t.Errorf("status = %+v", st)
	}

	// A new pin installs next to it, swaps "current", restarts the enabled
	// unit and drops the old version.
	if err := os.MkdirAll(l.UnitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.UnitDir, CompanionUnit), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2, fetch2 := testRelease(t, "5.2.0", tarGz(t, companionTree()))
	l.Releases["companion"], l.Fetch = r2, fetch2
	if st := installNow(t, l, "companion"); st.State != InstallDone || st.Installed != "5.2.0" {
		t.Fatalf("status = %+v", st)
	}
	if target, _ := os.Readlink(filepath.Join(dir, "current")); target != "5.2.0" {
		t.Errorf("current -> %q", target)
	}
	if _, err := os.Stat(filepath.Join(dir, "5.1.4")); !os.IsNotExist(err) {
		t.Error("old version kept")
	}
	if _, err := os.Stat(filepath.Join(dir, "data")); err != nil {
		t.Error("old data dir removed")
	}
	if !slices.Equal(svc.Calls, []string{"restart " + CompanionUnit}) {
		t.Errorf("calls = %v", svc.Calls)
	}
}

func TestInstallRefusesBadDownloads(t *testing.T) {
	good := tarGz(t, companionTree())
	cases := map[string]struct {
		data   []byte
		mutate func(*Release)
		want   string
	}{
		"checksum":    {good, func(r *Release) { a := r.Assets["amd64"]; a.SHA256 = strings.Repeat("0", 64); r.Assets["amd64"] = a }, "checksum"},
		"size":        {good, func(r *Release) { a := r.Assets["amd64"]; a.Size++; r.Assets["amd64"] = a }, "bytes, expected"},
		"traversal":   {tarGz(t, companionTree(member{name: "companion-x64/../../evil", body: "x"})), nil, "leaves the archive"},
		"absolute":    {tarGz(t, companionTree(member{name: "/etc/evil", body: "x"})), nil, "absolute"},
		"link out":    {tarGz(t, companionTree(member{name: "companion-x64/out", typ: tar.TypeSymlink, link: "../../../etc"})), nil, "leaves the archive"},
		"abs link":    {tarGz(t, companionTree(member{name: "companion-x64/out", typ: tar.TypeSymlink, link: "/etc"})), nil, "leaves the archive"},
		"via link":    {tarGz(t, companionTree(member{name: "companion-x64/d", typ: tar.TypeSymlink, link: "resources"}, member{name: "companion-x64/d/x", body: "x"})), nil, "goes through a link"},
		"hard link":   {tarGz(t, companionTree(member{name: "companion-x64/h", typ: tar.TypeLink, link: "companion-x64/resources/main.js"})), nil, "unsupported"},
		"device":      {tarGz(t, companionTree(member{name: "companion-x64/dev", typ: tar.TypeChar})), nil, "unsupported"},
		"no main":     {tarGz(t, companionTree()[:1]), nil, "has no"},
		"not gzip":    {[]byte("plain text"), nil, "gzip"},
		"no arch":     {good, func(r *Release) { delete(r.Assets, "amd64") }, "no download for amd64"},
		"dir as file": {tarGz(t, companionTree(member{name: "companion-x64/resources", body: "x"})), nil, "both a directory"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r, fetch := testRelease(t, "5.1.4", c.data)
			if c.mutate != nil {
				c.mutate(r)
			}
			l, _ := newTestInstaller(t, r, fetch)
			err := l.Install(context.Background(), "companion", Want{})
			if err == nil {
				l.Wait()
				st, _ := l.InstallStatus(context.Background(), "companion")
				if st.State != InstallFailed {
					t.Fatalf("status = %+v", st)
				}
				err = errors.New(st.Error)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
			dir := filepath.Join(l.BaseDir, "companion")
			if _, err := os.Lstat(filepath.Join(dir, "current")); err == nil {
				t.Error("current set after a failed install")
			}
			for _, leftover := range []string{".download", ".stage", "5.1.4"} {
				if _, err := os.Lstat(filepath.Join(dir, leftover)); err == nil {
					t.Errorf("%s left behind", leftover)
				}
			}
			if _, err := os.Lstat(filepath.Join(filepath.Dir(l.BaseDir), "evil")); err == nil {
				t.Error("wrote outside the install")
			}
		})
	}
}

func TestUnpackLimits(t *testing.T) {
	data := tarGz(t, companionTree(member{name: "companion-x64/big", body: strings.Repeat("x", 100)}))
	for _, lim := range []unpackLimits{{bytes: 50, files: 100}, {bytes: 1 << 20, files: 3}} {
		l := lim
		err := unpackTarGz(context.Background(), bytes.NewReader(data), t.TempDir(), 1, &l)
		if err == nil {
			t.Errorf("limit %+v not enforced", lim)
		}
	}
}

// asar builds an asar archive from a header and file data.
func asar(t *testing.T, header any, data string) []byte {
	js, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	pad := (4 - len(js)%4) % 4
	var b bytes.Buffer
	pickle := uint32(8 + len(js) + pad)
	for _, v := range []uint32{4, pickle, pickle - 4, uint32(len(js))} {
		binary.Write(&b, binary.LittleEndian, v)
	}
	b.Write(js)
	b.Write(make([]byte, pad))
	b.WriteString(data)
	return b.Bytes()
}

func TestUnpackAsar(t *testing.T) {
	dir := t.TempDir()
	unpacked := filepath.Join(dir, "app.asar.unpacked")
	if err := os.MkdirAll(filepath.Join(unpacked, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unpacked, "dist", "native.node"), []byte("NATIVE"), 0o644); err != nil {
		t.Fatal(err)
	}
	hdr := map[string]any{"files": map[string]any{
		"package.json": map[string]any{"size": 2, "offset": "0"},
		"dist": map[string]any{"files": map[string]any{
			"main.js":     map[string]any{"size": 5, "offset": "2", "executable": true},
			"native.node": map[string]any{"size": 6, "unpacked": true},
			"alias.js":    map[string]any{"link": "dist/main.js"},
		}},
	}}
	arch := filepath.Join(dir, "app.asar")
	if err := os.WriteFile(arch, asar(t, hdr, "{}hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	if err := unpackAsar(arch, unpacked, out, &unpackLimits{bytes: 1 << 20, files: 100}); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]string{"package.json": "{}", "dist/main.js": "hello", "dist/native.node": "NATIVE", "dist/alias.js": "hello"} {
		if b, err := os.ReadFile(filepath.Join(out, f)); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v", f, b, err)
		}
	}
	if fi, _ := os.Stat(filepath.Join(out, "dist", "main.js")); fi.Mode().Perm() != 0o755 {
		t.Errorf("main.js mode %v", fi.Mode())
	}

	bad := map[string]any{
		"name":   map[string]any{"files": map[string]any{"../x": map[string]any{"size": 1, "offset": "0"}}},
		"offset": map[string]any{"files": map[string]any{"x": map[string]any{"size": 100, "offset": "0"}}},
		"link":   map[string]any{"files": map[string]any{"x": map[string]any{"link": "../../etc/passwd"}}},
		"neg":    map[string]any{"files": map[string]any{"x": map[string]any{"size": -1, "offset": "0"}}},
	}
	for name, h := range bad {
		a := filepath.Join(dir, name+".asar")
		if err := os.WriteFile(a, asar(t, h, "{}hello"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := unpackAsar(a, unpacked, filepath.Join(dir, "out-"+name), &unpackLimits{bytes: 1 << 20, files: 100}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The pins must stay well-formed: an https URL, a SHA-256 and a size for
// each architecture roomnode images are built for.
func TestReleasePins(t *testing.T) {
	for name, r := range Releases {
		if r.Name != name || !buildVersionRe.MatchString(r.Version) || r.Unit == "" || r.Product == "" {
			t.Errorf("%s: %+v", name, r)
		}
		for _, arch := range []string{"amd64", "arm64"} {
			a, ok := r.Assets[arch]
			if !ok || a.Unverified || !strings.HasPrefix(a.URL, "https://") || len(a.SHA256) != 64 || a.Size <= 0 || a.Size > maxReleaseDownload {
				t.Errorf("%s/%s: %+v", name, arch, a)
			}
			if _, err := hex.DecodeString(a.SHA256); err != nil {
				t.Errorf("%s/%s sha256: %v", name, arch, err)
			}
		}
	}
}
