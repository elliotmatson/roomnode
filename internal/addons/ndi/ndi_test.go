package ndi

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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type entry struct {
	name, body, link string
}

func tgz(t *testing.T, entries []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		if e.link != "" {
			h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, e.link, 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(e.body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// fakeSDK mimics NDI's layout: a tar.gz holding Install_NDI_SDK_v6_Linux.sh,
// a shell script with an embedded tar.gz after __NDI_ARCHIVE_BEGIN__.
func fakeSDK(t *testing.T) []byte {
	inner := tgz(t, []entry{
		{name: "NDI SDK for Linux/lib/x86_64-linux-gnu/libndi.so.6.1.1", body: "ELF-x86"},
		{name: "NDI SDK for Linux/lib/x86_64-linux-gnu/libndi.so.6", link: "libndi.so.6.1.1"},
		{name: "NDI SDK for Linux/lib/x86_64-linux-gnu/libndi.so", link: "../../../../etc/passwd"}, // hostile: skipped
		{name: "NDI SDK for Linux/lib/aarch64-rpi4-linux-gnueabi/libndi.so.6.1.1", body: "ELF-arm"},
		{name: "NDI SDK for Linux/include/Processing.NDI.Lib.h", body: "hdr"},
	})
	script := "#!/bin/sh\necho license...\nexit 0\n__NDI_ARCHIVE_BEGIN__\n" + string(inner)
	return tgz(t, []entry{{name: "Install_NDI_SDK_v6_Linux.sh", body: script}})
}

func serve(t *testing.T, body []byte) (*httptest.Server, *atomic.Int32) {
	var hits atomic.Int32
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write(body)
	}))
	t.Cleanup(ts.Close)
	return ts, &hits
}

func setJSON(t *testing.T, r *Runtime, v any) error {
	t.Helper()
	b, _ := json.Marshal(v)
	return r.Set(b)
}

func TestLicenseGateBlocksDownload(t *testing.T) {
	ts, hits := serve(t, fakeSDK(t))
	r := New(t.TempDir(), HTTPDownloader{Client: ts.Client()})
	if err := setJSON(t, r, map[string]any{"accept_license": false, "url": ts.URL + "/sdk.tgz", "arch_dir": "x86_64-linux-gnu"}); err != nil {
		t.Fatal(err)
	}
	r.Wait()
	if hits.Load() != 0 {
		t.Fatal("downloaded without license acceptance")
	}
	if st := r.Status().(Status); st.State != StateNotAccepted || st.LicenseURL == "" {
		t.Errorf("status = %+v", st)
	}
	var help string
	for _, f := range r.Fields() {
		if f.Key == "accept_license" {
			help = f.Help
		}
	}
	if !strings.Contains(help, LicenseURL) {
		t.Errorf("license URL missing from help: %q", help)
	}
}

func TestInstallExtractsLibraryAndIsIdempotent(t *testing.T) {
	sdk := fakeSDK(t)
	sum := sha256.Sum256(sdk)
	ts, hits := serve(t, sdk)
	dir := t.TempDir()
	r := New(dir, HTTPDownloader{Client: ts.Client()})
	s := map[string]any{"accept_license": true, "url": ts.URL + "/sdk.tgz", "arch_dir": "x86_64-linux-gnu",
		"sha256": hex.EncodeToString(sum[:]), "size": len(sdk)}
	if err := setJSON(t, r, s); err != nil {
		t.Fatal(err)
	}
	r.Wait()
	st := r.Status().(Status)
	if st.State != StateInstalled || st.Version != "6.1.1" {
		t.Fatalf("status = %+v", st)
	}
	if !slices.Equal(st.Files, []string{"libndi.so.6", "libndi.so.6.1.1"}) {
		t.Errorf("files = %v", st.Files)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "lib", "libndi.so.6")); string(b) != "ELF-x86" {
		t.Errorf("symlinked lib content = %q", b)
	}
	if _, err := os.Lstat(filepath.Join(dir, "lib", "libndi.so")); err == nil {
		t.Error("hostile symlink was extracted")
	}

	// Same settings again (e.g. at next boot, on a fresh Runtime): no download.
	r2 := New(dir, HTTPDownloader{Client: ts.Client()})
	if err := setJSON(t, r2, s); err != nil {
		t.Fatal(err)
	}
	r2.Wait()
	if hits.Load() != 1 || r2.Status().(Status).State != StateInstalled {
		t.Errorf("hits=%d status=%+v", hits.Load(), r2.Status())
	}

	// Revoking acceptance removes the runtime.
	s["accept_license"] = false
	if err := setJSON(t, r2, s); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "lib")); !os.IsNotExist(err) {
		t.Error("lib dir not removed after revoking license")
	}
}

