package addons

import (
	"os"
	"path/filepath"
	"testing"
)

func fakeRoots(t *testing.T) (sys, dev string) {
	t.Helper()
	sys, dev = t.TempDir(), t.TempDir()
	oldSys, oldDev := SysRoot, DevRoot
	SysRoot, DevRoot = sys, dev
	t.Cleanup(func() { SysRoot, DevRoot = oldSys, oldDev })
	return sys, dev
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestUSBPorts(t *testing.T) {
	sys, _ := fakeRoots(t)
	base := filepath.Join(sys, "bus/usb/devices")
	dev := func(id, class, mfr, prod, vid, pid, driver string) {
		d := filepath.Join(base, id)
		write(t, filepath.Join(d, "bDeviceClass"), class)
		write(t, filepath.Join(d, "manufacturer"), mfr)
		write(t, filepath.Join(d, "product"), prod)
		write(t, filepath.Join(d, "idVendor"), vid)
		write(t, filepath.Join(d, "idProduct"), pid)
		if driver != "" {
			if err := os.Symlink("../../../bus/usb/drivers/"+driver, filepath.Join(d, "driver")); err != nil {
				t.Fatal(err)
			}
		}
	}
	dev("2-2", "00", "Logitech", "USB Receiver", "046d", "c52b", "usbip-host")
	dev("1-1", "09", "", "Hub", "05e3", "0610", "hub")                // a hub: skipped
	dev("1-1.3", "00", "FTDI", "FT232R", "0403", "6001", "usb")       // behind the hub
	write(t, filepath.Join(base, "usb1", "bDeviceClass"), "09")       // root hub: skipped
	write(t, filepath.Join(base, "2-2:1.0", "bInterfaceClass"), "03") // interface: skipped

	ports := USBPorts()
	if len(ports) != 2 || ports[0].BusID != "1-1.3" || ports[1].BusID != "2-2" {
		t.Fatalf("ports = %+v", ports)
	}
	if ports[1].Name != "Logitech USB Receiver" || ports[1].ID != "046d:c52b" || ports[1].Driver != "usbip-host" {
		t.Fatalf("port = %+v", ports[1])
	}
	if p, b := USBPortBound("2-2"); !p || !b {
		t.Fatalf("2-2 present=%v bound=%v", p, b)
	}
	if p, b := USBPortBound("1-1.3"); !p || b {
		t.Fatalf("1-1.3 present=%v bound=%v", p, b)
	}
	if p, _ := USBPortBound("3-1"); p {
		t.Fatal("3-1 should be absent")
	}

	ch := usbPortChoices([]string{"2-2", "3-1"})
	if len(ch) != 3 || ch[1].Label != "USB port 2-2: Logitech USB Receiver (046d:c52b)" || ch[2].Value != "3-1" {
		t.Fatalf("choices = %+v", ch)
	}
}

func TestSerialChoices(t *testing.T) {
	_, dev := fakeRoots(t)
	for _, n := range []string{"ttyUSB0", "ttyUSB1", "ttyACM0"} {
		write(t, filepath.Join(dev, n), "")
	}
	link := func(dir, name, target string) {
		if err := os.MkdirAll(filepath.Join(dev, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../"+target, filepath.Join(dev, dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	link("serial/by-id", "usb-FTDI_FT232R_USB_UART_A10K1ABC-if00-port0", "ttyUSB0")
	link("serial/by-path", "pci-0000:00:14.0-usb-0:2:1.0-port0", "ttyUSB0")

	ch := serialChoices([]string{"/dev/ttyUSB9"})
	got := map[string]string{}
	for _, o := range ch {
		got[o.Value] = o.Label
	}
	if len(ch) != 4 {
		t.Fatalf("choices = %+v", ch)
	}
	if got["/dev/serial/by-path/pci-0000:00:14.0-usb-0:2:1.0-port0"] != "FTDI FT232R USB UART (ttyUSB0)" {
		t.Fatalf("by-path label: %+v", ch)
	}
	if _, dup := got["/dev/ttyUSB0"]; dup {
		t.Fatal("ttyUSB0 listed twice")
	}
	if got["/dev/ttyUSB1"] == "" || got["/dev/ttyACM0"] == "" || got["/dev/ttyUSB9"] != "/dev/ttyUSB9 (not plugged in right now)" {
		t.Fatalf("choices = %+v", ch)
	}
}

func TestChoicesFillFields(t *testing.T) {
	_, dev := fakeRoots(t)
	write(t, filepath.Join(dev, "ttyUSB0"), "")
	r := newRig()
	for _, f := range NewSer2net(r.env).Fields() {
		for _, c := range f.Columns {
			if f.Key == "ports" && c.Key == "device" {
				if len(c.Choices) != 1 || c.Choices[0].Value != "/dev/ttyUSB0" {
					t.Fatalf("device choices = %+v", c.Choices)
				}
				return
			}
		}
	}
	t.Fatal("ports.device column not found")
}
