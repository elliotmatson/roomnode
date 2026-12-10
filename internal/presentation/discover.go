package presentation

import (
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strconv"
	"time"
)

// durationRE matches gst-discoverer's "Duration: 0:01:02.500000000".
var durationRE = regexp.MustCompile(`Duration:\s*(\d+):(\d{2}):(\d{2}(?:\.\d+)?)`)

// Discover reads a video's length with gst-discoverer-1.0.
func Discover(ctx context.Context, path string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "gst-discoverer-1.0", path).Output()
	if err != nil {
		return 0, err
	}
	return parseDuration(string(out))
}

func parseDuration(out string) (time.Duration, error) {
	m := durationRE.FindStringSubmatch(out)
	if m == nil {
		return 0, errors.New("no duration in gst-discoverer output")
	}
	h, _ := strconv.Atoi(m[1])
	mi, _ := strconv.Atoi(m[2])
	s, _ := strconv.ParseFloat(m[3], 64)
	d := time.Duration(h)*time.Hour + time.Duration(mi)*time.Minute + time.Duration(s*float64(time.Second))
	if d <= 0 {
		return 0, errors.New("video has no length")
	}
	return d, nil
}
