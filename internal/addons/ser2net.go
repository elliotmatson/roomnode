package addons

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/elliotmatson/roomnode/internal/config"
)

// SerialPort maps one serial device to a TCP port.
type SerialPort struct {
	Device   string `json:"device"`   // /dev/ttyUSB0, /dev/serial/by-id/...
	TCPPort  int    `json:"tcp_port"` // e.g. 2000
	Baud     int    `json:"baud"`     // default 9600
	DataBits int    `json:"data_bits"`
	Parity   string `json:"parity"` // none, even, odd
	StopBits int    `json:"stop_bits"`
}

// SerialPorts accepts a JSON array of SerialPort or a text block with one
// port per line: "<device> <tcp_port> [baud] [8N1]".
type SerialPorts []SerialPort

// UnmarshalJSON implements json.Unmarshaler.
func (p *SerialPorts) UnmarshalJSON(b []byte) error {
	var arr []SerialPort
	if err := json.Unmarshal(b, &arr); err == nil {
		if arr == nil {
			arr = []SerialPort{}
		}
		*p = arr
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("ports: want a list or lines of \"<device> <tcp_port> [baud] [8N1]\"")
	}
	out := SerialPorts{}
	for i, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if len(f) < 2 || len(f) > 4 {
			return fmt.Errorf("ports line %d: want \"<device> <tcp_port> [baud] [8N1]\"", i+1)
		}
		sp := SerialPort{Device: f[0]}
		var err error
		if sp.TCPPort, err = strconv.Atoi(f[1]); err != nil {
			return fmt.Errorf("ports line %d: bad tcp port %q", i+1, f[1])
		}
		if len(f) > 2 {
			if sp.Baud, err = strconv.Atoi(f[2]); err != nil {
				return fmt.Errorf("ports line %d: bad baud %q", i+1, f[2])
			}
		}
		if len(f) > 3 {
			m := frameRe.FindStringSubmatch(strings.ToUpper(f[3]))
			if m == nil {
				return fmt.Errorf("ports line %d: framing %q must look like 8N1", i+1, f[3])
			}
			sp.DataBits, _ = strconv.Atoi(m[1])
			sp.Parity = map[string]string{"N": "none", "E": "even", "O": "odd"}[m[2]]
			sp.StopBits, _ = strconv.Atoi(m[3])
		}
		out = append(out, sp)
	}
	*p = out
	return nil
}

var (
	frameRe  = regexp.MustCompile(`^([5-8])([NEO])([12])$`)
	devRe    = regexp.MustCompile(`^/dev/[A-Za-z0-9._/:+-]+$`)
	baudOK   = map[int]bool{300: true, 600: true, 1200: true, 2400: true, 4800: true, 9600: true, 19200: true, 38400: true, 57600: true, 115200: true, 230400: true, 460800: true, 921600: true}
	parityCh = map[string]string{"none": "n", "even": "e", "odd": "o"}
)

// Ser2netSettings configures ser2net.
type Ser2netSettings struct {
	Base
	Ports         SerialPorts `json:"ports"`
	ListenAddress string      `json:"listen_address,omitempty"` // empty = all interfaces
}

// Ser2netUnit is Debian's packaged unit; roomnode points it at its own
// config with a drop-in.
const Ser2netUnit = "ser2net.service"

