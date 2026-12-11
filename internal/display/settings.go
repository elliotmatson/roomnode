package display

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/elliotmatson/roomnode/internal/config"
)

// Settings is the "display" config section.
type Settings struct {
	Output     string `json:"output"`     // sway output name, e.g. "HDMI-A-1"; "" = all/first
	Resolution string `json:"resolution"` // "1920x1080" or "1920x1080@60"; "" = preferred
	Rotation   int    `json:"rotation"`   // 0, 90, 180, 270
	// Mirror flips the picture left to right, for rear projection.
	Mirror bool `json:"mirror"`
	// FlipVertical flips the picture top to bottom.
	FlipVertical bool `json:"flip_vertical"`
	// VideoSink is how AirPlay and NDI video is drawn: "" (automatic,
	// glimagesink), "gl" (glimagesink) or "wayland" (waylandsink).
	VideoSink string `json:"video_sink"`
	// AudioOutput is where sound goes (an audio.Output key); "" leaves
	// it to the sound server. Volume is in percent.
	AudioOutput string `json:"audio_output"`
	Volume      int    `json:"volume"`

	WebURL string `json:"web_url"`
	// WebZoom is the Web page's zoom in percent (100 = as designed).
	WebZoom int `json:"web_zoom"`
	// WebRefresh reloads the Web page every this many minutes (0 = never).
	WebRefresh int `json:"web_refresh"`

	// The old Slides source's settings, read once to make its pictures a
	// presentation of the room's own (presentation.Player.ImportSlides).
	SlidesDir        string `json:"slides_dir"`
	SlidesInterval   int    `json:"slides_interval"`   // seconds
	SlidesTransition string `json:"slides_transition"` // "fade" or "none"

	AirPlayEnabled bool   `json:"airplay_enabled"`
	AirPlayName    string `json:"airplay_name"` // "" = hostname
	// AirPlayOverride: a phone that starts mirroring takes the screen, and
	// the selected source comes back when it stops. Off: AirPlay is only
	// shown while it is the selected source.
	AirPlayOverride bool `json:"airplay_override"`
	// AirPlayAccess is who may mirror: AccessOpen (anyone), AccessFirst
	// (a code on screen the first time a phone connects), AccessEvery (a
	// code on screen every time), AccessFixed (AirPlayPIN, typed the first
	// time) or AccessPassword (AirPlayPassword).
	AirPlayAccess   string `json:"airplay_access"`
	AirPlayPIN      string `json:"airplay_pin"`      // 4 digits, for AccessFixed
	AirPlayPassword string `json:"airplay_password"` // for AccessPassword
	AirPlayFPS      int    `json:"airplay_fps"`

	IdleLogo       string `json:"idle_logo"`       // path to an image file under MediaRoot
	IdleBackground string `json:"idle_background"` // likewise, shown behind the clock
	IdleMessage    string `json:"idle_message"`
	// IdleMessageOn and IdleCalendarOn show the message and the calendar;
	// off keeps what was typed for next time.
	IdleMessageOn  bool `json:"idle_message_on"`
	IdleCalendarOn bool `json:"idle_calendar_on"`
	// IdleCalendar is an iCal (.ics) address whose upcoming events are
	// listed beside the clock; IdleCalendarTitle heads the list.
	IdleCalendar      string `json:"idle_calendar"`
	IdleCalendarTitle string `json:"idle_calendar_title"`
	IdleShowInfo      bool   `json:"idle_show_info"` // device name and addresses at the bottom
}

// AirPlay access (Settings.AirPlayAccess).
const (
	AccessOpen     = ""         // anyone on the network
	AccessFirst    = "first"    // a new code on screen, once per phone (uxplay -pin)
	AccessEvery    = "every"    // a new code on screen at every connection (uxplay -pw)
	AccessFixed    = "fixed"    // AirPlayPIN, once per phone (uxplay -pin nnnn)
	AccessPassword = "password" // AirPlayPassword (uxplay -pw pwd)
)

