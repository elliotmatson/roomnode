// Package fleetapi holds the wire types shared by the roomnode device fleet
// client (internal/fleet) and the orchestrator server.
//
// Device endpoints (all JSON; all but enroll take "Authorization: Bearer <api_key>"):
//
//	POST /api/v1/enroll                 EnrollRequest  -> EnrollResponse
//	POST /api/v1/device/heartbeat       Heartbeat      -> HeartbeatResponse
//	GET  /api/v1/device/config                         -> DesiredConfig
//	POST /api/v1/device/config/applied  ConfigApplied  -> 204
//	POST /api/v1/device/update/result   UpdateResult   -> 204
//	GET  /content/{name}                               -> file bytes
//
// Added with the command channel. A device only uses them when the heartbeat
// response lists the matching Features, so new devices keep working with old
// orchestrators (and old devices simply never call them):
//
//	GET  /api/v1/device/commands?wait=25s                -> CommandPoll (long-poll)
//	POST /api/v1/device/commands/{id}/result  CommandResult -> 204
//	POST /api/v1/device/schema          SchemaReport     -> 204
//	PUT  /api/v1/device/preview         image/jpeg body  -> 204
//
// Devices sit behind NAT and only make outbound calls, so the orchestrator
// queues commands and the device keeps a long-poll open to receive them
// within a second or two, then acknowledges each with a CommandResult.
package fleetapi

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/elliotmatson/roomnode/internal/config"
)

// EnrollRequest exchanges an enrollment token for a per-device credential.
type EnrollRequest struct {
	Token    string `json:"token"`
	Hostname string `json:"hostname"`
	Model    string `json:"model,omitempty"`
	Arch     string `json:"arch,omitempty"`
	Version  string `json:"version,omitempty"`
	// Nonce makes enrolling retry-safe: repeating a request with the same
	// token and nonce (say, after a lost response) returns a new key for
	// the same device instead of spending a single-use token. 16–200 chars.
	Nonce string `json:"nonce,omitempty"`
}

// EnrollResponse carries the device credential. APIKey is shown once; the
// server stores only its hash.
type EnrollResponse struct {
	DeviceID string `json:"device_id"`
	APIKey   string `json:"api_key"`
}

// Status is what a device reports about itself on every heartbeat.
type Status struct {
	Hostname      string            `json:"hostname"`
	Model         string            `json:"model,omitempty"`
	Arch          string            `json:"arch,omitempty"`
	Version       string            `json:"version"`
	IPs           []string          `json:"ips,omitempty"`
	CurrentSource string            `json:"current_source,omitempty"`
	Addons        map[string]string `json:"addons,omitempty"` // add-on name -> state ("running", "stopped", "error: ...")
	// The fields below are optional; older devices don't send them.
	Screen       *Screen  `json:"screen,omitempty"`
	Sources      []Source `json:"sources,omitempty"`      // what the display can show
	Capabilities []string `json:"capabilities,omitempty"` // command types the device accepts (Cmd*), plus CapOSUpdate
	// OSVersion is the running OS image version (IMAGE_VERSION in
	// /usr/lib/os-release); devices not installed from an image send their
	// roomnoded version. After an update and reboot it equals the release's
	// version, which is how the orchestrator knows the update took.
	OSVersion string `json:"os_version,omitempty"`
	// Display is DisplayOK or DisplayNone (no monitor connected: there is
	// no screen preview). Empty when the device can't tell.
	Display string `json:"display,omitempty"`
	// Presentation is what the orchestrator's presentation plays now and
	// next by its schedule; nil when the room has none.
	Presentation *PresentationStatus `json:"presentation,omitempty"`
	// Sound is the room's sound output and level; nil from older rooms
	// and rooms without sound.
	Sound *Sound `json:"sound,omitempty"`
}

