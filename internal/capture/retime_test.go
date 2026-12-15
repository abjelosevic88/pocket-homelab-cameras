package capture

import (
	"math"
	"testing"
	"time"
)

// pesPacket is a video TS packet that starts a picture with these timestamps
// (dts < 0: a PTS only, as ffmpeg writes when both are the same).
func pesPacket(pts, dts int64) []byte {
	put := func(b []byte, prefix byte, v int64) {
		v &= tsWrap - 1
		b[0] = prefix<<4 | byte(v>>30&7)<<1 | 1
		b[1] = byte(v >> 22)
		b[2] = byte(v>>15&0x7f)<<1 | 1
		b[3] = byte(v >> 7)
		b[4] = byte(v&0x7f)<<1 | 1
	}
	pes := []byte{0, 0, 1, 0xe0, 0, 0, 0x80, 0x80, 5, 0, 0, 0, 0, 0}
	if dts >= 0 {
		pes[7], pes[8] = 0xc0, 10
		pes = append(pes, 0, 0, 0, 0, 0)
		put(pes[9:], 3, pts)
		put(pes[14:], 1, dts)
	} else {
		put(pes[9:], 2, pts)
	}
	return tsPacket(0x100, true, false, append(pes, 0xaa, 0xbb))
}

func TestStampFields(t *testing.T) {
	for _, v := range []int64{0, 1, 126000, 1<<33 - 1, 0x155555555, 0xaaaaaaaa} {
		p := pesPacket(v, -1)
		_, dtsAt, pts, dts, ok := pesStamps(p)
		if !ok || pts != v || dts != v || dtsAt != -1 {
			t.Fatalf("pts only %d: got %d %d %v", v, pts, dts, ok)
		}
		p = pesPacket(v, (v+9000)&(tsWrap-1))
		ptsAt, dtsAt, pts, dts, ok := pesStamps(p)
		if !ok || pts != v || dts != (v+9000)&(tsWrap-1) || dtsAt < 0 {
			t.Fatalf("pts+dts %d: got %d %d %v", v, pts, dts, ok)
		}
		before := append([]byte{}, p...)
		writeStamp(p[ptsAt:], pts)
		writeStamp(p[dtsAt:], dts)
		if string(before) != string(p) {
			t.Fatalf("writing %d back changed the packet", v)
		}
	}
	if _, _, _, _, ok := pesStamps(tsPacket(0x100, true, false, []byte{1, 2, 3})); ok {
		t.Fatal("not a PES start")
	}
}

// tapo is the pattern a TP-Link Tapo sends: a picture every 1/15 s, stamped
// 40 ms apart, with a jump once a second to catch up.
func tapo(i int) int64 {
	sec, k := i/15, i%15
	return int64(sec)*tsClock + int64(k)*3600
}

func feedStamps(t *retimer, n int, start int64, stampOf func(int) int64, arrive func(int) time.Duration) (out []int64) {
	t0 := time.Unix(1_800_000_000, 0)
	for i := 0; i < n; i++ {
		p := pesPacket((start+stampOf(i))&(tsWrap-1), -1)
		t.stamp(p, t0.Add(arrive(i)))
		_, _, pts, _, _ := pesStamps(p)
		out = append(out, pts)
	}
	return out
}

func even15(i int) time.Duration { return time.Duration(i) * time.Second / 15 }

func TestRetimeBadCamera(t *testing.T) {
	retimed.Delete("tapo")
	rt := newRetimer("tapo")
	start := tsWrap - 20*tsClock // the 33-bit wrap comes 20 s in
	out := feedStamps(rt, 15*60, start, tapo, even15)
	if !rt.on || !Retimed("tapo") {
		t.Fatal("a camera with jumping timestamps was not noticed")
	}
	// after it settles: every step close to 1/15 s, and still on the camera's clock
	worst, last := 0.0, int64(0)
	for i := 15 * 20; i < len(out); i++ {
		d := (out[i] - out[i-1]) & (tsWrap - 1)
		worst = math.Max(worst, math.Abs(float64(d)-6000))
		last = out[i]
	}
	if worst > 1100 { // 12 ms
		t.Fatalf("steps still uneven: worst %.0f ticks from 6000", worst)
	}
	want := (start + tapo(15*60-1)) & (tsWrap - 1)
	if diff := (last - want) & (tsWrap - 1); diff > tsClock/2 && diff < tsWrap-tsClock/2 {
		t.Fatalf("drifted off the camera's clock: %d vs %d", last, want)
	}
	// a second relay for the same camera is even from its first pictures
	rt2 := newRetimer("tapo")
	if !rt2.on {
		t.Fatal("the camera was not remembered")
	}
	out = feedStamps(rt2, 15*10, 126000, tapo, even15)
	for i := 30; i < len(out); i++ {
		if d := out[i] - out[i-1]; d < 4500 || d > 7500 {
			t.Fatalf("remembered camera: step %d at %d", d, i)
		}
	}
	retimed.Delete("tapo")
}

