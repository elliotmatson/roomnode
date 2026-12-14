package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strings"

	"github.com/elliotmatson/roomnode/internal/osupdate"
)

// MergeLayers deep-merges JSON object layers in order (later wins). Objects
// merge recursively; any other value (including arrays) replaces. A JSON null
// in a later layer deletes the key. Empty layers are skipped.
func MergeLayers(layers ...json.RawMessage) (map[string]any, error) {
	out := map[string]any{}
	for i, l := range layers {
		if len(l) == 0 {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(l, &m); err != nil {
			return nil, fmt.Errorf("layer %d: %w", i, err)
		}
		mergeInto(out, m)
	}
	return out, nil
}

func mergeInto(dst, src map[string]any) {
	for k, v := range src {
		if v == nil {
			delete(dst, k)
			continue
		}
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				mergeInto(dm, sm)
				continue
			}
			cp := map[string]any{}
			mergeInto(cp, sm)
			dst[k] = cp
			continue
		}
		dst[k] = v
	}
}

// ConfigVersion is a stable content hash of a config document. encoding/json
// sorts map keys, so equal documents hash equally.
func ConfigVersion(doc map[string]any) (string, []byte, error) {
	b, err := json.Marshal(doc)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8]), b, nil
}

// RolloutBucket places a device in [0,100) for a rollout. It is stable per
// (rollout, device), so a device admitted at 10% stays admitted at 50%.
func RolloutBucket(rolloutID int64, deviceID string) int {
	h := fnv.New32a()
	fmt.Fprintf(h, "%d/%s", rolloutID, deviceID)
	return int(h.Sum32() % 100)
}

// InStage reports whether a device is targeted at the given stage percentage.
func InStage(rolloutID int64, deviceID string, percent int) bool {
	if percent >= 100 {
		return true
	}
	return RolloutBucket(rolloutID, deviceID) < percent
}

// ShouldHalt reports whether a rollout's failure ratio has reached the
// threshold (0..1). It needs at least one failure.
func ShouldHalt(failed, succeeded int, threshold float64) bool {
	if failed == 0 {
		return false
	}
	return float64(failed)/float64(failed+succeeded) >= threshold
}

// upgrade reports whether moving from version running to target is an
// upgrade. Versions are x.y.z, x.y or x with an optional -pre-release
// (0.1.0-beta.11, test builds like 0.1.0-beta.10.1.g19ebb46); when either
// can't be read, it isn't one: a rollout never guesses.
func upgrade(running, target string) bool {
	r, ok1 := semver(running)
	t, ok2 := semver(target)
	return ok1 && ok2 && osupdate.Compare(t, r) > 0
}

// semver pads a version's numeric part to x.y.z for osupdate.Compare.
func semver(v string) (string, bool) {
	core, pre, hasPre := strings.Cut(strings.TrimPrefix(strings.TrimSpace(v), "v"), "-")
	parts := strings.Split(core, ".")
	if len(parts) > 3 || (hasPre && pre == "") {
		return "", false
	}
	for _, p := range parts {
		if p == "" || strings.Trim(p, "0123456789") != "" {
			return "", false
		}
	}
	for len(parts) < 3 {
		parts = append(parts, "0")
	}
	out := strings.Join(parts, ".")
	if hasPre {
		out += "-" + pre
	}
	return out, true
}

func hashSecret(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randomToken(prefix string) string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + hex.EncodeToString(b)
}
