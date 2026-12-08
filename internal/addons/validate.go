package addons

import (
	"fmt"
	"net"
	"regexp"
	"strings"
)

var (
	hostnameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
	labelRe    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	absPathRe  = regexp.MustCompile(`^/[A-Za-z0-9._/+-]*$`)
)

func validPort(name string, p int) error {
	if p < 1 || p > 65535 {
		return fmt.Errorf("%s must be 1-65535, got %d", name, p)
	}
	return nil
}

func validHost(name, h string) error {
	if h == "" {
		return fmt.Errorf("%s is required", name)
	}
	if net.ParseIP(h) != nil || hostnameRe.MatchString(h) {
		return nil
	}
	return fmt.Errorf("%s %q is not a hostname or IP address", name, h)
}

func validAbsPath(name, p string) error {
	if !absPathRe.MatchString(p) || strings.Contains(p, "..") {
		return fmt.Errorf("%s %q must be an absolute path without spaces", name, p)
	}
	return nil
}

// safeText rejects characters that could break out of a config line.
func safeText(name, s string, max int) error {
	if len(s) > max {
		return fmt.Errorf("%s is longer than %d characters", name, max)
	}
	if strings.ContainsAny(s, "\"\\\n\r\x00$`") {
		return fmt.Errorf("%s must not contain quotes, backslashes, $, backticks or newlines", name)
	}
	return nil
}
