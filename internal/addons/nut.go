package addons

import (
	"encoding/json"
	"fmt"
	"net"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/elliotmatson/roomnode/internal/config"
)

// NUTUser is an upsd user (typically a upsmon client on another machine).
type NUTUser struct {
	Name     string `json:"name"`
	Password string `json:"password"`
	// Role is the upsmon role: "primary" (may shut the UPS down) or "secondary".
	Role string `json:"role"`
}

// NUTSettings configures a NUT network UPS server.
type NUTSettings struct {
	Base
	UPSName     string     `json:"ups_name"`
	Driver      string     `json:"driver"`
	Port        string     `json:"port"`
	Description string     `json:"description"`
	Listen      StringList `json:"listen"` // "addr" or "addr:port"; default 0.0.0.0
	Users       NUTUsers   `json:"users"`
}

// NUTUnit is Debian's packaged NUT server unit.
const NUTUnit = "nut-server.service"

var (
	nutNameRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
	nutDriverRe = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
)

// NewNUT returns the "nut" section. NUT reads its config from the add-on
// dir via NUT_CONFPATH, set with drop-ins on the NUT units.
func NewNUT(env Env) *Addon[NUTSettings] {
	return New(Spec[NUTSettings]{
		Name: "nut", Title: "UPS (battery backup) sharing", Unit: NUTUnit,
		Defaults: NUTSettings{UPSName: "ups", Driver: "usbhid-ups", Port: "auto", Listen: StringList{"0.0.0.0"}, Users: NUTUsers{}},
		Fields: []config.Field{
			{Key: "enabled", Label: "Share the UPS on the network", Type: "bool", Help: "Other computers can watch this UPS and shut down safely when the power fails."},
			{Key: "ups_name", Label: "UPS name", Type: "string", Placeholder: "ups", Help: "Other computers watch <UPS name>@<this device>."},
			{Key: "driver", Label: "Driver", Type: "string", Placeholder: "usbhid-ups", Help: "usbhid-ups works for most USB UPSes (APC, CyberPower, Eaton)."},
			{Key: "port", Label: "Connection", Type: "string", Placeholder: "auto", Advanced: true, Help: "auto for USB, or a /dev path for a serial cable."},
			{Key: "description", Label: "Description", Type: "string", Advanced: true},
			{Key: "listen", Label: "Listen on", Type: "list", Placeholder: "0.0.0.0", Advanced: true,
				Help: "IP addresses, one per line. 0.0.0.0 means every network. Add :port for a port other than 3493."},
			{Key: "users", Label: "Logins for other computers", Type: "table",
				Help: "Each computer that watches the UPS logs in with one of these. Primary may turn the UPS off; most should be Secondary.",
				Columns: []config.Field{
					{Key: "name", Label: "Name", Type: "string", Placeholder: "monuser"},
					{Key: "password", Label: "Password", Type: "password"},
					{Key: "role", Label: "Role", Type: "select", Choices: []config.Option{{Value: "secondary", Label: "Secondary"}, {Value: "primary", Label: "Primary"}}},
				}},
		},
		Validate: validateNUT,
		Plan: func(s NUTSettings, p Paths, _ FS) (Plan, error) {
			files := RenderNUT(s)
			plan := Plan{DropIns: map[string]string{}}
			for _, name := range []string{"nut.conf", "ups.conf", "upsd.conf", "upsd.users"} {
				f := File{Path: path.Join(p.Dir, name), Data: []byte(files[name])}
				if name == "upsd.users" || name == "upsd.conf" {
					f.Mode, f.Group = 0o640, "nut"
				}
				plan.Files = append(plan.Files, f)
			}
			// TODO(hardware): verify on Debian 13 that nut-driver-enumerator
			// honours NUT_CONFPATH and starts nut-driver@<ups_name>.
			dropIn := nutDropIn(p.Dir)
			for _, u := range nutDropInUnits {
				plan.DropIns[u] = dropIn
			}
			return plan, nil
		},
		Version: []string{"upsd", "-V"},
		Redact: func(s NUTSettings) NUTSettings {
			return mapNUTPasswords(s, func(string, string) string { return Redacted })
		},
		KeepSecrets: keepNUTSecrets,
	}, env)
}

func mapNUTPasswords(s NUTSettings, f func(name, pw string) string) NUTSettings {
	users := make(NUTUsers, len(s.Users))
	for i, u := range s.Users {
		u.Password = f(u.Name, u.Password)
		users[i] = u
	}
	s.Users = users
	return s
}