// Sound is where a room's sound goes and how loud it was lately.
type Sound struct {
	Output string `json:"output,omitempty"` // the output sound goes to now ("" for none)
	// Chosen is the output picked in settings ("" for Automatic); Missing
	// means it isn't there (unplugged, or the TV is off).
	Chosen  string `json:"chosen,omitempty"`
	Missing bool   `json:"missing,omitempty"`
	Volume  int    `json:"volume"`
	// Peak is the loudest moment in the last PeakSeconds, in dBFS (0 is
	// full scale, SoundFloor or below is silence); nil when not measured.
	Peak        *float64 `json:"peak,omitempty"`
	PeakSeconds int      `json:"peak_seconds,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// SoundFloor is the quietest level a room measures.
const SoundFloor = -60.0

// PresentationStatus is a room's presentation, now and next.
type PresentationStatus struct {
	Playing string `json:"playing,omitempty"` // presentation name; "" for nothing
	Next    string `json:"next,omitempty"`    // what the schedule plays next ("Nothing" for none)
	NextAt  string `json:"next_at,omitempty"` // RFC 3339, in the room's time zone
	// Override: what plays instead of the schedule (a name, or "Nothing"),
	// who chose it ("dashboard", "orchestrator", "link: Sam") and until
	// when (RFC 3339; "" until changed).
	Override string `json:"override,omitempty"`
	By       string `json:"by,omitempty"`
	Until    string `json:"until,omitempty"`
	Paused   bool   `json:"paused,omitempty"`
	// OwnPlace: Previous or Next moved this room off the shared timing.
	OwnPlace bool `json:"own_place,omitempty"`
	// Local lists the room's own presentations (made on its dashboard),
	// which Play can choose too.
	Local []PresentationRef `json:"local,omitempty"`
	// Slide and Next: the slide on screen and the one after it, for the
	// phone remote.
	Slide     *SlideStatus `json:"slide,omitempty"`
	NextSlide *SlideStatus `json:"next_slide,omitempty"`
	// Problems stop presentations playing as they should (a download
	// failed, not enough space, nothing can play).
	Problems []string `json:"problems,omitempty"`
	// Storage is the room's media and disk, in bytes; nil from older rooms.
	Storage *StorageStatus `json:"storage,omitempty"`
}

// StorageStatus is a room's disk, as its presentations use it.
type StorageStatus struct {
	Used    int64 `json:"used"`
	Free    int64 `json:"free"`
	Total   int64 `json:"total"`
	Reserve int64 `json:"reserve"`
}

// SlideStatus is a slide as the phone remote shows it.
type SlideStatus struct {
	Label  string `json:"label"` // "2 of 8 · Picture"
	Number int    `json:"number"`
	Count  int    `json:"count"`
}

// PresentationRef names a presentation.
type PresentationRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Status.Display values.
const (
	DisplayOK   = "ok"
	DisplayNone = "none"
)

// CapOSUpdate in Status.Capabilities means the device installs OS updates
// (RAUC image installs). Devices without it reject every Update.
const CapOSUpdate = "os_update"

// Screen is live detail about what is on the display.
type Screen struct {
	Connected  bool   `json:"connected"` // the current source is delivering video
	Resolution string `json:"resolution,omitempty"`
	FrameRate  string `json:"frame_rate,omitempty"`
	AirPlay    string `json:"airplay,omitempty"` // "mirroring", "ready", "off", "error: ..."
}

// Source is one thing the display can show.
type Source struct {
	Name string `json:"name"`
	Kind string `json:"kind"` // "ndi", "airplay", "web", "idle", "presentation"
}

// Heartbeat is sent periodically by the device.
type Heartbeat struct {
	Status
	AppliedConfigVersion string `json:"applied_config_version,omitempty"`
}

// Update instructs the device to install a release.
type Update struct {
	ReleaseID int64  `json:"release_id"`
	RolloutID int64  `json:"rollout_id"`
	Version   string `json:"version"`
	BundleURL string `json:"bundle_url"`
	SHA256    string `json:"sha256,omitempty"`
}

// HeartbeatResponse tells the device what to do next.
type HeartbeatResponse struct {
	ConfigVersion string  `json:"config_version"` // desired config version; pull if != applied
	Update        *Update `json:"update,omitempty"`
	PollSeconds   int     `json:"poll_seconds,omitempty"`
	// Features the orchestrator supports (FeatureCommands, FeatureSchema).
	// Older orchestrators send none, and the device then skips those calls.
	Features []string `json:"features,omitempty"`
	// SchemaHash is the hash of the SchemaReport the orchestrator has stored
	// for this device; the device sends its schema again when it differs.
	SchemaHash string `json:"schema_hash,omitempty"`
}

// Orchestrator features advertised in HeartbeatResponse.Features.
const (
	FeatureCommands = "commands" // long-poll command channel and preview upload
	FeatureSchema   = "schema"   // settings schema reporting
)

// Command types.
const (
	CmdSelectSource = "select_source" // SelectSourceArgs
	CmdIdentify     = "identify"      // IdentifyArgs (optional)
	CmdRestart      = "restart"       // restart roomnoded; acknowledged before it happens
	CmdReboot       = "reboot"        // reboot the device; acknowledged before it happens
	CmdSetSection   = "set_section"   // SetSectionArgs
	CmdPreview      = "preview"       // upload a fresh screen preview now
	CmdPresentation = "presentation"  // PresentationArgs
)

// Command is one queued instruction for a device.
type Command struct {
	ID        int64           `json:"id"`
	Type      string          `json:"type"`
	Args      json.RawMessage `json:"args,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

// SelectSourceArgs are the arguments of CmdSelectSource.
type SelectSourceArgs struct {
	Source string `json:"source"`
}

// IdentifyArgs are the arguments of CmdIdentify: how long the display shows
// its name. 0 means the default (15 s); the device clamps it to 5..120.
type IdentifyArgs struct {
	Seconds int `json:"seconds,omitempty"`
}

// SetSectionArgs are the arguments of CmdSetSection. Values are overlaid on
// the section's current settings, like a device dashboard form submit: keys
// that are absent keep their value, and an absent password field stays
// unchanged. The device validates (config.Section.Set) and reports errors
// in the CommandResult.
type SetSectionArgs struct {
	Section string         `json:"section"`
	Values  map[string]any `json:"values"`
}

// PresentationArgs are the arguments of CmdPresentation: one of the room
// controls (docs/design/remote.md). Action is next, previous, pause,
// resume, play (ID, for Minutes or until the schedule's next change;
// ID "" plays nothing), source (Source) or schedule (back to schedule).
type PresentationArgs struct {
	Action    string `json:"action"`
	ID        string `json:"id,omitempty"`
	Minutes   int    `json:"minutes,omitempty"`
	UntilNext bool   `json:"until_next,omitempty"`
	Source    string `json:"source,omitempty"`
	By        string `json:"by,omitempty"` // shown in the room's status; default "orchestrator"
}

// CommandPoll is the long-poll response.
type CommandPoll struct {
	Commands []Command `json:"commands"`
	// Watch is true while someone has the device open in the orchestrator;
	// the device then uploads a screen preview every PreviewSeconds.
	Watch          bool `json:"watch,omitempty"`
	PreviewSeconds int  `json:"preview_seconds,omitempty"`
}

// CommandResult acknowledges a command.
type CommandResult struct {
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`   // shown to the admin when !OK
	Message string `json:"message,omitempty"` // optional detail when OK
}

// SectionSchema describes one config.Section so the orchestrator can render
// a settings form. Values are the section's public settings, with every
// password field that is set replaced by Masked.
type SectionSchema struct {
	Name   string         `json:"name"`
	Title  string         `json:"title"`
	Group  string         `json:"group,omitempty"`
	Fields []config.Field `json:"fields,omitempty"`
	Values map[string]any `json:"values,omitempty"`
}

// Masked stands in for a secret that is set. It never leaves the device
// with the real value, and sending it back means "unchanged".
const Masked = "********"

// MaskValues replaces secrets in a section's values with Masked: every
// "password" field and, for a section without a schema, any key that looks
// like a secret. Empty secrets stay empty so "not set" stays visible.
func MaskValues(vals map[string]any, fields []config.Field) {
	mask := func(k string) {
		v, ok := vals[k]
		if !ok || v == nil {
			return
		}
		if s, ok := v.(string); ok && s == "" {
			return
		}
		vals[k] = Masked
	}
	if len(fields) == 0 {
		for k := range vals {
			if LooksSecret(k) {
				mask(k)
			}
		}
		return
	}
	for _, f := range fields {
		if f.Type == "password" {
			mask(f.Key)
		}
	}
}

// LooksSecret guesses from a settings key whether it holds a secret.
func LooksSecret(k string) bool {
	k = strings.ToLower(k)
	for _, w := range []string{"password", "secret", "token", "key", "hash", "credential"} {
		if strings.Contains(k, w) {
			return true
		}
	}
	return false
}

// SchemaReport is sent after enrolling and whenever the schema or values
// change (the device compares Hash with HeartbeatResponse.SchemaHash).
type SchemaReport struct {
	Hash     string          `json:"hash"`
	Sections []SectionSchema `json:"sections"`
}

// DesiredConfig is the merged (global < profiles < device) config document,
// keyed by config.Section name.
type DesiredConfig struct {
	Version string          `json:"version"`
	Config  json.RawMessage `json:"config"`
}

// ConfigApplied reports the result of importing a desired config.
type ConfigApplied struct {
	Version string `json:"version"`
	Error   string `json:"error,omitempty"`
}

// UpdateResult reports the outcome of an Update.
type UpdateResult struct {
	ReleaseID int64  `json:"release_id"`
	RolloutID int64  `json:"rollout_id"`
	Success   bool   `json:"success"`
	Error     string `json:"error,omitempty"`
}

// Device is the orchestrator's inventory record (admin API).
type Device struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"` // friendly name set by an admin, e.g. "Fellowship Hall"
	Status
	Groups               []string        `json:"groups"`
	Config               json.RawMessage `json:"config,omitempty"` // device-level layer
	DesiredConfigVersion string          `json:"desired_config_version,omitempty"`
	AppliedConfigVersion string          `json:"applied_config_version,omitempty"`
	ConfigError          string          `json:"config_error,omitempty"`
	LastSeen             time.Time       `json:"last_seen"`
	EnrolledAt           time.Time       `json:"enrolled_at"`
	// Live is true while the device holds the command channel open.
	Live bool `json:"live,omitempty"`
}
