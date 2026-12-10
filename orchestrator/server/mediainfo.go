package server

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// mediaInfo is what the content library knows about a video: its length
// and its video codec. Rooms play videos in Chromium, which takes H.264,
// VP8/VP9 and AV1, not HEVC.
type mediaInfo struct {
	DurationMS int64  `json:"duration_ms,omitempty"`
	Codec      string `json:"codec,omitempty"` // MP4 sample entry (e.g. avc1), or "webm"
	Unreadable bool   `json:"unreadable,omitempty"`
}

// MarshalJSON adds the problem, for API clients.
func (m mediaInfo) MarshalJSON() ([]byte, error) {
	type plain mediaInfo
	return json.Marshal(struct {
		plain
		Problem string `json:"problem,omitempty"`
	}{plain(m), m.Problem()})
}

// isVideo says whether a file is one the library reads.
func isVideo(name, contentType string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return strings.HasPrefix(contentType, "video/") || ext == ".mp4" || ext == ".m4v" || ext == ".mov" || ext == ".webm"
}

// Problem says why rooms can't play the video ("" if they can, or if the
// file isn't a video).
func (m mediaInfo) Problem() string {
	switch {
	case m.Unreadable:
		return "Not a video rooms can play."
	case m.Codec == "":
		return ""
	case m.Codec == "none":
		return "No video in this file."
	case m.Codec == "hev1" || m.Codec == "hvc1":
		return "HEVC won't play in rooms. Export as H.264."
	}
	switch m.Codec {
	case "avc1", "avc3", "vp08", "vp09", "av01", "webm":
		return ""
	}
	return m.Codec + " won't play in rooms. Export as H.264."
}

// probeMedia reads a video file's details. Only MP4-family files are
// read; WebM is taken as playable with an unknown length.
func probeMedia(path, contentType string) mediaInfo {
	if !isVideo(path, contentType) {
		return mediaInfo{}
	}
	if contentType == "video/webm" || strings.EqualFold(filepath.Ext(path), ".webm") {
		return mediaInfo{Codec: "webm"}
	}
	f, err := os.Open(path)
	if err != nil {
		return mediaInfo{Unreadable: true}
	}
	defer f.Close()
	info, err := readMP4(f)
	if err != nil {
		return mediaInfo{Unreadable: true}
	}
	if info.Codec == "" {
		info.Codec = "none"
	}
	return info
}

// readMP4 finds the movie length (mvhd) and the first video track's codec.
func readMP4(r io.ReadSeeker) (mediaInfo, error) {
	end, err := r.Seek(0, io.SeekEnd)
	if err != nil {
		return mediaInfo{}, err
	}
	var pos int64
	for pos+8 <= end {
		typ, size, hdr, err := boxHeader(r, pos, end)
		if err != nil {
			return mediaInfo{}, err
		}
		if typ == "moov" {
			if size-hdr > 64<<20 {
				return mediaInfo{}, errors.New("movie header too large")
			}
			b := make([]byte, size-hdr)
			if _, err := r.Seek(pos+hdr, io.SeekStart); err != nil {
				return mediaInfo{}, err
			}
			if _, err := io.ReadFull(r, b); err != nil {
				return mediaInfo{}, err
			}
			return parseMoov(b)
		}
		pos += size
	}
	return mediaInfo{}, errors.New("no movie header")
}

// boxHeader reads the box at pos: its type, whole size and header length.
func boxHeader(r io.ReadSeeker, pos, end int64) (string, int64, int64, error) {
	var h [16]byte
	if _, err := r.Seek(pos, io.SeekStart); err != nil {
		return "", 0, 0, err
	}
	if _, err := io.ReadFull(r, h[:8]); err != nil {
		return "", 0, 0, err
	}
	size, hdr := int64(binary.BigEndian.Uint32(h[:4])), int64(8)
	switch size {
	case 0:
		size = end - pos
	case 1:
		if _, err := io.ReadFull(r, h[8:16]); err != nil {
			return "", 0, 0, err
		}
		size, hdr = int64(binary.BigEndian.Uint64(h[8:16])), 16
	}
	if size < hdr || pos+size > end {
		return "", 0, 0, errors.New("damaged box")
	}
	return string(h[4:8]), size, hdr, nil
}

// boxes splits b into child boxes.
func boxes(b []byte) map[string][][]byte {
	out := map[string][][]byte{}
	for len(b) >= 8 {
		size, hdr := uint64(binary.BigEndian.Uint32(b[:4])), uint64(8)
		if size == 1 && len(b) >= 16 {
			size, hdr = binary.BigEndian.Uint64(b[8:16]), 16
		} else if size == 0 {
			size = uint64(len(b))
		}
		if size < hdr || size > uint64(len(b)) {
			break
		}
		typ := string(b[4:8])
		out[typ] = append(out[typ], b[hdr:size])
		b = b[size:]
	}
	return out
}

func parseMoov(moov []byte) (mediaInfo, error) {
	var info mediaInfo
	kids := boxes(moov)
	if mv := kids["mvhd"]; len(mv) > 0 {
		b := mv[0]
		var scale, dur uint64
		switch {
		case len(b) >= 20 && b[0] == 0:
			scale, dur = uint64(binary.BigEndian.Uint32(b[12:16])), uint64(binary.BigEndian.Uint32(b[16:20]))
		case len(b) >= 32 && b[0] == 1:
			scale, dur = uint64(binary.BigEndian.Uint32(b[20:24])), binary.BigEndian.Uint64(b[24:32])
		}
		if scale > 0 {
			info.DurationMS = int64(dur * 1000 / scale)
		}
	}
	for _, trak := range kids["trak"] {
		mdia := first(boxes(trak)["mdia"])
		if mdia == nil {
			continue
		}
		mk := boxes(mdia)
		hdlr := first(mk["hdlr"])
		if len(hdlr) < 12 || string(hdlr[8:12]) != "vide" {
			continue
		}
		stbl := first(boxes(first(boxes(first(mk["minf"]))["stbl"]))["stsd"])
		if len(stbl) >= 16 {
			info.Codec = string(stbl[12:16])
		}
		break
	}
	return info, nil
}

func first(b [][]byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b[0]
}

// length shows a duration as 1:02 or 1:02:03.
func (m mediaInfo) Length() string {
	if m.DurationMS <= 0 {
		return ""
	}
	d := time.Duration(m.DurationMS) * time.Millisecond
	s := int(d.Round(time.Second).Seconds())
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}