func TestRetimeLeavesGoodCamerasAlone(t *testing.T) {
	good := func(i int) int64 { return int64(i) * 6000 }
	bursty := func(i int) time.Duration { return time.Duration(i/8*8) * time.Second / 15 } // the network delivers eight at a time
	gaps := func(i int) int64 { return int64(i)*6000 + int64(i/100)*tsClock*3 }            // the camera stops for 3 s now and then
	for name, c := range map[string]struct {
		stamp  func(int) int64
		arrive func(int) time.Duration
	}{
		"even":             {good, even15},
		"bursty network":   {good, bursty},
		"a pause at times": {gaps, func(i int) time.Duration { return even15(i) + time.Duration(i/100)*3*time.Second }},
	} {
		rt := newRetimer(name)
		out := feedStamps(rt, 600, 126000, c.stamp, c.arrive)
		if rt.on {
			t.Fatalf("%s: a good camera was retimed", name)
		}
		for i, v := range out {
			if v != 126000+c.stamp(i) {
				t.Fatalf("%s: timestamp %d changed", name, i)
			}
		}
	}
	// pictures out of order (B-frames) are never touched
	rt := newRetimer("b-frames")
	t0 := time.Unix(1_800_000_000, 0)
	for i := 0; i < 300; i++ {
		dts := int64(126000 + tapo(i))
		pts := dts + []int64{12000, 0, 6000}[i%3]
		p := pesPacket(pts, dts)
		before := string(p)
		rt.stamp(p, t0.Add(even15(i)))
		if !rt.on && string(p) != before {
			t.Fatal("changed before deciding")
		}
		if rt.on {
			_, _, p2, d2, _ := pesStamps(p)
			if p2-d2 != pts-dts {
				t.Fatalf("picture order offset changed: %d vs %d", p2-d2, pts-dts)
			}
		}
	}
}

// adts is n AAC frames at 8 kHz (128 ms each), 40 bytes long.
func adts(n int) []byte {
	var b []byte
	for ; n > 0; n-- {
		f := make([]byte, 40)
		f[0], f[1], f[2], f[3], f[4], f[5], f[6] = 0xff, 0xf1, 0x40|11<<2, 0x40, 40>>3, 40&7<<5|0x1f, 0xfc
		b = append(b, f...)
	}
	return b
}

func TestADTS(t *testing.T) {
	if got := adtsTicks(adts(3)); got != 3*11520 {
		t.Fatalf("3 frames at 8 kHz = %d ticks", got)
	}
	if adtsTicks(adts(2)[:70]) != 0 || adtsTicks([]byte{1, 2, 3, 4, 5, 6, 7, 8}) != 0 || adtsTicks(nil) != 0 {
		t.Fatal("broken sound must not be measured")
	}
}

// The camera's sound jumps back and forth the same way; it is evened out
// when the video is, and not before: each packet is stamped where the sound
// before it ends.
func TestRetimeSoundFollowsVideo(t *testing.T) {
	retimed.Delete("tapo-sound")
	video := newRetimer("tapo-sound")
	sound := &soundTimer{video: video}
	t0 := time.Unix(1_800_000_000, 0)
	jumps := []int64{0, 0, 9000, 9000, -20000, -20000, 0, 12000, 12000, 0}
	type pkt struct{ raw, got, frames int64 }
	var pkts []pkt
	frames := int64(0) // AAC frames sent so far
	for i, a := 0, 0; i < 15*120; i++ {
		at := t0.Add(even15(i))
		video.stamp(pesPacket(126000+tapo(i), -1), at)
		if i%6 != 0 {
			continue
		}
		// a sound packet every 0.4 s holding 2, 3 or 4 frames, over two TS packets
		// with exactly that sound in them
		n := int64(2 + a%3)
		raw := 126000 + frames*11520 + jumps[a%len(jumps)]
		body := adts(int(n))
		p1 := pesPacketWith(raw, body[:60])
		p2 := tsPayload(0x101, body[60:])
		wasOn := video.on
		sound.packet(p1, true)
		sound.packet(p2, false)
		_, _, got, _, _ := pesStamps(p1)
		if !wasOn && !video.on && got != raw {
			t.Fatal("sound changed before the video was found to be badly stamped")
		}
		pkts = append(pkts, pkt{raw, got, n})
		frames += n
		a++
	}
	if !sound.on {
		t.Fatal("sound did not follow the video")
	}
	for i := len(pkts) / 2; i < len(pkts); i++ {
		want := pkts[i-1].frames * 11520
		if d := pkts[i].got - pkts[i-1].got; d < want-1000 || d > want+1000 {
			t.Fatalf("sound packet %d comes %d after the one before, which held %d", i, d, want)
		}
	}
	last := pkts[len(pkts)-1]
	if diff := last.got - last.raw; diff > tsClock/2 || diff < -tsClock/2 {
		t.Fatalf("sound drifted off the camera's clock by %d", diff)
	}
	retimed.Delete("tapo-sound")
}

// pesPacketWith is a TS packet starting a PES packet (PTS only) whose
// payload is exactly body, padded in front as a real one is.
func pesPacketWith(pts int64, body []byte) []byte {
	v := pts & (tsWrap - 1)
	pes := []byte{0, 0, 1, 0xc0, 0, 0, 0x80, 0x80, 5,
		2<<4 | byte(v>>30&7)<<1 | 1, byte(v >> 22), byte(v>>15&0x7f)<<1 | 1, byte(v >> 7), byte(v&0x7f)<<1 | 1}
	return tsPayload(0x101, append(pes, body...), true)
}

// tsPayload is a TS packet whose payload is exactly b (stuffing in an
// adaptation field in front of it).
func tsPayload(pid int, b []byte, pusi ...bool) []byte {
	b1 := byte(pid>>8) & 0x1f
	if len(pusi) > 0 && pusi[0] {
		b1 |= 0x40
	}
	p := []byte{0x47, b1, byte(pid), 0x30}
	stuff := tsSize - 4 - 1 - len(b)
	p = append(p, byte(stuff))
	if stuff > 0 {
		p = append(p, 0)
		for i := 1; i < stuff; i++ {
			p = append(p, 0xff)
		}
	}
	return append(p, b...)
}
