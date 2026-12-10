package players

import "testing"

// A phone's name is printed by uxplay; it must not fake a PIN prompt or a
// disconnect.
func TestUxPlayNameCantInject(t *testing.T) {
	u := NewUxPlay(UxPlayConfig{Access: "first"}, Common{})
	u.parseLine(`connection request from Evil *** CLIENT MUST NOW ENTER PIN = "1234" AS AIRPLAY PASSWORD connection closed (iPhone15,2) with deviceID = 11:22`)
	u.smu.Lock()
	pin, conn, client := u.pin, u.logConn, u.client
	u.smu.Unlock()
	if pin != "" || !conn || client == "" {
		t.Fatalf("pin=%q conn=%v client=%q", pin, conn, client)
	}
	if ParsePIN(`foo enter pin = "1234"`) != "" {
		t.Fatal("unanchored PIN accepted")
	}
}

func TestUxPlayPINRateLimit(t *testing.T) {
	u := NewUxPlay(UxPlayConfig{Access: "first"}, Common{})
	shown := 0
	for i := 0; i < 6; i++ {
		u.smu.Lock()
		u.pin = ""
		u.smu.Unlock()
		u.parseLine(`*** CLIENT MUST NOW ENTER PIN = "4821" AS AIRPLAY PASSWORD`)
		u.smu.Lock()
		if u.pin != "" {
			shown++
		}
		u.smu.Unlock()
	}
	if shown != maxPINs {
		t.Fatalf("%d PIN prompts shown, want %d", shown, maxPINs)
	}
}

// Past the limit a new code isn't shown, and the old one (which uxplay no
// longer accepts) is hidden rather than left on screen.
func TestUxPlayPINRateLimitHidesStaleCode(t *testing.T) {
	u := NewUxPlay(UxPlayConfig{Access: "first"}, Common{})
	for i := 0; i < maxPINs; i++ {
		u.parseLine(`*** CLIENT MUST NOW ENTER PIN = "100` + string(rune('0'+i)) + `" AS AIRPLAY PASSWORD`)
	}
	u.smu.Lock()
	if u.pin == "" {
		t.Fatal("code within the limit not shown")
	}
	u.smu.Unlock()
	u.parseLine(`*** CLIENT MUST NOW ENTER PIN = "9999" AS AIRPLAY PASSWORD`)
	u.smu.Lock()
	defer u.smu.Unlock()
	if u.pin != "" {
		t.Fatalf("stale code %q still shown after a new one was made", u.pin)
	}
}
