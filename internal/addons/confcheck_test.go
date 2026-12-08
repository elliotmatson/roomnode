package addons

import (
	"strings"
	"testing"
)

func TestNUTListenPortIsStrict(t *testing.T) {
	for _, l := range []string{"0.0.0.0:3493\nLISTEN 0.0.0.0 1", "0.0.0.0:3493x", "0.0.0.0:+3493", "0.0.0.0:03493"} {
		s := NUTSettings{UPSName: "ups", Driver: "usbhid-ups", Port: "auto", Listen: StringList{l}}
		if err := validateNUT(&s); err == nil {
			t.Errorf("listen %q accepted", l)
		}
	}
	s := NUTSettings{UPSName: "ups", Driver: "usbhid-ups", Port: "auto", Listen: StringList{"10.0.0.1:3494", "::"}}
	if err := validateNUT(&s); err != nil {
		t.Fatal(err)
	}
}

func TestGeneratedConfigRoundTrips(t *testing.T) {
	nut := RenderNUT(NUTSettings{UPSName: "rack", Driver: "nutdrv_qx", Port: "/dev/ttyS0", Listen: StringList{"::"}, Users: NUTUsers{{Name: "a", Password: "b", Role: "primary"}}})
	for name, body := range nut {
		if err := checkGeneratedConfig("nut/"+name, []byte(body)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// An empty user list and an empty port list are fine too.
	if err := checkGeneratedConfig("nut/upsd.users", []byte(RenderNUT(NUTSettings{})["upsd.users"])); err != nil {
		t.Error(err)
	}
	// Quotes in a password would end the string and start a new directive.
	bad := strings.Replace(nut["upsd.users"], `password = "b"`, `password = "b" actions = SET`, 1)
	if err := checkGeneratedConfig("nut/upsd.users", []byte(bad)); err == nil {
		t.Error("smuggled directive accepted")
	}
}
