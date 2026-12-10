package web

import "strings"

// logLevel sorts a player's output line into the design system's log
// levels (debug, info, warn, error, fatal) for colouring, by the words
// the players use. Lines it can't place are "plain".
func logLevel(line string) string {
	l := strings.ToLower(line)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(l, w) {
				return true
			}
		}
		return false
	}
	switch {
	case has("fatal", "panic", "critical", "level=crit"):
		return "fatal"
	case has("error", " err ", "level=err", "failed"):
		return "error"
	case has("warn"):
		return "warn"
	case has("debug", "trace", "verbose"):
		return "debug"
	case has("level=info", " info ", "[info]"):
		return "info"
	}
	return "plain"
}