func TestChecksumMismatchFails(t *testing.T) {
	ts, _ := serve(t, fakeSDK(t))
	dir := t.TempDir()
	r := New(dir, HTTPDownloader{Client: ts.Client()})
	setJSON(t, r, map[string]any{"accept_license": true, "url": ts.URL, "arch_dir": "x86_64-linux-gnu", "sha256": strings.Repeat("0", 64)})
	r.Wait()
	st := r.Status().(Status)
	if st.State != StateError || !strings.Contains(st.Error, "sha256 mismatch") {
		t.Errorf("status = %+v", st)
	}
	if _, err := os.Stat(filepath.Join(dir, "lib")); !os.IsNotExist(err) {
		t.Error("lib installed despite bad checksum")
	}
}

func TestWrongArchReported(t *testing.T) {
	ts, _ := serve(t, fakeSDK(t))
	r := New(t.TempDir(), HTTPDownloader{Client: ts.Client()})
	setJSON(t, r, map[string]any{"accept_license": true, "url": ts.URL, "arch_dir": "riscv64-linux-gnu"})
	r.Wait()
	if st := r.Status().(Status); st.State != StateError || !strings.Contains(st.Error, "riscv64") {
		t.Errorf("status = %+v", st)
	}
}

func TestSetRejectsBadInputUnchanged(t *testing.T) {
	r := New(t.TempDir(), nil)
	before := r.Get()
	for _, bad := range []string{
		`{"accept_license":true,"url":"http://downloads.ndi.tv/x.tgz"}`,
		`{"sha256":"xyz"}`,
		`{"arch_dir":"../etc"}`,
		`{"unknown":1}`,
	} {
		if err := r.Set(json.RawMessage(bad)); err == nil {
			t.Errorf("Set(%s) accepted", bad)
		}
	}
	r.Wait()
	if r.Get() != before || r.Status().(Status).State != StateNotAccepted {
		t.Errorf("state changed: %+v %+v", r.Get(), r.Status())
	}
}

// --- discovery ---

type fakeBrowser struct {
	results [][]string
	err     error
	calls   int
}

func (f *fakeBrowser) Browse(context.Context) ([]string, error) {
	f.calls++
	if f.calls > len(f.results) {
		return nil, f.err
	}
	return f.results[f.calls-1], f.err
}

func TestDiscoveryMergeTTLAndStatic(t *testing.T) {
	b := &fakeBrowser{results: [][]string{
		{"CAM1 (Studio)", " CAM2 (Studio) "},
		{"CAM1 (Studio)"},
		{"CAM1 (Studio)"},
	}}
	var got [][]string
	d := NewDiscovery(b, func(l []string) { got = append(got, l) }, nil)
	d.Static = []string{"REMOTE (Feed)", "CAM1 (Studio)"}
	d.TTL = time.Minute
	now := time.Unix(1000, 0)
	d.now = func() time.Time { return now }
	ctx := context.Background()

	d.Poll(ctx) // t=0: both seen
	now = now.Add(30 * time.Second)
	d.Poll(ctx) // CAM2 missing but within TTL: no change
	now = now.Add(45 * time.Second)
	d.Poll(ctx) // CAM2 unseen for 75s > TTL: dropped
	b.err = errors.New("network down")
	d.Poll(ctx) // error: list kept, no callback

	want := [][]string{
		{"CAM1 (Studio)", "CAM2 (Studio)", "REMOTE (Feed)"},
		{"CAM1 (Studio)", "REMOTE (Feed)"},
	}
	if len(got) != len(want) {
		t.Fatalf("callbacks = %v, want %v", got, want)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Errorf("callback %d = %v, want %v", i, got[i], want[i])
		}
	}
	if !slices.Equal(d.Sources(), want[1]) {
		t.Errorf("Sources = %v", d.Sources())
	}
}

func TestDiscoveryFirstPollAlwaysReports(t *testing.T) {
	calls := 0
	d := NewDiscovery(&fakeBrowser{results: [][]string{{}}}, func([]string) { calls++ }, nil)
	d.Poll(context.Background())
	if calls != 1 {
		t.Errorf("calls = %d", calls)
	}
}

