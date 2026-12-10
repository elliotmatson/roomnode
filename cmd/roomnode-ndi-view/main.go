// Command roomnode-ndi-view shows one NDI source full screen. roomnoded's
// display manager runs it for NDI sources (see /etc/roomnode/ndi-viewer).
//
//	roomnode-ndi-view --lib-dir /var/lib/roomnode/addons/ndi/lib --source "STUDIO (Cam 1)"
//
// It loads NDI's runtime (libndi.so, downloaded by roomnoded after the
// license is accepted; never bundled) without cgo, receives the source, and
// pipes raw frames into GStreamer: one gst-launch-1.0 for video (its
// window is made full screen by sway) and one for audio. Each pipeline is restarted
// when the picture size or audio format changes.
//
// While there's no picture (the source is off or unreachable) it shows a
// "No signal" card naming the source, instead of black or a frozen frame.
//
// It prints status lines that the NDI player reads:
//
//	roomnode-ndi: video 1920x1080 30000/1001
//	roomnode-ndi: no video
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os/signal"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/elliotmatson/roomnode/internal/mdns"
)

// videoSink is the GStreamer element that draws the picture.
var videoSink = "waylandsink"

// noVideoAfter: report the signal as lost after this long without frames.
const noVideoAfter = 3 * time.Second

func main() {
	libDir := flag.String("lib-dir", "/var/lib/roomnode/addons/ndi/lib", "directory holding libndi.so")
	source := flag.String("source", "", "NDI source name, e.g. \"STUDIO (Cam 1)\"")
	gst := flag.String("gst", "gst-launch-1.0", "gst-launch program")
	noAudio := flag.Bool("no-audio", false, "don't play the source's sound")
	flag.StringVar(&videoSink, "sink", "waylandsink", "GStreamer video sink: waylandsink or glimagesink")
	flag.Parse()
	log.SetFlags(0)
	log.SetPrefix("roomnode-ndi: ")
	if *source == "" {
		log.Fatal("--source is required")
	}
	path, err := findLib(*libDir)
	if err != nil {
		log.Fatal(err)
	}
	l, err := loadLib(path)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, l, *source, *gst, !*noAudio); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, l *lib, source, gst string, audio bool) error {
	name, recvName := cstr(source), cstr("roomnode")
	src := ndiSource{name: &name[0]}
	// Connect straight to the sender's address when mDNS finds it: NDI's
	// own lookup by name doesn't always work from the kiosk session.
	var urlb []byte
	if addr := findSender(ctx, source); addr != "" {
		urlb = cstr(addr)
		src.url = &urlb[0]
		log.Printf("found %s at %s", source, addr)
	} else {
		log.Printf("%s not found over mDNS; letting NDI look it up by name", source)
	}
	create := ndiRecvCreate{
		src:         src,
		colorFormat: colorUYVYBGRA,
		bandwidth:   bandwidthHigh,
		recvName:    &recvName[0],
	}
	recv := l.recvCreate(&create)
	runtime.KeepAlive(name)
	runtime.KeepAlive(recvName)
	runtime.KeepAlive(urlb)
	if recv == 0 {
		return fmt.Errorf("could not open a receiver for %q", source)
	}
	defer l.recvDestroy(recv)
	log.Printf("connecting to %s", source)

	video := &sink{gst: gst, name: "video"}
	sound := &sink{gst: gst, name: "audio"}
	card := &sink{gst: gst, name: "no-signal card"}
	defer video.close()
	defer sound.close()
	defer card.close()

	// lost starts false so a source that never sends a frame is reported
	// ("no video") after noVideoAfter, instead of looking connected.
	lastVideo, lost := time.Now(), false
	seen := false
	// Until video arrives, report every few seconds whether NDI has a
	// connection and what the receiver gets, to tell "can't reach the
	// sender" from "connected but no frames".
	counts := map[int32]int{}
	lastReport := time.Now()
	// Frames received, to report a source arriving slower than it says.
	rate := rateMeter{start: time.Now()}
	var v ndiVideoFrame
	var a ndiAudioFrame
	var buf []byte
	for ctx.Err() == nil {
		kind := l.recvCapture(recv, &v, &a, 0, 500)
		counts[kind]++
		if !seen && time.Since(lastReport) >= 5*time.Second {
			log.Printf("waiting for video: %d connection(s); %s", l.recvConns(recv), captureSummary(counts))
			clear(counts)
			lastReport = time.Now()
		}
		switch kind {
		case frameVideo:
			lastVideo = time.Now()
			if msg := rate.frame(lastVideo, int(v.frN), int(v.frD)); msg != "" {
				log.Print(msg)
			}
			format, bpp, ok := videoFormat(v.fourCC)
			if ok && v.xres > 0 && v.yres > 0 && v.data != nil {
				w, h := int(v.xres), int(v.yres)
				stride := int(v.stride)
				if stride <= 0 {
					stride = w * bpp
				}
				src := unsafe.Slice(v.data, stride*h)
				buf = packRows(buf, src, w*bpp, stride, h)
				args := videoArgs(format, w, h, int(v.frN), int(v.frD))
				if video.key != fmt.Sprint(args) || lost || !seen {
					log.Printf("video %dx%d %d/%d", w, h, v.frN, v.frD)
					lost, seen = false, true
					card.close()
				}
				video.write(args, buf)
			}
			l.recvFreeV(recv, &v)
		case frameAudio:
			if audio && a.fourCC == fourccFLTP && a.data != nil && a.channels > 0 && a.samples > 0 {
				ch, n := int(a.channels), int(a.samples)
				stride := int(a.stride)
				if stride <= 0 {
					stride = n * 4
				}
				src := unsafe.Slice(a.data, stride*ch)
				sound.write(audioArgs(int(a.sampleRate), ch), interleave(src, ch, n, stride))
			}
			l.recvFreeA(recv, &a)
		case frameError:
			return fmt.Errorf("lost the connection to %q", source)
		}
		if !lost && time.Since(lastVideo) > noVideoAfter {
			log.Printf("no video")
			lost = true
			// Drop the frozen last frame and its sound; show the card.
			video.close()
			sound.close()
			if err := card.run(cardArgs(source)); err != nil {
				log.Printf("no-signal card: %v", err)
			}
		}
	}
	return nil
}

