package capture

import (
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// Some cameras stamp their pictures badly: the pictures leave the camera
// evenly, but their timestamps run too fast for a second and then jump
// (TP-Link Tapo: 40 ms steps at 15 pictures a second, then +0.4 s). A player
// that believes them shows a burst and then a frozen picture, about once a
// second, and recordings play the same way.
//
// A retimer watches a relay's video timestamps next to the moments the
// pictures really arrive. When the two disagree and it is the timestamps
// that are uneven, it starts handing out even ones: the camera's own clock
// on average (so sound stays in step), without the jumps. A camera that
// stamps its pictures properly is never touched.

const (
	tsClock     = 90000          // MPEG-TS timestamps are in 1/90000 s
	tsWrap      = int64(1) << 33 // and 33 bits long
	retimeWin   = 60             // pictures looked at to decide
	retimeFirst = 45             // decide from this many on
	retimeGain  = 0.02           // how fast the even clock follows the camera's
)

// retimeMode is STREAM_RETIME: "off" never changes timestamps, "on" always
// evens them out, anything else decides per camera.
var retimeMode = sync.OnceValue(func() string { return strings.ToLower(strings.TrimSpace(os.Getenv("STREAM_RETIME"))) })

// retimed remembers the cameras found to stamp badly (address → picture
// interval in ticks), so a later relay for one starts even at once.
var retimed sync.Map

// Retimed is whether the camera at this address has its timestamps evened out.
func Retimed(url string) bool {
	_, ok := retimed.Load(url)
	return ok
}

type stampObs struct {
	ts int64 // the camera's decode timestamp, unwrapped
	at time.Time
}

type retimer struct {
	url  string
	on   bool
	have bool
	raw  int64      // the last raw decode timestamp (33 bits)
	in   int64      // the same, unwrapped
	out  float64    // the last even timestamp handed out, on in's scale
	step float64    // the average interval between packets, ticks
	n    int        // intervals averaged so far
	win  []stampObs // while deciding
}

func newRetimer(url string) *retimer {
	t := &retimer{url: url}
	switch retimeMode() {
	case "off":
	case "on":
		t.on = true
	default:
		if v, ok := retimed.Load(url); ok {
			t.on, t.step, t.n = true, v.(float64), 100
		}
	}
	return t
}

// pesStamps finds the timestamps in a TS packet that starts a PES packet:
// where the PTS and DTS fields are (dts < 0: none) and their values.
func pesStamps(p []byte) (ptsAt, dtsAt int, pts, dts int64, ok bool) {
	o := payload(p)
	if o < 0 || o+14 > tsSize || p[o] != 0 || p[o+1] != 0 || p[o+2] != 1 {
		return 0, -1, 0, 0, false
	}
	flags := p[o+7] >> 6
	if flags&2 == 0 {
		return 0, -1, 0, 0, false
	}
	ptsAt, dtsAt = o+9, -1
	pts = readStamp(p[ptsAt:])
	dts = pts
	if flags == 3 && o+19 <= tsSize {
		dtsAt = o + 14
		dts = readStamp(p[dtsAt:])
	}
	return ptsAt, dtsAt, pts, dts, true
}

func readStamp(b []byte) int64 {
	return int64(b[0]>>1&7)<<30 | int64(b[1])<<22 | int64(b[2]>>1)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
}

// writeStamp puts v in place, keeping the field's marker bits.
func writeStamp(b []byte, v int64) {
	v &= tsWrap - 1
	b[0] = b[0]&0xf1 | byte(v>>30&7)<<1
	b[1] = byte(v >> 22)
	b[2] = b[2]&1 | byte(v>>15&0x7f)<<1
	b[3] = byte(v >> 7)
	b[4] = b[4]&1 | byte(v&0x7f)<<1
}

// stamp looks at a video packet that starts a picture and, when this camera
// is being evened out, rewrites its timestamps in place.
func (t *retimer) stamp(p []byte, now time.Time) {
	if retimeMode() == "off" {
		return
	}
	ptsAt, dtsAt, pts, dts, ok := pesStamps(p)
	if !ok {
		return
	}
	if !t.have {
		t.have, t.raw = true, dts
		if !t.on {
			t.observe(now)
		}
		return
	}
	d := (dts - t.raw) & (tsWrap - 1)
	if d >= tsWrap/2 {
		d -= tsWrap
	}
	t.raw = dts
	t.in += d
	// the average interval (the jumps average out): a plain average of the
	// first ones, a slow one after
	if t.step <= 0 {
		t.step = float64(max(d, 1))
	} else if fd := float64(d); fd > -20*t.step && fd < 20*t.step {
		t.n++
		t.step = max(1, t.step+(fd-t.step)*max(0.01, 1/float64(t.n+1)))
	}
	if !t.on {
		t.observe(now)
		if !t.on {
			return
		}
		t.out = float64(t.in - d) // the even clock starts where the camera's is
	}
	next := t.out + t.step
	next += (float64(t.in) - next) * retimeGain
	if next < t.out+t.step/4 {
		next = t.out + t.step/4 // never backwards, never bunched up
	}
	if diff := float64(t.in) - next; diff > tsClock || diff < -tsClock {
		next = max(float64(t.in), t.out+1) // the camera really skipped (or stopped for) a second: follow it
	}
	t.out = next
	shift := int64(next) - t.in
	writeStamp(p[ptsAt:], pts+shift)
	if dtsAt >= 0 {
		writeStamp(p[dtsAt:], dts+shift)
	}
}

// observe decides, from the last pictures, whether this camera stamps badly.
func (t *retimer) observe(now time.Time) {
	t.win = append(t.win, stampObs{t.in, now})
	if len(t.win) > retimeWin {
		t.win = t.win[len(t.win)-retimeWin:]
	}
	n := len(t.win)
	if n < retimeFirst || n%5 != 0 && n != retimeWin {
		return
	}
	steps := make([]int64, 0, n-1)
	off := make([]float64, 0, n)
	for i, o := range t.win {
		if i > 0 {
			s := o.ts - t.win[i-1].ts
			if s < 0 {
				return // pictures out of order (B-frames): leave them alone
			}
			steps = append(steps, s)
		}
		off = append(off, float64(o.ts-t.win[0].ts)/tsClock-o.at.Sub(t.win[0].at).Seconds())
	}
	slices.Sort(off)
	spread := off[len(off)*19/20] - off[len(off)/20]
	sorted := slices.Clone(steps)
	slices.Sort(sorted)
	median := sorted[len(sorted)/2]
	jumps := 0
	for _, s := range steps {
		if median > 0 && s > 3*median {
			jumps++
		}
	}
	// the timestamps and the arrivals disagree by a fifth of a second or
	// more, and the timestamps themselves jump again and again
	if spread < 0.2 || jumps < 2 {
		return
	}
	t.on = true
	t.step, t.n = float64(t.win[n-1].ts-t.win[0].ts)/float64(n-1), 100
	t.win = nil
	retimed.Store(t.url, t.step)
}

// A soundTimer evens out the sound of a camera whose video is being evened
// out: such a camera stamps its sound the same way (0.3 s back, 0.4 s on,
// again and again), and a recording whose sound jumps like that has its
// pictures pulled along. The relay's sound is always AAC (see relayArgs),
// several pieces to a packet, so each packet's timestamp is the one before
// plus the sound that one held, following the camera's clock on average.
type soundTimer struct {
	video *retimer
	on    bool
	have  bool
	raw   int64   // the last raw timestamp (33 bits)
	in    int64   // the same, unwrapped
	out   float64 // the last even timestamp handed out, on in's scale
	held  []byte  // the sound in the packet being read
}

// packet takes every TS packet of the sound's PID, in order.
func (s *soundTimer) packet(p []byte, pusi bool) {
	if retimeMode() == "off" {
		return
	}
	o := payload(p)
	if o < 0 {
		return
	}
	if !pusi {
		if len(s.held) < 1<<16 {
			s.held = append(s.held, p[o:]...)
		}
		return
	}
	length := adtsTicks(s.held) // how long the packet before this one plays
	s.held = s.held[:0]
	ptsAt, dtsAt, pts, dts, ok := pesStamps(p)
	if !ok {
		s.have = false
		return
	}
	if body := o + 9 + int(p[o+8]); body < tsSize {
		s.held = append(s.held, p[body:]...)
	}
	if !s.have {
		s.have, s.raw, s.in, s.out = true, dts, 0, 0
		s.on = s.video.on
		return
	}
	d := (dts - s.raw) & (tsWrap - 1)
	if d >= tsWrap/2 {
		d -= tsWrap
	}
	s.raw = dts
	s.in += d
	if !s.on {
		if s.on = s.video.on; !s.on {
			return
		}
		s.out = float64(s.in - d) // the even clock starts where the camera's is
	}
	if length <= 0 {
		length = max(d, 1) // sound that could not be read: the camera's own step
	}
	next := s.out + float64(length)
	next += (float64(s.in) - next) * retimeGain
	if diff := float64(s.in) - next; diff > tsClock || diff < -tsClock {
		next = float64(s.in) // the camera really skipped (or stopped for) a second: follow it
	}
	next = max(next, s.out+1)
	s.out = next
	shift := int64(next) - s.in
	writeStamp(p[ptsAt:], pts+shift)
	if dtsAt >= 0 {
		writeStamp(p[dtsAt:], dts+shift)
	}
}

var adtsRates = [...]int64{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

// adtsTicks is how long the AAC (ADTS) frames in b play, in 1/90000 s; 0
// when b is not whole ADTS frames.
func adtsTicks(b []byte) int64 {
	var ticks int64
	for len(b) > 0 {
		if len(b) < 7 || b[0] != 0xff || b[1]&0xf6 != 0xf0 {
			return 0
		}
		rate := int(b[2] >> 2 & 0xf)
		size := int(b[3]&3)<<11 | int(b[4])<<3 | int(b[5])>>5
		if rate >= len(adtsRates) || size < 7 || size > len(b) {
			return 0
		}
		ticks += int64(b[6]&3+1) * 1024 * tsClock / adtsRates[rate]
		b = b[size:]
	}
	return ticks
}
