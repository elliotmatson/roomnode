package addons

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/sysconf"
)

// fakePTPPort makes port look like a NIC with a PTP clock (or not).
func fakePTPPort(t *testing.T, port string, clock bool) {
	t.Helper()
	old := aes67SysNet
	aes67SysNet = t.TempDir()
	t.Cleanup(func() { aes67SysNet = old })
	dir := filepath.Join(aes67SysNet, port, "device", "ptp")
	if clock {
		dir = filepath.Join(dir, "ptp0")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestAES67Apply(t *testing.T) {
	fakePTPPort(t, "eno1", true)
	old := AES67ConfDir
	AES67ConfDir = t.TempDir()
	t.Cleanup(func() { AES67ConfDir = old })

	r := newRig()
	a := NewAES67(r.env)
	set(t, a, `{"enabled":true,"port":"eno1","send":true,"send_name":"Chapel","receive":"Stage mix"}`)

	unit, _ := r.fs.ReadFile("/run/systemd/system/" + PTP4LUnit)
	if !strings.Contains(string(unit), "ExecStart=/usr/sbin/ptp4l -f /var/lib/roomnode/addons/aes67/ptp4l.conf -i eno1\n") ||
		!strings.Contains(string(unit), "PartOf="+AES67Unit) {
		t.Errorf("ptp4l unit:\n%s", unit)
	}
	main, _ := r.fs.ReadFile("/run/systemd/system/" + AES67Unit)
	if !strings.Contains(string(main), "User=roomnode") || !strings.Contains(string(main), "$$(id -u)") || !strings.Contains(string(main), "LimitRTPRIO=95") {
		t.Errorf("aes67 unit:\n%s", main)
	}
	if c, _ := r.fs.ReadFile("/var/lib/roomnode/addons/aes67/ptp4l.conf"); string(c) != ptp4lConf {
		t.Errorf("ptp4l.conf %q", c)
	}
	conf, err := os.ReadFile(filepath.Join(AES67ConfDir, "pipewire-aes67.conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`clock.interface = "eno1"`,
		`sess.name = "Chapel"`,
		"destination.ip = " + defaultSendAddress("Chapel"),
		`node.description = "AES67 network: Chapel"`,
		`rtp.session = "Stage mix"`,
		`media.class = "Stream/Output/Audio"`,
	} {
		if !strings.Contains(string(conf), want) {
			t.Errorf("pipewire config lacks %q", want)
		}
	}
	if !hasCall(r.svc.Calls, "start "+AES67Unit) || !hasCall(r.svc.Calls, "restart "+AES67Unit) {
		t.Errorf("svc = %v", r.svc.Calls)
	}

	// The helper writes exactly these files, and nothing else under those names.
	h, _, _, _ := newTestHelper(t)
	if err := h.checkUnitBody(PTP4LUnit, ptp4lUnit(filepath.Join(h.BaseDir, "aes67"), "eno1")); err != nil {
		t.Error(err)
	}
	if err := h.checkUnitBody(AES67Unit, aes67Unit(AES67ConfDir)); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{
		ptp4lUnit(filepath.Join(h.BaseDir, "aes67"), "eno1;reboot"),
		strings.Replace(ptp4lUnit(filepath.Join(h.BaseDir, "aes67"), "eno1"), "Restart=on-failure", "ExecStartPost=/bin/sh -c id", 1),
	} {
		if h.checkUnitBody(PTP4LUnit, bad) == nil {
			t.Errorf("helper accepted\n%s", bad)
		}
	}
	if h.checkUnitBody(AES67Unit, strings.Replace(aes67Unit(AES67ConfDir), "User=roomnode", "User=root", 1)) == nil {
		t.Error("helper accepted the AES67 unit as root")
	}
	if checkGeneratedConfig("aes67/ptp4l.conf", []byte(ptp4lConf)) != nil || checkGeneratedConfig("aes67/ptp4l.conf", []byte(ptp4lConf+"x\n")) == nil {
		t.Error("ptp4l.conf check")
	}

	// Saving again unchanged doesn't restart; turning it off stops it.
	r.svc.Calls = nil
	set(t, a, `{"enabled":true,"port":"eno1","send":true,"send_name":"Chapel","receive":"Stage mix"}`)
	if hasCall(r.svc.Calls, "restart "+AES67Unit) {
		t.Errorf("restarted with nothing changed: %v", r.svc.Calls)
	}
	set(t, a, `{"enabled":false}`)
	if !hasCall(r.svc.Calls, "stop "+AES67Unit) {
		t.Errorf("svc = %v", r.svc.Calls)
	}
}

func TestAES67Validate(t *testing.T) {
	fakePTPPort(t, "eno1", false)
	r := newRig()
	a := NewAES67(r.env)
	for js, want := range map[string]string{
		`{"enabled":true}`:                 "choose the network port",
		`{"enabled":true,"port":"eno1"}`:   "no PTP hardware clock",
		`{"port":"eno1;x"}`:                "isn't valid",
		`{"send_name":"a\"b"}`:             "without quotes",
		`{"receive":"x\\y"}`:               "without quotes",
		`{"send_address":"10.0.0.1"}`:      "IPv4 multicast",
		`{"send_address":"239.69.1.2; x"}`: "IPv4 multicast",
	} {
		err := a.Set([]byte(js))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", js, err, want)
		}
	}
	// Sending off: no sink in the config.
	if strings.Contains(RenderAES67PipeWire(AES67Settings{Port: "eno1"}), "rtp-sink") {
		t.Error("a sink without sending")
	}
}

// sap builds a SAP announcement of an SDP session.
func sap(deletion bool, sdp string) []byte {
	b := []byte{0x20, 0, 0x12, 0x34, 10, 0, 42, 7}
	if deletion {
		b[0] |= 0x04
	}
	b = append(b, "application/sdp\x00"...)
	return append(b, sdp...)
}

func TestSAP(t *testing.T) {
	sapMu.Lock()
	sapSeen = map[string]SAPStream{}
	sapMu.Unlock()
	sdp := "v=0\r\no=- 1311738121 1311738121 IN IP4 10.0.42.50\r\ns=Stage mix\r\nc=IN IP4 239.69.83.67/32\r\nt=0 0\r\nm=audio 5004 RTP/AVP 98\r\n"
	sapPacket(sap(false, sdp), time.Now())
	// Without a payload type, and an IPv6 origin, are read too.
	v6 := append([]byte{0x30, 0, 0, 1}, make([]byte, 16)...)
	v6 = append(v6, "v=0\no=- 9 9 IN IP4 10.0.42.51\ns=Choir\nc=IN IP4 239.69.1.2/32\n"...)
	sapPacket(v6, time.Now())
	// Junk is ignored.
	sapPacket([]byte{0x20, 0xff, 0, 0}, time.Now())
	sapPacket(sap(false, "v=0\no=- 1 1 IN IP4 10.0.0.9\ns=bad\"name\n"), time.Now())

	got := sapStreams()
	if len(got) != 2 || got[0].Name != "Choir" || got[1] != (SAPStream{Name: "Stage mix", Address: "239.69.83.67", From: "10.0.42.50", Seen: got[1].Seen}) {
		t.Fatalf("streams %+v", got)
	}
	if c := aes67StreamChoices("Gone"); len(c) != 4 || c[2].Label != "Stage mix (239.69.83.67)" || c[3].Label != "Gone (not seen now)" {
		t.Errorf("choices %+v", c)
	}
	sapPacket(sap(true, sdp), time.Now())
	if got := sapStreams(); len(got) != 1 {
		t.Errorf("after deletion: %+v", got)
	}
	// Old announcements are forgotten.
	sapMu.Lock()
	s := sapSeen["- 9 9 IN IP4 10.0.42.51"]
	s.Seen = time.Now().Add(-sapForget - time.Second)
	sapSeen["- 9 9 IN IP4 10.0.42.51"] = s
	sapMu.Unlock()
	if got := sapStreams(); len(got) != 0 {
		t.Errorf("stale stream kept: %+v", got)
	}
}

// A VLAN can carry AES67: it uses its port's PTP clock.
func TestAES67VLAN(t *testing.T) {
	fakePTPPort(t, "eno1", true)
	old := sysconf.PortList
	sysconf.PortList = func() []sysconf.PortInfo { return []sysconf.PortInfo{{Name: "eno1", Label: "Ethernet"}} }
	t.Cleanup(func() { sysconf.PortList = old })
	sys := sysconf.New(t.TempDir(), nil, nil)
	if err := sys.Set([]byte(`{"eno1.vlans":"20","eno1.20.name":"Audio"}`)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sys.Set(nil) })
	var got []string
	for _, o := range aes67PortChoices("") {
		got = append(got, o.Value+"="+o.Label)
	}
	if s := strings.Join(got, ","); s != "=Choose…,eno1=Ethernet,eno1.20=Audio (VLAN 20)" {
		t.Fatal(s)
	}
	if err := validateAES67(&AES67Settings{Base: Base{Enabled: true}, Port: "eno1.20"}); err != nil {
		t.Fatal(err)
	}
	if err := validateAES67(&AES67Settings{Base: Base{Enabled: true}, Port: "eno2.20"}); err == nil {
		t.Fatal("a VLAN on no port was accepted")
	}
}