// rateMeter counts video frames received over 10-second windows.
type rateMeter struct {
	start time.Time
	n     int
}

// frame counts one frame at now. At the end of each window it returns a
// line saying the rate when it is under 90% of the declared frN/frD,
// otherwise "" (a healthy source logs nothing).
func (r *rateMeter) frame(now time.Time, frN, frD int) string {
	r.n++
	d := now.Sub(r.start)
	if d < 10*time.Second {
		return ""
	}
	got := float64(r.n) / d.Seconds()
	r.start, r.n = now, 0
	if frN <= 0 || frD <= 0 {
		return ""
	}
	want := float64(frN) / float64(frD)
	if got >= .9*want {
		return ""
	}
	return fmt.Sprintf("receiving %.1f frames a second of %.1f", got, want)
}

// findSender returns "ip:port" of the NDI sender called source, or "".
func findSender(ctx context.Context, source string) string {
	for try := 0; try < 2; try++ {
		found, err := mdns.Browse(ctx, "_ndi._tcp", 1500*time.Millisecond)
		if err != nil {
			log.Printf("mDNS: %v", err)
			return ""
		}
		for _, in := range found {
			if strings.EqualFold(strings.TrimSpace(in.Name), source) && in.Addr != "" && in.Port > 0 {
				return net.JoinHostPort(in.Addr, strconv.Itoa(in.Port))
			}
		}
	}
	return ""
}

