package main

import (
	"encoding/binary"
	"math"
	"testing"
)

func tone(seconds float64, amp float64) []byte {
	n := int(seconds * sampleRate)
	out := make([]byte, n*2)
	for i := 0; i < n; i++ {
		v := int16(amp * math.Sin(2*math.Pi*440*float64(i)/sampleRate))
		binary.LittleEndian.PutUint16(out[i*2:], uint16(v))
	}
	return out
}

func silence(seconds float64) []byte { return make([]byte, int(seconds*sampleRate)*2) }

func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func TestSplitShortStaysWhole(t *testing.T) {
	pcm := tone(29, 8000)
	sp := splitPCM(pcm)
	if len(sp) != 1 || sp[0].end != len(pcm) {
		t.Fatalf("%v", sp)
	}
}

func TestSplitCutsInsidePause(t *testing.T) {
	pcm := cat(tone(24, 8000), silence(0.6), tone(28, 8000))
	sp := splitPCM(pcm)
	if len(sp) != 2 {
		t.Fatalf("chunks %v", sp)
	}
	cut := sp[0].end / 2
	if cut < 24*sampleRate || cut > int(24.6*sampleRate) {
		t.Fatalf("cut at sample %d, not inside the pause", cut)
	}
	if sp[0].end != sp[1].start || sp[1].end != len(pcm) {
		t.Fatalf("spans not contiguous: %v", sp)
	}
}

func TestSplitNeverExceedsWindow(t *testing.T) {
	pcm := tone(100, 8000)
	sp := splitPCM(pcm)
	if len(sp) < 4 {
		t.Fatalf("chunks %v", sp)
	}
	prev := 0
	for _, s := range sp {
		if s.start != prev || (s.end-s.start)/2 > 30*sampleRate {
			t.Fatalf("bad span %v", s)
		}
		prev = s.end
	}
	if prev != len(pcm) {
		t.Fatal("audio lost")
	}
}

func TestSplitPrefersLatestPause(t *testing.T) {
	pcm := cat(tone(17, 8000), silence(0.5), tone(10, 8000), silence(0.5), tone(20, 8000))
	sp := splitPCM(pcm)
	cut := float64(sp[0].end/2) / sampleRate
	if cut < 27.4 || cut > 28.1 {
		t.Fatalf("cut at %.2fs, want the later pause", cut)
	}
}
