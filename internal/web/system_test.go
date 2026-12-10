package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/sysconf"
)

type fakeApplier struct{ identity, ipv4 int }

func (f *fakeApplier) ApplyIdentity(context.Context) error               { f.identity++; return nil }
func (f *fakeApplier) SetIPv4(context.Context, sysconf.IPv4Config) error { f.ipv4++; return nil }

func withSystem(sec **sysconf.Section) func(*env, *Options) {
	return func(e *env, o *Options) {
		s := sysconf.New(e.t.TempDir(), &fakeApplier{}, nil)
		if err := e.store.Register(s); err != nil {
			e.t.Fatal(err)
		}
		s.MarkLoaded()
		o.NetworkPending, o.ConfirmNetwork = s.Pending, s.Confirm
		o.Zones = []string{"America/Chicago", "Europe/London"}
		*sec = s
	}
}

func TestSetupSavesNameAndZone(t *testing.T) {
	var sec *sysconf.Section
	e := newEnv(t, withSystem(&sec))
	_, body := e.do("GET", "/setup", nil, nil)
	if !strings.Contains(body, `name="name"`) || !strings.Contains(body, "America/Chicago") {
		t.Fatal("setup should ask for a name and time zone")
	}
	resp, _ := e.postForm("/setup", url.Values{"code": {e.auth.SetupCode()}, "password": {"supersecret"},
		"confirm": {"supersecret"}, "name": {"Chapel"}, "timezone": {"America/Chicago"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("setup: %d", resp.StatusCode)
	}
	b, _ := json.Marshal(sec.Get())
	var got sysconf.Settings
	json.Unmarshal(b, &got)
	if got.Name != "chapel" || got.Timezone != "America/Chicago" {
		t.Fatalf("saved %+v", got)
	}
}

func TestDevicePageHasSystemSettings(t *testing.T) {
	var sec *sysconf.Section
	e := newEnv(t, withSystem(&sec))
	e.setupAndLogin()
	for page, wants := range map[string][]string{
		"/system":         {"Name and time zone", `name="timezone"`},
		"/system/network": {"Connections", `name="address"`},
	} {
		_, body := e.do("GET", page, nil, nil)
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %q", page, want)
			}
		}
	}
	_, body := e.do("GET", "/", nil, nil)
	if strings.Contains(body, `/settings/system`) {
		t.Error("system should not be listed as a service")
	}
}
