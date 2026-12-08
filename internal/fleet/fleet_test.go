package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestSetValidation(t *testing.T) {
	c := New(Options{Logger: quiet()})
	bad := []string{
		`{"enabled":true,"url":"ftp://x"}`,
		`{"enabled":true,"url":""}`,
		`{"enabled":false,"bogus":1}`,
		`{"ca_cert":"not pem"}`,
		`{"pin_sha256":"abcd"}`,
		`[]`,
	}
	for _, b := range bad {
		if err := c.Set(json.RawMessage(b)); err == nil {
			t.Errorf("accepted %s", b)
		}
	}
	if c.Get().(Settings).URL != "" {
		t.Fatal("rejected Set changed state")
	}
	ok := `{"enabled":true,"url":"https://orch.example/ ","enrollment_token":"rne_x"}`
	if err := c.Set(json.RawMessage(ok)); err != nil {
		t.Fatal(err)
	}
	if err := c.Set(json.RawMessage(ok)); err != nil {
		t.Fatal("Set not idempotent:", err)
	}
	if got := c.Get().(Settings).URL; got != "https://orch.example" {
		t.Fatalf("url normalised to %q", got)
	}
	if len(c.Fields()) == 0 || c.Name() != "fleet" {
		t.Fatal("schema")
	}
}

func TestNoUpdater(t *testing.T) {
	if err := (NoUpdater{}).Install(context.Background(), fleetapi.Update{}); !errors.Is(err, ErrUpdatesNotConfigured) {
		t.Fatal(err)
	}
}

func TestStripFleet(t *testing.T) {
	out, err := stripFleet(json.RawMessage(`{"fleet":{"url":"x"},"display":{"a":1}}`))
	if err != nil || string(out) != `{"display":{"a":1}}` {
		t.Fatalf("%s %v", out, err)
	}
}

// TLS server whose CA/pin we control.
func tlsServer(t *testing.T, hits *atomic.Int32) *httptest.Server {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/api/v1/enroll":
			json.NewEncoder(w).Encode(fleetapi.EnrollResponse{DeviceID: "d1", APIKey: "k"})
		case "/api/v1/device/heartbeat":
			json.NewEncoder(w).Encode(fleetapi.HeartbeatResponse{PollSeconds: 7})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestCAAndPin(t *testing.T) {
	var hits atomic.Int32
	ts := tlsServer(t, &hits)
	cert := ts.Certificate()
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	pin := hex.EncodeToString(sum[:])

	run := func(s Settings) (time.Duration, error) {
		c := New(Options{Logger: quiet(), CredentialPath: filepath.Join(t.TempDir(), "cred.json"), IPs: func() []string { return nil }})
		b, _ := json.Marshal(s)
		if err := c.Set(b); err != nil {
			t.Fatal(err)
		}
		return c.Tick(context.Background())
	}
	base := Settings{Enabled: true, URL: ts.URL, EnrollmentToken: "t"}

	if _, err := run(base); err == nil {
		t.Fatal("untrusted self-signed cert accepted without ca_cert")
	}
	s := base
	s.CACert = caPEM
	if d, err := run(s); err != nil || d != 7*time.Second {
		t.Fatalf("with CA: %v %v", d, err)
	}
	s.PinSHA256 = pin
	if _, err := run(s); err != nil {
		t.Fatalf("with matching pin: %v", err)
	}
	s.PinSHA256 = hex.EncodeToString(make([]byte, 32))
	if _, err := run(s); err == nil {
		t.Fatal("wrong pin accepted")
	}
}

func TestRunBacksOffAndStops(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "down", 503)
	}))
	defer ts.Close()
	c := New(Options{Logger: quiet(), Interval: time.Millisecond, MaxBackoff: time.Hour})
	c.Set(json.RawMessage(`{"enabled":true,"url":"` + ts.URL + `","enrollment_token":"t"}`))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	c.Run(ctx) // returns when ctx is done
	// First failure waits 2s, so only one request fits in 300ms.
	if n := hits.Load(); n != 1 {
		t.Fatalf("requests during backoff = %d", n)
	}
	if st := c.Status().(map[string]any); st["last_error"] == "" {
		t.Fatal("error not surfaced in Status")
	}
}

func TestPublicMasksEnrollmentToken(t *testing.T) {
	c := New(Options{CredentialPath: filepath.Join(t.TempDir(), "cred.json")})
	if err := c.Set(json.RawMessage(`{"enabled":false,"enrollment_token":"rne_secret"}`)); err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(c.Public()); strings.Contains(string(b), "rne_secret") {
		t.Fatalf("Public leaked token: %s", b)
	}
	if err := c.Set(json.RawMessage(`{"enabled":false,"enrollment_token":"********"}`)); err != nil {
		t.Fatal(err)
	}
	if got := c.Get().(Settings).EnrollmentToken; got != "rne_secret" {
		t.Fatalf("token after resubmit = %q", got)
	}
}