// NewSer2net returns the "ser2net" section.
func NewSer2net(env Env) *Addon[Ser2netSettings] {
	return New(Spec[Ser2netSettings]{
		Name: "ser2net", Title: "Serial ports over the network", Unit: Ser2netUnit,
		Defaults: Ser2netSettings{Ports: SerialPorts{}},
		Fields: []config.Field{
			{Key: "enabled", Label: "Share serial ports on the network", Type: "bool", Help: "Control projectors and other RS-232 gear from the network (e.g. from Companion)."},
			{Key: "ports", Label: "Serial ports", Type: "table",
				Help: "Each serial port is reached at this device's address on its network port. Blank speed and settings mean 9600, 8 data bits, no parity, 1 stop bit.",
				Columns: []config.Field{
					{Key: "device", Label: "Serial adapter", Type: "select", Required: true},
					{Key: "tcp_port", Label: "Network port", Type: "int", Placeholder: "2000", Min: config.Int(1), Max: config.Int(65535)},
					{Key: "baud", Label: "Speed (baud)", Type: "int", Placeholder: "9600"},
					{Key: "data_bits", Label: "Data bits", Type: "int", Placeholder: "8", Min: config.Int(5), Max: config.Int(8)},
					{Key: "parity", Label: "Parity", Type: "select", Choices: []config.Option{{Value: "none", Label: "None"}, {Value: "even", Label: "Even"}, {Value: "odd", Label: "Odd"}}},
					{Key: "stop_bits", Label: "Stop bits", Type: "int", Placeholder: "1", Min: config.Int(1), Max: config.Int(2)},
				}},
			{Key: "listen_address", Label: "Listen address", Type: "string", Placeholder: "All networks", Advanced: true},
		},
		Choices: func(cur Ser2netSettings) map[string][]config.Option {
			var saved []string
			for _, p := range cur.Ports {
				saved = append(saved, p.Device)
			}
			return map[string][]config.Option{"ports.device": serialChoices(saved)}
		},
		Validate: validateSer2net,
		Plan: func(s Ser2netSettings, p Paths, _ FS) (Plan, error) {
			cfg := path.Join(p.Dir, "ser2net.yaml")
			return Plan{
				Files:   []File{{Path: cfg, Data: []byte(RenderSer2net(s))}},
				DropIns: map[string]string{Ser2netUnit: ser2netDropIn(cfg)},
			}, nil
		},
		Version: []string{"ser2net", "-v"},
	}, env)
}

// validateSer2net checks ser2net settings; the helper reuses it on files
// it is asked to write.
func validateSer2net(s *Ser2netSettings) error {
	if s.ListenAddress != "" {
		if err := validHost("listen_address", s.ListenAddress); err != nil {
			return err
		}
	}
	tcp, dev := map[int]bool{}, map[string]bool{}
	for i := range s.Ports {
		p := &s.Ports[i]
		if p.Baud == 0 {
			p.Baud = 9600
		}
		if p.DataBits == 0 {
			p.DataBits = 8
		}
		if p.Parity == "" {
			p.Parity = "none"
		}
		if p.StopBits == 0 {
			p.StopBits = 1
		}
		if !devRe.MatchString(p.Device) || strings.Contains(p.Device, "..") {
			return fmt.Errorf("port %d: device %q must be a /dev path", i+1, p.Device)
		}
		if err := validPort(fmt.Sprintf("port %d: tcp_port", i+1), p.TCPPort); err != nil {
			return err
		}
		if !baudOK[p.Baud] {
			return fmt.Errorf("port %d: unsupported baud %d", i+1, p.Baud)
		}
		if p.DataBits < 5 || p.DataBits > 8 {
			return fmt.Errorf("port %d: data_bits must be 5-8", i+1)
		}
		if _, ok := parityCh[p.Parity]; !ok {
			return fmt.Errorf("port %d: parity must be none, even or odd", i+1)
		}
		if p.StopBits != 1 && p.StopBits != 2 {
			return fmt.Errorf("port %d: stop_bits must be 1 or 2", i+1)
		}
		if tcp[p.TCPPort] {
			return fmt.Errorf("tcp port %d used twice", p.TCPPort)
		}
		if dev[p.Device] {
			return fmt.Errorf("device %s used twice", p.Device)
		}
		tcp[p.TCPPort], dev[p.Device] = true, true
	}
	return nil
}

// ser2netDropIn points ser2net.service at roomnode's YAML file.
func ser2netDropIn(cfg string) string {
	return "# Generated by roomnode.\n[Service]\nExecStart=\nExecStart=/usr/sbin/ser2net -n -c " + cfg + " -P /run/ser2net.pid\n"
}

// RenderSer2net renders a ser2net 4.x YAML config.
func RenderSer2net(s Ser2netSettings) string {
	var b strings.Builder
	b.WriteString("%YAML 1.1\n---\n# Generated by roomnode. Do not edit.\n")
	for _, p := range s.Ports {
		acc := fmt.Sprintf("tcp,%d", p.TCPPort)
		if s.ListenAddress != "" {
			acc = fmt.Sprintf("tcp,%s,%d", s.ListenAddress, p.TCPPort)
		}
		fmt.Fprintf(&b, "\nconnection: &port%d\n  accepter: %s\n  enable: on\n  options:\n    kickolduser: true\n  connector: serialdev,%s,%d%s%d%d,local\n",
			p.TCPPort, acc, p.Device, p.Baud, parityCh[p.Parity], p.DataBits, p.StopBits)
	}
	return b.String()
}