// captureSummary describes what recv_capture returned, e.g.
// "nothing 10, status change 1".
func captureSummary(c map[int32]int) string {
	names := map[int32]string{frameNone: "nothing", frameVideo: "video", frameAudio: "audio",
		3: "metadata", frameError: "error", frameStatusChng: "status change", 101: "source change"}
	var keys []int32
	for k := range c {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	var parts []string
	for _, k := range keys {
		n := names[k]
		if n == "" {
			n = fmt.Sprintf("type %d", k)
		}
		parts = append(parts, fmt.Sprintf("%s %d", n, c[k]))
	}
	return strings.Join(parts, ", ")
}

// packRows copies h rows of rowBytes from src (rows stride bytes apart)
// into one tightly packed frame, reusing buf.
func packRows(buf, src []byte, rowBytes, stride, h int) []byte {
	if stride == rowBytes {
		return append(buf[:0], src[:rowBytes*h]...)
	}
	buf = buf[:0]
	for y := 0; y < h; y++ {
		buf = append(buf, src[y*stride:y*stride+rowBytes]...)
	}
	return buf
}

// interleave turns NDI's planar 32-bit float audio (one plane per
// channel, stride bytes apart) into interleaved samples.
func interleave(src []byte, ch, n, stride int) []byte {
	out := make([]byte, ch*n*4)
	for i := 0; i < n; i++ {
		for c := 0; c < ch; c++ {
			copy(out[(i*ch+c)*4:], src[c*stride+i*4:c*stride+i*4+4])
		}
	}
	return out
}

// videoArgs is the gst-launch pipeline for raw frames on stdin. The leaky
// queue drops frames rather than letting a slow screen back up the
// network receiver.
func videoArgs(format string, w, h, frN, frD int) []string {
	if frN <= 0 || frD <= 0 {
		frN, frD = 30, 1
	}
	return append([]string{"-q",
		"fdsrc", "fd=0", "!",
		"rawvideoparse", "format=" + lowerFormat(format), fmt.Sprintf("width=%d", w), fmt.Sprintf("height=%d", h), fmt.Sprintf("framerate=%d/%d", frN, frD), "!",
		"queue", "max-size-buffers=2", "leaky=downstream", "!",
		"videoconvert", "!",
	}, sinkArgs(videoSink)...)
}

// cardArgs draws the "No signal" card: the source's name on the design
// system's dark ground. A pipeline of its own, so it needs no frames fed.
func cardArgs(source string) []string {
	text := func(s, font, colour string, ypos string) []string {
		return []string{"textoverlay", "text=" + gstQuote(s), "font-desc=" + gstQuote(font),
			"color=" + colour, "halignment=center", "valignment=position", "xpos=0.5", "ypos=" + ypos,
			"shaded-background=false", "draw-shadow=false", "draw-outline=false", "!"}
	}
	host, name := splitSource(source)
	args := []string{"-q",
		"videotestsrc", "pattern=solid-color", "foreground-color=0xff1d1c18", "is-live=true", "!",
		"video/x-raw,width=1920,height=1080,framerate=2/1", "!",
	}
	args = append(args, text("No signal", "Noto Sans Bold 72", "0xffece8dc", "0.42")...)
	args = append(args, text(name, "Noto Sans 40", "0xffb8b3a6", "0.53")...)
	if host != "" {
		args = append(args, text(host, "Noto Sans 30", "0xff8a857a", "0.60")...)
	}
	return append(append(args, "videoconvert", "!"), sinkArgs(videoSink)...)
}

// splitSource splits "HOST (Name)" into its computer and source name.
func splitSource(s string) (host, name string) {
	if i := strings.LastIndex(s, " ("); i > 0 && strings.HasSuffix(s, ")") {
		return s[:i], s[i+2 : len(s)-1]
	}
	return "", s
}

// gstQuote quotes a property value for gst-launch, which joins its
// arguments and parses them again.
func gstQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// sinkArgs is the video sink element. sway makes every window full screen.
func sinkArgs(sink string) []string {
	if sink == "glimagesink" {
		return []string{"glimagesink", "sync=false"}
	}
	// No fullscreen=true: sway makes the window full screen itself, and
	// asking waylandsink to fails the pipeline at the first frame ("Window
	// has no size set").
	return []string{"waylandsink", "sync=false"}
}

func audioArgs(rate, ch int) []string {
	return []string{"-q",
		"fdsrc", "fd=0", "!",
		"rawaudioparse", "format=pcm", "pcm-format=f32le", fmt.Sprintf("sample-rate=%d", rate), fmt.Sprintf("num-channels=%d", ch), "interleaved=true", "!",
		"queue", "max-size-time=200000000", "leaky=downstream", "!",
		"audioconvert", "!", "audioresample", "!",
		"autoaudiosink", "sync=false",
	}
}

// lowerFormat gives rawvideoparse's enum nick for a GStreamer format.
func lowerFormat(f string) string {
	switch f {
	case "UYVY":
		return "uyvy"
	case "BGRA":
		return "bgra"
	case "BGRx":
		return "bgrx"
	case "RGBA":
		return "rgba"
	case "RGBx":
		return "rgbx"
	}
	return f
}
