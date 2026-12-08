package addons

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/elliotmatson/roomnode/internal/config"
)

// SysRoot and DevRoot are where USB and serial hardware is looked up;
// tests point them at a temporary directory.
var (
	SysRoot = "/sys"
	DevRoot = "/dev"
)

// USBPort is a USB port with a device plugged in. BusID ("1-1.2") names
// the physical port path, so it stays the same when a device is unplugged
// and plugged back into the same socket.
type USBPort struct {
	BusID  string
	Name   string // "Logitech USB Receiver"
	ID     string // "046d:c52b"
	Driver string // "usbip-host" when shared
}

// USBPorts lists ports with a non-hub device plugged in.
func USBPorts() []USBPort {
	base := filepath.Join(SysRoot, "bus/usb/devices")
	ents, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var out []USBPort
	for _, e := range ents {
		id := e.Name()
		if !busIDRe.MatchString(id) {
			continue // root hubs (usb1) and interfaces (1-1:1.0)
		}
		dir := filepath.Join(base, id)
		if sysAttr(dir, "bDeviceClass") == "09" {
			continue // a hub: its own ports are listed instead
		}
		p := USBPort{BusID: id, ID: sysAttr(dir, "idVendor") + ":" + sysAttr(dir, "idProduct")}
		p.Name = strings.TrimSpace(sysAttr(dir, "manufacturer") + " " + sysAttr(dir, "product"))
		if l, err := os.Readlink(filepath.Join(dir, "driver")); err == nil {
			p.Driver = filepath.Base(l)
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BusID < out[j].BusID })
	return out
}

// USBPortBound reports whether the device on busID is bound to usbip-host.
func USBPortBound(busID string) (present, bound bool) {
	dir := filepath.Join(SysRoot, "bus/usb/devices", busID)
	if _, err := os.Stat(dir); err != nil {
		return false, false
	}
	l, err := os.Readlink(filepath.Join(dir, "driver"))
	return true, err == nil && filepath.Base(l) == "usbip-host"
}

func sysAttr(dir, name string) string {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// usbPortChoices offers every plugged-in port plus the saved ones.
func usbPortChoices(saved []string) []config.Option {
	var out []config.Option
	seen := map[string]bool{}
	for _, p := range USBPorts() {
		name := p.Name
		if name == "" {
			name = "Unknown device"
		}
		out = append(out, config.Option{Value: p.BusID, Label: fmt.Sprintf("USB port %s: %s (%s)", p.BusID, name, p.ID)})
		seen[p.BusID] = true
	}
	for _, s := range saved {
		if !seen[s] {
			out = append(out, config.Option{Value: s, Label: fmt.Sprintf("USB port %s: nothing plugged in right now", s)})
			seen[s] = true
		}
	}
	return out
}

// SerialDevice is a serial adapter. Path is the /dev/serial/by-path link
// when there is one (it names the USB socket, so a replacement adapter in
// the same socket keeps working), else the plain device node.
type SerialDevice struct {
	Path  string
	Label string
}

// SerialDevices lists USB and built-in serial adapters.
func SerialDevices() []SerialDevice {
	var out []SerialDevice
	covered := map[string]bool{} // real /dev/ttyX already listed via a link
	names := map[string]string{} // real node -> by-id name
	if ents, err := os.ReadDir(filepath.Join(DevRoot, "serial/by-id")); err == nil {
		for _, e := range ents {
			if real, err := filepath.EvalSymlinks(filepath.Join(DevRoot, "serial/by-id", e.Name())); err == nil {
				names[real] = byIDName(e.Name())
			}
		}
	}
	if ents, err := os.ReadDir(filepath.Join(DevRoot, "serial/by-path")); err == nil {
		for _, e := range ents {
			link := filepath.Join(DevRoot, "serial/by-path", e.Name())
			real, err := filepath.EvalSymlinks(link)
			if err != nil {
				continue
			}
			covered[real] = true
			label := names[real]
			if label == "" {
				label = "Serial adapter"
			}
			out = append(out, SerialDevice{Path: "/dev/serial/by-path/" + e.Name(), Label: fmt.Sprintf("%s (%s)", label, filepath.Base(real))})
		}
	}
	for _, pat := range []string{"ttyUSB*", "ttyACM*"} {
		m, _ := filepath.Glob(filepath.Join(DevRoot, pat))
		for _, dev := range m {
			if real, err := filepath.EvalSymlinks(dev); err == nil && covered[real] {
				continue
			}
			label := names[dev]
			if label == "" {
				label = "Serial adapter"
			}
			out = append(out, SerialDevice{Path: "/dev/" + filepath.Base(dev), Label: fmt.Sprintf("%s (%s)", label, filepath.Base(dev))})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

// byIDName turns "usb-FTDI_FT232R_USB_UART_A10K1ABC-if00-port0" into
// "FTDI FT232R USB UART".
func byIDName(n string) string {
	n = strings.TrimPrefix(n, "usb-")
	if i := strings.LastIndex(n, "-if"); i > 0 {
		n = n[:i]
	}
	parts := strings.Split(n, "_")
	if len(parts) > 1 {
		parts = parts[:len(parts)-1] // the serial number
	}
	return strings.Join(parts, " ")
}

// serialChoices offers the detected adapters plus the saved devices.
func serialChoices(saved []string) []config.Option {
	var out []config.Option
	seen := map[string]bool{}
	for _, d := range SerialDevices() {
		out = append(out, config.Option{Value: d.Path, Label: d.Label})
		seen[d.Path] = true
	}
	for _, s := range saved {
		if s != "" && !seen[s] {
			out = append(out, config.Option{Value: s, Label: s + " (not plugged in right now)"})
			seen[s] = true
		}
	}
	return out
}