var (
	pinRE = regexp.MustCompile(`^[0-9]{4}$`)
	// A password goes on uxplay's command line: printable, no leading "-".
	passwordRE = regexp.MustCompile(`^[^-\x00-\x1f\x7f][^\x00-\x1f\x7f]{5,63}$`)
)

// MediaRoot is the only directory the slides folder and the idle logo may
// be in. The dashboard can be reached over the network, so it must not be
// able to put arbitrary device files (the config, keys) on the screen,
// where the screen preview would show them.
var MediaRoot = "/var/lib/roomnode"

// DefaultSettings returns the settings used before any config is stored.
func DefaultSettings() Settings {
	return Settings{
		SlidesDir:        "/var/lib/roomnode/slides",
		SlidesInterval:   10,
		SlidesTransition: "fade",
		AirPlayEnabled:   true,
		AirPlayOverride:  true,
		AirPlayFPS:       30,
		WebZoom:          100,
		Volume:           100,
		IdleShowInfo:     true,
	}
}

var (
	resRE      = regexp.MustCompile(`^\d{2,5}x\d{2,5}(@\d+(\.\d+)?)?$`)
	outputRE   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)
	imageExtRE = regexp.MustCompile(`(?i)\.(png|jpe?g|webp|gif|svg)$`)
)

