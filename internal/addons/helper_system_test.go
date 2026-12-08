package addons

import (
	"context"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/sysconf"
)

func TestHelperSystemOps(t *testing.T) {
	h, svc, run, _ := newTestHelper(t)
	c := HelperClient{Socket: startHelper(t, h)}
	ctx := context.Background()

	if err := c.ApplyIdentity(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(run.Calls, "\n"), SetHostnameScript) || !strings.Contains(strings.Join(svc.Calls, "\n"), "restart avahi-daemon.service") {
		t.Fatalf("%v %v", run.Calls, svc.Calls)
	}

	const uuid = "0f8a3c1e-2b4d-4e6f-8a9b-0c1d2e3f4a5b"
	run.Out["nmcli -t -f UUID,TYPE connection show --active"] = "11111111-2222-3333-4444-555555555555:loopback\n" + uuid + ":802-3-ethernet\n"
	run.Calls = nil
	err := c.SetIPv4(ctx, sysconf.IPv4Config{Method: "manual", Address: "192.168.1.50/24", Gateway: "192.168.1.1", DNS: []string{"1.1.1.1", "8.8.8.8"}})
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Join(run.Calls, "\n")
	for _, want := range []string{
		"nmcli connection modify " + uuid + " ipv4.method manual ipv4.addresses 192.168.1.50/24 ipv4.gateway 192.168.1.1 ipv4.dns 1.1.1.1 8.8.8.8 ipv4.ignore-auto-dns yes",
		"nmcli --wait 20 connection up " + uuid,
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing %q in\n%s", want, calls)
		}
	}
	run.Calls = nil
	if err := c.SetIPv4(ctx, sysconf.IPv4Config{Method: "auto"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(run.Calls, "\n"), "ipv4.method auto ipv4.addresses  ipv4.gateway  ipv4.dns  ipv4.ignore-auto-dns no") {
		t.Fatal(run.Calls)
	}

	// Anything odd is refused before nmcli runs.
	for _, bad := range []sysconf.IPv4Config{
		{Method: "manual", Address: "192.168.1.50/24 ipv4.method disabled"},
		{Method: "manual", Address: "192.168.1.50/24", DNS: []string{"1.1.1.1 +ipv6"}},
		{Method: "shared"},
		{Method: "auto", Address: "10.0.0.1/8"},
	} {
		run.Calls = nil
		if err := c.SetIPv4(ctx, bad); err == nil || len(run.Calls) != 0 {
			t.Errorf("%+v accepted (%v)", bad, run.Calls)
		}
	}
}