func keepNUTSecrets(n *NUTSettings, prev NUTSettings) {
	old := map[string]string{}
	for _, u := range prev.Users {
		old[u.Name] = u.Password
	}
	*n = mapNUTPasswords(*n, func(name, pw string) string {
		if pw == Redacted {
			return old[name]
		}
		return pw
	})
}

// validateNUT checks NUT settings; the helper reuses it on files it is
// asked to write.
func validateNUT(s *NUTSettings) error {
	if !nutNameRe.MatchString(s.UPSName) {
		return fmt.Errorf("ups_name must be 1-32 letters, digits, _ or -")
	}
	if !nutDriverRe.MatchString(s.Driver) {
		return fmt.Errorf("driver %q is not a valid NUT driver name", s.Driver)
	}
	if s.Port != "auto" && !devRe.MatchString(s.Port) {
		return fmt.Errorf("port must be auto or a /dev path")
	}
	if err := safeText("description", s.Description, 128); err != nil {
		return err
	}
	for _, l := range s.Listen {
		host := l
		if h, p, err := net.SplitHostPort(l); err == nil {
			host = h
			n, err := strconv.Atoi(p)
			if err != nil || strconv.Itoa(n) != p {
				return fmt.Errorf("listen %q: bad port", l)
			}
			if err := validPort("listen port", n); err != nil {
				return err
			}
		}
		if net.ParseIP(host) == nil {
			return fmt.Errorf("listen %q must be an IP address", l)
		}
	}
	seen := map[string]bool{}
	for i := range s.Users {
		u := &s.Users[i]
		if !nutNameRe.MatchString(u.Name) {
			return fmt.Errorf("user %d: bad name %q", i+1, u.Name)
		}
		if seen[u.Name] {
			return fmt.Errorf("user %q listed twice", u.Name)
		}
		seen[u.Name] = true
		if u.Password == "" {
			return fmt.Errorf("user %q needs a password", u.Name)
		}
		if err := safeText("password", u.Password, 64); err != nil {
			return fmt.Errorf("user %q: %w", u.Name, err)
		}
		if u.Role == "" {
			u.Role = "secondary"
		}
		if u.Role != "primary" && u.Role != "secondary" {
			return fmt.Errorf("user %q: role must be primary or secondary", u.Name)
		}
	}
	return nil
}

// RenderNUT renders nut.conf, ups.conf, upsd.conf and upsd.users.
func RenderNUT(s NUTSettings) map[string]string {
	const hdr = "# Generated by roomnode. Do not edit.\n"
	ups := fmt.Sprintf("%smaxretry = 3\n\n[%s]\n  driver = %s\n  port = %s\n", hdr, s.UPSName, s.Driver, s.Port)
	if s.Description != "" {
		ups += fmt.Sprintf("  desc = \"%s\"\n", s.Description)
	}
	var upsd strings.Builder
	upsd.WriteString(hdr)
	for _, l := range s.Listen {
		if h, p, err := net.SplitHostPort(l); err == nil {
			fmt.Fprintf(&upsd, "LISTEN %s %s\n", h, p)
		} else {
			fmt.Fprintf(&upsd, "LISTEN %s 3493\n", l)
		}
	}
	var users strings.Builder
	users.WriteString(hdr)
	for _, u := range s.Users {
		fmt.Fprintf(&users, "\n[%s]\n  password = \"%s\"\n  upsmon %s\n", u.Name, u.Password, u.Role)
	}
	return map[string]string{
		"nut.conf":   hdr + "MODE=netserver\n",
		"ups.conf":   ups,
		"upsd.conf":  upsd.String(),
		"upsd.users": users.String(),
	}
}

// NUTUsers accepts a JSON array or a string holding a JSON array (so a
// dashboard "text" field works).
type NUTUsers []NUTUser

// UnmarshalJSON implements json.Unmarshaler.
func (u *NUTUsers) UnmarshalJSON(b []byte) error {
	var arr []NUTUser
	if err := json.Unmarshal(b, &arr); err != nil {
		var s string
		if json.Unmarshal(b, &s) != nil {
			return fmt.Errorf("users: want a list of {name,password,role}")
		}
		arr = nil
		if strings.TrimSpace(s) != "" {
			if err := json.Unmarshal([]byte(s), &arr); err != nil {
				return fmt.Errorf("users: %w", err)
			}
		}
	}
	if arr == nil {
		arr = []NUTUser{}
	}
	*u = arr
	return nil
}
