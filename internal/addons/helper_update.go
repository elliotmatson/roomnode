package addons

// OS update and restart operations of the root helper. The client names a
// bundle URL (https) or the uploaded file; RAUC checks the bundle's
// signature against the image's keyring, so the client can't install
// anything that wasn't signed for roomnode.

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"

	"github.com/elliotmatson/roomnode/internal/osupdate"
)

func (h *Helper) osUpdate(data []byte) error {
	if h.OSUpdate == nil {
		return errors.New("OS updates are not available on this device")
	}
	var req osupdate.Request
	if err := json.Unmarshal(data, &req); err != nil {
		return err
	}
	return h.OSUpdate.Start(req)
}

func (h *Helper) osUpdateStatus() helperResponse {
	st := osupdate.Status{State: osupdate.StateIdle}
	if h.OSUpdate != nil {
		st = h.OSUpdate.Status()
	}
	b, _ := json.Marshal(st)
	return helperResponse{Out: b}
}

// bootLog returns the system log of this start ("current") or the one
// before ("previous"), so a boot that failed and rolled back can be read
// from the dashboard. Fixed arguments: the client picks only which start.
func (h *Helper) bootLog(ctx context.Context, which string) helperResponse {
	boot := "0"
	switch which {
	case "current":
	case "previous":
		boot = "-1"
	default:
		return errResp(errors.New("boot-log: name must be current or previous"))
	}
	out, err := exec.CommandContext(ctx, "journalctl", "--no-pager", "-q", "-o", "short-monotonic",
		"-b", boot, "-n", "1500").CombinedOutput()
	if err != nil && len(out) == 0 {
		return errResp(errors.New("boot-log: " + err.Error()))
	}
	return helperResponse{Out: out}
}

func (h *Helper) reboot() error {
	if h.Reboot != nil {
		return h.Reboot()
	}
	// --no-block: answer the client before the system goes down.
	out, err := exec.Command("systemctl", "--no-block", "reboot").CombinedOutput()
	if err != nil {
		return errors.New("restart failed: " + strings.TrimSpace(string(out)))
	}
	return nil
}
