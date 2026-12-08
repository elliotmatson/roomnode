package addons

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/elliotmatson/roomnode/internal/ui"
)

// publicMap is what the dashboard sees: Public, decoded like web does.
func publicMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(v)
	m := map[string]any{}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

// The dashboard's table editors round-trip through Set, and NUT
// passwords left blank keep their stored value.
func TestAddonTablesFromForms(t *testing.T) {
	r := newRig()
	nut := NewNUT(r.env)
	set(t, nut, `{"enabled":false,"driver":"usbhid-ups","port":"auto","users":[{"name":"mon","password":"s3cret","role":"secondary"}]}`)

	cur := publicMap(t, nut.Public())
	form := url.Values{
		"enabled": {""}, "ups_name": {"ups"}, "driver": {"usbhid-ups"}, "port": {"auto"},
		"listen":       {"0.0.0.0\n192.168.1.5:3494"},
		"users.0.name": {"mon"}, "users.0.password": {""}, "users.0.role": {"secondary"},
		"users.1.name": {"boss"}, "users.1.password": {"hunter22"}, "users.1.role": {"primary"},
	}
	next, errs := ui.Parse("", nut.Fields(), cur, form)
	if errs != nil {
		t.Fatal(errs)
	}
	raw, _ := json.Marshal(next)
	set(t, nut, string(raw))
	got := nut.Get().(NUTSettings)
	if len(got.Users) != 2 || got.Users[0].Password != "s3cret" || got.Users[1].Password != "hunter22" || got.Users[1].Role != "primary" {
		t.Fatalf("users = %+v", got.Users)
	}
	if len(got.Listen) != 2 || got.Listen[1] != "192.168.1.5:3494" {
		t.Fatalf("listen = %v", got.Listen)
	}
	// A new login without a password is refused by the section.
	form.Set("users.2.name", "nopw")
	next, _ = ui.Parse("", nut.Fields(), publicMap(t, nut.Public()), form)
	raw, _ = json.Marshal(next)
	if err := nut.Set(raw); err == nil {
		t.Fatal("user without a password accepted")
	}

	// The device column only offers adapters that are plugged in.
	dev := t.TempDir()
	for _, n := range []string{"ttyUSB0", "ttyUSB1"} {
		if err := os.WriteFile(filepath.Join(dev, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldDev := DevRoot
	DevRoot = dev
	t.Cleanup(func() { DevRoot = oldDev })
	ser := NewSer2net(r.env)
	next, errs = ui.Parse("", ser.Fields(), publicMap(t, ser.Public()), url.Values{
		"ports.0.device": {"/dev/ttyUSB0"}, "ports.0.tcp_port": {"2000"}, "ports.0.parity": {"none"},
		"ports.1.device": {"/dev/ttyUSB1"}, "ports.1.tcp_port": {"2001"}, "ports.1.baud": {"115200"}, "ports.1.parity": {"even"}, "ports.1.data_bits": {"7"},
		"ports.2.device": {""}, "ports.2.tcp_port": {""}, "ports.2.parity": {"none"}, // the blank row
	})
	if errs != nil {
		t.Fatal(errs)
	}
	raw, _ = json.Marshal(next)
	set(t, ser, string(raw))
	ports := ser.Get().(Ser2netSettings).Ports
	if len(ports) != 2 || ports[0].Baud != 9600 || ports[1].Baud != 115200 || ports[1].Parity != "even" || ports[1].DataBits != 7 {
		t.Fatalf("ports = %+v", ports)
	}
}