func TestRefreshTriggersBrowseWithoutBlocking(t *testing.T) {
	polled := make(chan []string, 10)
	b := &fakeBrowser{results: [][]string{{"A (1)"}, {"A (1)", "B (2)"}}}
	d := NewDiscovery(b, func(l []string) { polled <- l }, nil)
	d.Interval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	<-polled
	d.Refresh()
	d.Refresh() // second call must not block
	select {
	case l := <-polled:
		if !slices.Equal(l, []string{"A (1)", "B (2)"}) {
			t.Errorf("after refresh = %v", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Refresh did not trigger a browse")
	}
}

// --- mDNS parsing ---

func name(labels ...string) []byte {
	var b []byte
	for _, l := range labels {
		b = append(b, byte(len(l)))
		b = append(b, l...)
	}
	return append(b, 0)
}

func rr(owner []byte, typ uint16, rdata []byte) []byte {
	b := append([]byte{}, owner...)
	b = binary.BigEndian.AppendUint16(b, typ)
	b = binary.BigEndian.AppendUint16(b, 1)
	b = binary.BigEndian.AppendUint32(b, 120)
	b = binary.BigEndian.AppendUint16(b, uint16(len(rdata)))
	return append(b, rdata...)
}

func TestParseResponse(t *testing.T) {
	msg := []byte{0, 0, 0x84, 0, 0, 1, 0, 3, 0, 0, 0, 1}
	msg = append(msg, buildQuery(ServiceName)[12:]...) // echo the question
	svcOff := len(msg)
	svc := name("_ndi", "_tcp", "local")
	// Answer 1: uncompressed.
	msg = append(msg, rr(svc, 12, name("STUDIO-PC (Camera 1)", "_ndi", "_tcp", "local"))...)
	// Answer 2: owner and target suffix compressed via pointers.
	ptr := []byte{0xC0 | byte(svcOff>>8), byte(svcOff)}
	_ = ptr
	qOff := 12 // the question name is also _ndi._tcp.local
	p := []byte{0xC0, byte(qOff)}
	target := append([]byte{byte(len("NUC.lan (Slides v2.1)"))}, "NUC.lan (Slides v2.1)"...)
	target = append(target, p...)
	msg = append(msg, rr(p, 12, target)...)
	// Answer 3: a PTR for another service is ignored.
	msg = append(msg, rr(name("_http", "_tcp", "local"), 12, name("web", "_http", "_tcp", "local"))...)
	// Additional: an A record, ignored.
	msg = append(msg, rr(name("studio-pc", "local"), 1, []byte{10, 0, 0, 5})...)

	got := ParseResponse(msg)
	want := []string{"STUDIO-PC (Camera 1)", "NUC.lan (Slides v2.1)"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	// Truncated and looping messages don't panic.
	for i := range msg {
		ParseResponse(msg[:i])
	}
	loop := []byte{0, 0, 0x84, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0xC0, 12}
	if ParseResponse(loop) != nil {
		t.Error("pointer loop parsed")
	}
}

func TestDiscoveryRemember(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ndi-sources.json")
	b := &fakeBrowser{results: [][]string{
		{"CAM1 (Studio)", "CAM2 (Studio)"},
		{"CAM1 (Studio)"},
		{"CAM1 (Studio)"},
	}}
	var got [][]string
	d := NewDiscovery(b, func(l []string) { got = append(got, l) }, nil)
	d.TTL = time.Minute
	now := time.Unix(1000, 0)
	d.now = func() time.Time { return now }
	d.Remember(path)
	ctx := context.Background()

	d.Poll(ctx)
	now = now.Add(2 * time.Minute)
	d.Poll(ctx) // CAM2 gone for 2 min: offline, still listed
	both := []string{"CAM1 (Studio)", "CAM2 (Studio)"}
	if !slices.Equal(d.Sources(), both) || len(got) != 1 {
		t.Fatalf("sources %v, callbacks %v", d.Sources(), got)
	}
	l := d.List()
	if !l[0].Online || l[1].Online || !l[1].Seen.Equal(time.Unix(1000, 0)) {
		t.Fatalf("list %+v", l)
	}

	// A restart remembers both, offline until seen.
	d2 := NewDiscovery(&fakeBrowser{}, nil, nil)
	d2.now = d.now
	d2.Remember(path)
	if !slices.Equal(d2.Sources(), both) || d2.List()[0].Online {
		t.Fatalf("after restart %+v", d2.List())
	}

	// Forget("") drops only the offline ones; Forget(name) drops that one.
	d.Forget("")
	if !slices.Equal(d.Sources(), []string{"CAM1 (Studio)"}) || len(got) != 2 {
		t.Fatalf("after forget offline: %v, %v", d.Sources(), got)
	}
	// An online source stays listed while it's online, but is forgotten:
	// once it goes away it's gone.
	d.Forget("CAM1 (Studio)")
	b.results, b.calls = nil, 0 // nothing more found
	now = now.Add(2 * time.Minute)
	d.Poll(ctx)
	if len(d.Sources()) != 0 {
		t.Fatalf("after forget: %v", d.Sources())
	}
}
