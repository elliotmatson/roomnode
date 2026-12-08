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
package fleetapi

import (
	"encoding/json"
	"time"
)

// EnrollRequest exchanges an enrollment token for a per-device credential.
type EnrollRequest struct {
	Token    string `json:"token"`
	Hostname string `json:"hostname"`
	Model    string `json:"model,omitempty"`
	Arch     string `json:"arch,omitempty"`
	Version  string `json:"version,omitempty"`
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
}

// DesiredConfig is the merged (global < groups < device) config document,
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
	ID string `json:"id"`
	Status
	Groups               []string        `json:"groups"`
	Config               json.RawMessage `json:"config,omitempty"` // device-level layer
	DesiredConfigVersion string          `json:"desired_config_version,omitempty"`
	AppliedConfigVersion string          `json:"applied_config_version,omitempty"`
	ConfigError          string          `json:"config_error,omitempty"`
	LastSeen             time.Time       `json:"last_seen"`
	EnrolledAt           time.Time       `json:"enrolled_at"`
}
