package display

import (
	"bytes"

	"encoding/json"
	"errors"
	"fmt"
	"github.com/elliotmatson/roomnode/internal/config"
	"net/url"
	"regexp"
	"slices"
)

// Settings is the "display" config section.
type Settings struct {
	Output     string `json:"output"`     // sway output name, e.g. "HDMI-A-1"; "" = all/first
	Resolution string `json:"resolution"` // "1920x1080" or "1920x1080@60"; "" = preferred
	Rotation   int    `json:"rotation"`   // 0, 90, 180, 270
	Mode       string `json:"mode"`       // "auto" (rules apply) or "manual"
	Rules      string `json:"rules"`      // priority rules, one per line (see rules.go)

	WebURL string `json:"web_url"`

	SlidesDir        string `json:"slides_dir"`
	SlidesInterval   int    `json:"slides_interval"`   // seconds
	SlidesTransition string `json:"slides_transition"` // "fade" or "none"

	AirPlayEnabled bool   `json:"airplay_enabled"`
	AirPlayName    string `json:"airplay_name"` // "" = hostname
	AirPlayPIN     string `json:"airplay_pin"`  // 4 digits or ""
	AirPlayFPS     int    `json:"airplay_fps"`

	NDIViewerCmd string `json:"ndi_viewer_cmd"` // {source} is replaced; "" = NDI unavailable

	IdleLogo    string `json:"idle_logo"` // path to an image file
	IdleMessage string `json:"idle_message"`

	ChromiumPath string `json:"chromium_path"`
	UxPlayPath   string `json:"uxplay_path"`
}

// DefaultSettings returns the settings used before any config is stored.
func DefaultSettings() Settings {
	return Settings{
		Mode:             ModeAuto,
		Rules:            DefaultRules,
		SlidesDir:        "/var/lib/roomnode/slides",
		SlidesInterval:   10,
		SlidesTransition: "fade",
		AirPlayEnabled:   true,
		AirPlayFPS:       30,
		ChromiumPath:     "chromium",
		UxPlayPath:       "uxplay",
	}
}

var (
	resRE = regexp.MustCompile(`^\d{2,5}x\d{2,5}(@\d+(\.\d+)?)?$`)
	pinRE = regexp.MustCompile(`^\d{4}$`)
)

// Validate checks settings and returns the parsed rules.
func (s Settings) Validate() ([]Rule, error) {
	var errs []error
	if s.Resolution != "" && !resRE.MatchString(s.Resolution) {
		errs = append(errs, fmt.Errorf("resolution %q: want WIDTHxHEIGHT or WIDTHxHEIGHT@HZ", s.Resolution))
	}
	if !slices.Contains([]int{0, 90, 180, 270}, s.Rotation) {
		errs = append(errs, fmt.Errorf("rotation %d: want 0, 90, 180 or 270", s.Rotation))
	}
	if s.Mode != ModeAuto && s.Mode != ModeManual {
		errs = append(errs, fmt.Errorf("mode %q: want auto or manual", s.Mode))
	}
	rules, err := ParseRules(s.Rules)
	if err != nil {
		errs = append(errs, err)
	}
	if s.WebURL != "" {
		u, err := url.Parse(s.WebURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "file") || (u.Host == "" && u.Scheme != "file") {
			errs = append(errs, fmt.Errorf("web_url %q: want an http(s) URL", s.WebURL))
		}
	}
	if s.SlidesInterval < 1 || s.SlidesInterval > 86400 {
		errs = append(errs, fmt.Errorf("slides_interval %d: want 1..86400 seconds", s.SlidesInterval))
	}
	if s.SlidesTransition != "fade" && s.SlidesTransition != "none" {
		errs = append(errs, fmt.Errorf("slides_transition %q: want fade or none", s.SlidesTransition))
	}
	if s.AirPlayPIN != "" && !pinRE.MatchString(s.AirPlayPIN) {
		errs = append(errs, errors.New("airplay_pin: want 4 digits or empty"))
	}
	if s.AirPlayFPS < 0 || s.AirPlayFPS > 120 {
		errs = append(errs, fmt.Errorf("airplay_fps %d: want 0..120", s.AirPlayFPS))
	}
	return rules, errors.Join(errs...)
}

// parseSettings decodes raw over the defaults and validates.
func parseSettings(raw json.RawMessage) (Settings, []Rule, error) {
	s := DefaultSettings()
	if len(raw) > 0 && string(raw) != "null" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&s); err != nil {
			return Settings{}, nil, fmt.Errorf("display settings: %w", err)
		}
	}
	rules, err := s.Validate()
	if err != nil {
		return Settings{}, nil, err
	}
	return s, rules, nil
}

// Fields implements config.Schema.
func (m *Manager) Fields() []config.Field {
	return []config.Field{
		{Key: "mode", Label: "Switching mode", Type: "select", Options: []string{ModeAuto, ModeManual}, Help: "auto: priority rules apply. manual: always show the selected source."},
		{Key: "rules", Label: "Priority rules", Type: "text", Help: "One per line, first match wins. e.g. \"AirPlay overrides web, slides, idle\", \"ndi lost after 5s -> Idle\"."},
		{Key: "output", Label: "Output", Type: "string", Help: "sway output name (e.g. HDMI-A-1). Empty: all outputs."},
		{Key: "resolution", Label: "Resolution", Type: "string", Help: "e.g. 1920x1080 or 3840x2160@30. Empty: display's preferred mode."},
		{Key: "rotation", Label: "Rotation (degrees)", Type: "int", Help: "0, 90, 180 or 270."},
		{Key: "web_url", Label: "Web page URL", Type: "string", Help: "Shown by the Web source."},
		{Key: "slides_dir", Label: "Slides folder", Type: "string", Help: "Images (jpg, png, webp, gif, svg) shown in name order."},
		{Key: "slides_interval", Label: "Seconds per slide", Type: "int"},
		{Key: "slides_transition", Label: "Slide transition", Type: "select", Options: []string{"fade", "none"}},
		{Key: "airplay_enabled", Label: "AirPlay receiver", Type: "bool", Help: "Keep UxPlay running so phones can connect at any time."},
		{Key: "airplay_name", Label: "AirPlay name", Type: "string", Help: "Empty: the device hostname."},
		{Key: "airplay_pin", Label: "AirPlay PIN", Type: "string", Help: "4 digits shown on screen when a phone connects. Empty: no PIN."},
		{Key: "airplay_fps", Label: "AirPlay max frame rate", Type: "int"},
		{Key: "ndi_viewer_cmd", Label: "NDI viewer command", Type: "string", Help: "Command line with {source} for the NDI source name. Set by the NDI add-on."},
		{Key: "idle_message", Label: "Idle screen message", Type: "string"},
		{Key: "idle_logo", Label: "Idle screen logo", Type: "string", Help: "Path to an image file on the device."},
		{Key: "chromium_path", Label: "Chromium binary", Type: "string"},
		{Key: "uxplay_path", Label: "UxPlay binary", Type: "string"},
	}
}