// underMediaRoot reports whether p is a clean absolute path in MediaRoot.
func underMediaRoot(p string) bool {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return false
	}
	rel, err := filepath.Rel(MediaRoot, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// Validate checks settings. Messages are written for the dashboard.
func (s Settings) Validate() error {
	var errs []error
	if s.Resolution != "" && !resRE.MatchString(s.Resolution) {
		errs = append(errs, fmt.Errorf("resolution %q isn't valid: use width x height, like 1920x1080 or 3840x2160@30", s.Resolution))
	}
	if !slices.Contains([]int{0, 90, 180, 270}, s.Rotation) {
		errs = append(errs, errors.New("rotation must be 0, 90, 180 or 270 degrees"))
	}
	if s.Output != "" && !outputRE.MatchString(s.Output) {
		errs = append(errs, fmt.Errorf("video output %q isn't valid: use an output name like HDMI-A-1", s.Output))
	}
	if s.WebURL != "" {
		u, err := url.Parse(s.WebURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.ContainsAny(s.WebURL, " \n\r\t") {
			errs = append(errs, fmt.Errorf("web page address %q isn't valid: it should start with https:// (or http://)", s.WebURL))
		}
	}
	if s.IdleLogo != "" && (!underMediaRoot(s.IdleLogo) || !imageExtRE.MatchString(s.IdleLogo)) {
		errs = append(errs, fmt.Errorf("logo must be a picture (PNG, JPG, WebP, GIF or SVG) inside %s", MediaRoot))
	}
	if s.WebRefresh < 0 || s.WebRefresh > 1440 {
		return fmt.Errorf("web refresh must be 0 to 1440 minutes")
	}
	if s.WebZoom < 25 || s.WebZoom > 300 {
		errs = append(errs, errors.New("zoom must be between 25% and 300%"))
	}
	if _, preset := BackgroundPreset(s.IdleBackground); !preset && s.IdleBackground != "" && (!underMediaRoot(s.IdleBackground) || !imageExtRE.MatchString(s.IdleBackground)) {
		errs = append(errs, fmt.Errorf("background must be a picture (PNG, JPG, WebP, GIF or SVG) inside %s", MediaRoot))
	}
	if s.IdleCalendar != "" {
		u, err := url.Parse(s.IdleCalendar)
		if err != nil || u.Host == "" || strings.ContainsAny(s.IdleCalendar, " \n\r\t") ||
			(u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "webcal" && u.Scheme != "webcals") {
			errs = append(errs, errors.New("calendar address isn't valid: copy the calendar's iCal (.ics) link, starting with https:// or webcal://"))
		}
	}
	if len(s.IdleCalendarTitle) > 60 {
		errs = append(errs, errors.New("calendar heading can be at most 60 characters"))
	}
	if s.VideoSink != "" && s.VideoSink != "gl" && s.VideoSink != "wayland" {
		errs = append(errs, errors.New("video playback must be standard or OpenGL"))
	}
	switch s.AirPlayAccess {
	case AccessOpen, AccessFirst, AccessEvery:
	case AccessFixed:
		if !pinRE.MatchString(s.AirPlayPIN) {
			errs = append(errs, errors.New("the AirPlay code must be 4 digits"))
		}
	case AccessPassword:
		if !passwordRE.MatchString(s.AirPlayPassword) {
			errs = append(errs, errors.New("the AirPlay password must be 6 to 64 characters and can't start with \"-\""))
		}
	default:
		errs = append(errs, fmt.Errorf("unknown AirPlay access %q", s.AirPlayAccess))
	}
	if s.AirPlayPIN != "" && !pinRE.MatchString(s.AirPlayPIN) {
		errs = append(errs, errors.New("the AirPlay code must be 4 digits"))
	}
	if s.Volume < 0 || s.Volume > 100 {
		errs = append(errs, errors.New("volume must be 0 to 100%"))
	}
	if len(s.AudioOutput) > 300 || strings.ContainsFunc(s.AudioOutput, func(r rune) bool { return r < ' ' || r == 0x7f }) ||
		(s.AudioOutput != "" && !strings.HasPrefix(s.AudioOutput, "profile:") && !strings.HasPrefix(s.AudioOutput, "sink:")) {
		errs = append(errs, errors.New("unknown sound output"))
	}
	if s.AirPlayFPS < 0 || s.AirPlayFPS > 120 {
		errs = append(errs, errors.New("AirPlay frame rate must be between 0 and 120"))
	}
	return errors.Join(errs...)
}

// legacy holds keys older versions stored, so their config files load.
type legacy struct {
	Mode  *string `json:"mode"`  // "auto" or "manual"
	Rules *string `json:"rules"` // priority rules text
	// AirPlayCode was an on/off switch for a code on screen; it is
	// airplay_access now.
	AirPlayCode *bool `json:"airplay_require_code"`
	// Program paths used to be settings; they are now Manager options
	// (set on the command line), not settable over the network.
	ChromiumPath *string `json:"chromium_path"`
	UxPlayPath   *string `json:"uxplay_path"`
	NDIViewerCmd *string `json:"ndi_viewer_cmd"`
	// SwitchFade was a fade through black between sources; sway didn't
	// draw it (roomnode #1), so switches cut.
	SwitchFade *int `json:"switch_fade"`
}

// parseSettings decodes raw over the defaults and validates. Settings from
// older versions (priority rules, manual mode, a fixed AirPlay PIN) are
// migrated: to the airplay_override switch, and to airplay_access (the old
// code switch promised a new code every time; a fixed PIN stays fixed).
func parseSettings(raw json.RawMessage) (Settings, error) {
	s := DefaultSettings()
	if len(raw) == 0 || string(raw) == "null" {
		return s, nil
	}
	var aux struct {
		Settings
		legacy
	}
	aux.Settings = s
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&aux); err != nil {
		return Settings{}, fmt.Errorf("display settings: %w", err)
	}
	s = aux.Settings
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(raw, &keys)
	if _, set := keys["airplay_override"]; !set && (aux.Mode != nil || aux.Rules != nil) {
		manual := aux.Mode != nil && *aux.Mode == "manual"
		overrides := aux.Rules == nil || strings.TrimSpace(*aux.Rules) == "" ||
			strings.Contains(strings.ToLower(*aux.Rules), "airplay overrides")
		s.AirPlayOverride = !manual && overrides
	}
	// The message and calendar switches came later: on if one was set.
	if _, set := keys["idle_message_on"]; !set {
		s.IdleMessageOn = s.IdleMessage != ""
	}
	if _, set := keys["idle_calendar_on"]; !set {
		s.IdleCalendarOn = s.IdleCalendar != ""
	}
	if _, set := keys["volume"]; !set {
		s.Volume = 100
	}
	if _, set := keys["web_zoom"]; !set || s.WebZoom == 0 {
		s.WebZoom = 100
	}
	if _, set := keys["airplay_access"]; !set {
		switch {
		case aux.AirPlayCode != nil && *aux.AirPlayCode:
			s.AirPlayAccess = AccessEvery
		case aux.AirPlayCode == nil && s.AirPlayPIN != "":
			s.AirPlayAccess = AccessFixed // from before the code switch
		}
	}
	if err := s.Validate(); err != nil {
		return Settings{}, err
	}
	return s, nil
}

// Dashboard pages (Field.Group) of the display section.
const (
	GroupAirPlay = "airplay"
	GroupWeb     = "web"
	GroupNDI     = "ndi"
	GroupIdle    = "idle"
	GroupOutput  = "output"
)

// CalendarURL is the idle screen's calendar address ("" when none or off).
func (m *Manager) CalendarURL() string {
	if s := m.settings(); s.IdleCalendarOn {
		return s.IdleCalendar
	}
	return ""
}

// backgroundPresets are the idle screen's built-in grounds: the design
// system's dark surfaces, all dark enough for caliche text.
// Patterns are faint line work on one of those grounds (Pattern names an
// SVG in internal/ui/static/patterns, served to the idle page at /patterns/).
var backgroundPresets = []struct{ Value, Label, Colour, Pattern string }{
	{"preset:mesquite", "Mesquite", "#2A301F", ""},
	{"preset:slate", "Slate", "#232D34", ""},
	{"preset:clay", "Clay", "#3E241C", ""},
	{"preset:ochre", "Ochre", "#423822", ""},
	{"preset:stone", "Stone", "#2A2925", ""},
	// The design system's trace pattern (brand kit 11_Patterns), its dark
	// and PCB colourways and two recolourings of the dark one.
	{"preset:traces", "Traces", "#1D1C18", "traces"},
	{"preset:traces-mesquite", "Mesquite traces", "#2A301F", "traces-mesquite"},
	{"preset:traces-slate", "Slate traces", "#232D34", "traces-slate"},
	{"preset:circuit", "Circuit board", "#1C4A31", "circuit"},
	{"preset:dots", "Dots", "#1D1C18", "dots"},
	{"preset:grid", "Grid", "#232D34", "grid"},
}

// BackgroundPattern returns the pattern of a built-in background value
// ("" for a plain colour or a picture).
func BackgroundPattern(v string) string {
	for _, p := range backgroundPresets {
		if p.Value == v {
			return p.Pattern
		}
	}
	return ""
}

// BackgroundPreset returns the colour of a built-in background value.
func BackgroundPreset(v string) (string, bool) {
	for _, p := range backgroundPresets {
		if p.Value == v {
			return p.Colour, true
		}
	}
	return "", false
}

// audioChoices is Automatic, the outputs that can play now, and the one
// chosen before if it isn't there now (a screen unplugged).
func (m *Manager) audioChoices() []config.Option {
	out := []config.Option{{Value: "", Label: "Automatic"}}
	if m.opt.Audio != nil {
		for _, o := range m.opt.Audio.Outputs() {
			out = append(out, config.Option{Value: o.Key, Label: o.Label})
		}
	}
	if cur := m.settings().AudioOutput; cur != "" && !slices.ContainsFunc(out, func(o config.Option) bool { return o.Value == cur }) {
		out = append(out, config.Option{Value: cur, Label: "Not connected: " + cur[strings.LastIndexAny(cur, ":/")+1:]})
	}
	return out
}

// resolutionChoices is Automatic, the screen's modes, and a mode set
// before (typed by hand, or for a screen not plugged in now).
func (m *Manager) resolutionChoices() []config.Option {
	out := append([]config.Option{{Value: "", Label: "Automatic (the screen's best)"}}, m.modes()...)
	if cur := m.settings().Resolution; cur != "" && !slices.ContainsFunc(out, func(o config.Option) bool { return o.Value == cur }) {
		out = append(out, config.Option{Value: cur, Label: cur})
	}
	return out
}

// modes lists the screen's modes as resolution choices, best first.
func (m *Manager) modes() []config.Option {
	m.mu.Lock()
	outs := m.outputs
	want := m.set.Output
	m.mu.Unlock()
	var out []config.Option
	seen := map[string]bool{}
	for _, o := range outs {
		if !o.Active || (want != "" && o.Name != want) {
			continue
		}
		for _, md := range o.Modes {
			hz := strconv.FormatFloat(math.Round(float64(md.Refresh)/10)/100, 'f', -1, 64)
			v := fmt.Sprintf("%dx%d@%s", md.Width, md.Height, hz)
			if md.Width <= 0 || md.Height <= 0 || md.Refresh <= 0 || seen[v] {
				continue
			}
			seen[v] = true
			out = append(out, config.Option{Value: v, Label: fmt.Sprintf("%d × %d at %s Hz", md.Width, md.Height, hz)})
		}
		break
	}
	return out
}

// pictureField is a choice of the uploaded pictures, shown as thumbnails;
// the background also offers the built-in colours.
func (m *Manager) pictureField(key, label, help string) config.Field {
	area := "logos"
	if key == "idle_background" {
		area = "backgrounds"
	}
	f := config.Field{Group: GroupIdle, Key: key, Label: label, Type: "picture", Help: help, Upload: area,
		Choices: []config.Option{{Value: "", Label: "None"}}}
	if key == "idle_background" {
		f.Choices[0] = config.Option{Value: "", Label: "Charcoal", Swatch: "#1D1C18"}
		for _, p := range backgroundPresets {
			o := config.Option{Value: p.Value, Label: p.Label, Swatch: p.Colour}
			if p.Pattern != "" {
				o.Image = "/ui-static/patterns/" + p.Pattern + ".svg"
			}
			f.Choices = append(f.Choices, o)
		}
	}
	if m.opt.Pictures != nil {
		for _, p := range m.opt.Pictures(area) {
			f.Choices = append(f.Choices, config.Option{Value: p, Label: filepath.Base(p), Image: "/media/" + area + "/" + url.PathEscape(filepath.Base(p))})
		}
	}
	// Keep a value set before the Media page (a path typed by hand).
	cur := m.settings()
	p := map[string]string{"idle_logo": cur.IdleLogo, "idle_background": cur.IdleBackground}[key]
	if _, preset := BackgroundPreset(p); p != "" && !preset && !slices.ContainsFunc(f.Choices, func(o config.Option) bool { return o.Value == p }) {
		f.Choices = append(f.Choices, config.Option{Value: p, Label: filepath.Base(p)})
	}
	return f
}

// Fields implements config.Schema.
func (m *Manager) Fields() []config.Field {
	return []config.Field{
		{Group: GroupAirPlay, Key: "airplay_enabled", Label: "Let phones and computers AirPlay to this screen", Type: "bool",
			Help: "iPhones, iPads and Macs on the same network see this screen in their Screen Mirroring list."},
		{Group: GroupAirPlay, Key: "airplay_name", Label: "AirPlay name", Type: "string", Placeholder: "Same as the device name",
			Help: "The name people pick on their phone. Leave blank to use the device name."},
		{Group: GroupAirPlay, Key: "airplay_override", Label: "Allow AirPlay to override what's on screen", Type: "bool",
			Help: "On: when someone starts mirroring, it takes over the screen, and whatever was showing comes back when they stop. Off: AirPlay only shows when AirPlay is the selected source."},
		{Group: GroupAirPlay, Key: "airplay_access", Label: "Who can connect", Type: "select", Required: true,
			Choices: []config.Option{
				{Value: AccessOpen, Label: "Anyone on the network"},
				{Value: AccessFirst, Label: "Code on screen, the first time a phone connects"},
				{Value: AccessEvery, Label: "Code on screen, every time"},
				{Value: AccessFixed, Label: "A fixed code"},
				{Value: AccessPassword, Label: "A password"},
			},
			Help: "A code on screen proves the person is in the room. The first time: like an Apple TV, a phone that typed it once is remembered. Every time: a new code each time anyone connects. A fixed code or a password is the same for everyone, so it works for people outside the room too."},
		{Group: GroupAirPlay, Key: "airplay_pin", Label: "Fixed code", Type: "string", Placeholder: "4 digits", ShowIf: "airplay_access=" + AccessFixed,
			Help: "The 4 digits people type, the first time their phone connects."},
		{Group: GroupAirPlay, Key: "airplay_password", Label: "Password", Type: "password", ShowIf: "airplay_access=" + AccessPassword,
			Help: "At least 6 characters. Phones remember it after the first time."},
		{Group: GroupAirPlay, Key: "airplay_fps", Label: "Highest frame rate", Type: "int", Min: config.Int(0), Max: config.Int(120), Advanced: true,
			Help: "Frames per second asked of the phone. 30 is smooth and light on the network."},

		{Group: GroupWeb, Key: "web_url", Label: "URL", Type: "string", Placeholder: "https://example.com/welcome"},
		{Group: GroupWeb, Key: "web_zoom", Label: "Zoom", Type: "select", Required: true,
			Choices: []config.Option{{Value: "50", Label: "50%"}, {Value: "67", Label: "67%"}, {Value: "75", Label: "75%"}, {Value: "90", Label: "90%"}, {Value: "100", Label: "100%"},
				{Value: "110", Label: "110%"}, {Value: "125", Label: "125%"}, {Value: "150", Label: "150%"}, {Value: "175", Label: "175%"}, {Value: "200", Label: "200%"}}},
		{Group: GroupWeb, Key: "web_refresh", Label: "Refresh", Type: "select", Required: true,
			Choices: []config.Option{{Value: "0", Label: "Never"}, {Value: "1", Label: "Every minute"}, {Value: "5", Label: "Every 5 minutes"}, {Value: "15", Label: "Every 15 minutes"},
				{Value: "30", Label: "Every 30 minutes"}, {Value: "60", Label: "Every hour"}, {Value: "360", Label: "Every 6 hours"}, {Value: "1440", Label: "Every day"}}},

		{Group: GroupIdle, Key: "idle_message_on", Label: "Message", Type: "bool"},
		{Group: GroupIdle, Key: "idle_message", Label: "Message text", Type: "string", Placeholder: "Welcome!", ShowIf: "idle_message_on=on",
			Help: "Shown under the clock."},
		{Group: GroupIdle, Key: "idle_calendar_on", Label: "Calendar", Type: "bool"},
		{Group: GroupIdle, Key: "idle_calendar", Label: "Calendar link", Type: "string", Placeholder: "https://calendar.google.com/…/basic.ics", ShowIf: "idle_calendar_on=on",
			Help: "An iCal (.ics) link, like a room's public Google, Outlook or Planning Center calendar."},
		{Group: GroupIdle, Key: "idle_calendar_title", Label: "Calendar heading", Type: "string", Placeholder: "Coming up", ShowIf: "idle_calendar_on=on"},
		m.pictureField("idle_logo", "Logo", "Shown above the clock."),
		m.pictureField("idle_background", "Background", "Pictures are darkened so the text stays readable."),
		{Group: GroupIdle, Key: "idle_show_info", Label: "Show the device name and address", Type: "bool"},

		{Group: GroupOutput, Key: "resolution", Label: "Resolution", Type: "select",
			Choices: m.resolutionChoices()},
		{Group: GroupOutput, Key: "rotation", Label: "Rotation", Type: "select", Required: true,
			Choices: []config.Option{{Value: "0", Label: "Normal"}, {Value: "90", Label: "90° (portrait)"}, {Value: "180", Label: "180° (upside down)"}, {Value: "270", Label: "270° (portrait)"}}},
		{Group: GroupOutput, Key: "mirror", Label: "Flip horizontally", Type: "bool",
			Help: "Left to right, for rear projection."},
		{Group: GroupOutput, Key: "flip_vertical", Label: "Flip vertically", Type: "bool",
			Help: "Top to bottom, for a projector mounted upside down without its own setting."},
		{Group: GroupOutput, Key: "audio_output", Label: "Sound output", Type: "select", Choices: m.audioChoices()},
		{Group: GroupOutput, Key: "volume", Label: "Volume (%)", Type: "int", Min: config.Int(0), Max: config.Int(100), Required: true},
		// video_sink and output stay settable through the API and config
		// file: OpenGL works on every device so far, and one screen is all
		// a roomnode drives.
	}
}
