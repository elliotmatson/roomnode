package server

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// box builds an MP4 box.
func box(typ string, body ...[]byte) []byte {
	b := bytes.Join(body, nil)
	out := binary.BigEndian.AppendUint32(nil, uint32(8+len(b)))
	return append(append(out, typ...), b...)
}

// fakeMP4 is the smallest MP4 the reader understands: a movie header with
// timescale 1000 and the given length, and one video track.
func fakeMP4(codec string, ms uint32, moovLast bool) []byte {
	mvhd := make([]byte, 20)
	binary.BigEndian.PutUint32(mvhd[12:], 1000)
	binary.BigEndian.PutUint32(mvhd[16:], ms)
	hdlr := append(make([]byte, 8), "vide"...)
	hdlr = append(hdlr, make([]byte, 12)...)
	stsd := append(make([]byte, 8), box(codec, make([]byte, 8))...)
	trak := box("trak", box("mdia", box("hdlr", hdlr), box("minf", box("stbl", box("stsd", stsd)))))
	moov := box("moov", box("mvhd", mvhd), trak)
	ftyp, mdat := box("ftyp", []byte("isom")), box("mdat", make([]byte, 1000))
	if moovLast {
		return bytes.Join([][]byte{ftyp, mdat, moov}, nil)
	}
	return bytes.Join([][]byte{ftyp, moov, mdat}, nil)
}

// fakeFragmented is a fragmented MP4: an empty movie header (length 0),
// then two fragments of 10 samples of 0.5 s each for video track 1.
func fakeFragmented() []byte {
	mvhd := make([]byte, 20)
	binary.BigEndian.PutUint32(mvhd[12:], 1000)
	tkhd := make([]byte, 20)
	binary.BigEndian.PutUint32(tkhd[12:], 1)
	mdhd := make([]byte, 20)
	binary.BigEndian.PutUint32(mdhd[12:], 1000)
	hdlr := append(append(make([]byte, 8), "vide"...), make([]byte, 12)...)
	stsd := append(make([]byte, 8), box("avc1", make([]byte, 8))...)
	trak := box("trak", box("tkhd", tkhd), box("mdia", box("mdhd", mdhd), box("hdlr", hdlr), box("minf", box("stbl", box("stsd", stsd)))))
	trex := make([]byte, 20)
	binary.BigEndian.PutUint32(trex[4:], 1)
	moov := box("moov", box("mvhd", mvhd), trak, box("mvex", box("trex", trex)))
	tfhd := []byte{0, 0, 0, 0x08, 0, 0, 0, 1, 0, 0, 0x01, 0xf4} // default duration 500
	trun := []byte{0, 0, 0, 0, 0, 0, 0, 10}
	moof := box("moof", box("traf", box("tfhd", tfhd), box("trun", trun)))
	return bytes.Join([][]byte{box("ftyp", []byte("isom")), moov, moof, box("mdat", make([]byte, 10)), moof, box("mdat", make([]byte, 10))}, nil)
}

func TestProbeMedia(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, b, 0o644)
		return p
	}
	cases := []struct {
		name, ctype string
		data        []byte
		length      string
		problem     bool
	}{
		{"a.mp4", "video/mp4", fakeMP4("avc1", 95_000, false), "1:35", false},
		{"b.mp4", "video/mp4", fakeMP4("avc1", 3_725_000, true), "1:02:05", false},
		{"c.mov", "video/quicktime", fakeMP4("hvc1", 10_000, false), "0:10", true},
		{"d.mp4", "video/mp4", []byte("not a video at all"), "", true},
		{"e.webm", "video/webm", []byte("x"), "", false},
		{"g.mp4", "video/mp4", fakeFragmented(), "0:10", false},
		{"f.png", "image/png", []byte("x"), "", false},
	}
	for _, c := range cases {
		m := probeMedia(write(c.name, c.data), c.ctype)
		if m.Length() != c.length || (m.Problem() != "") != c.problem {
			t.Errorf("%s: %+v length %q", c.name, m, m.Length())
		}
	}
}
