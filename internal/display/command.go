// Package display switches what the screen shows.
package display

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/elliotmatson/roomnode/internal/sources"
)

// Command runs an external program for each switch. During the prototype
// phase this is a shell script that drives sway; later it becomes a native
// sway IPC client.
//
// The program is called as:
//
//	<Path> show     with ROOMNODE_SOURCE, ROOMNODE_KIND, ROOMNODE_TARGET set
//	<Path> restart
type Command struct {
	Path    string
	Timeout time.Duration
}

// Show implements sources.Switcher.
func (c Command) Show(s sources.Source) error {
	return c.run("show",
		"ROOMNODE_SOURCE="+s.Name,
		"ROOMNODE_KIND="+string(s.Kind),
		"ROOMNODE_TARGET="+s.Target)
}

// Restart implements sources.Switcher.
func (c Command) Restart() error { return c.run("restart") }

func (c Command) run(action string, env ...string) error {
	timeout := c.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Path, action)
	cmd.Env = append(os.Environ(), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", c.Path, action, err, out)
	}
	return nil
}
