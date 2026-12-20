package main

import "time"

const (
	sampleRate   = 16000
	frameSamples = sampleRate / 50
	targetChunk  = 30 * time.Second
	minChunk     = 15 * time.Second
	minPause     = 200 * time.Millisecond
)

type span struct{ start, end int }

// energies returns the RMS of each 20 ms frame of s16le mono PCM.
func energies(pcm []byte) []float64 {
	n := len(pcm) / 2 / frameSamples
	out := make([]float64, n)
	for f := 0; f < n; f++ {
		var sum float64
		for i := 0; i < frameSamples; i++ {
			o := (f*frameSamples + i) * 2
			v := float64(int16(uint16(pcm[o]) | uint16(pcm[o+1])<<8))
			sum += v * v
		}
		out[f] = sum / frameSamples
	}
	return out
}

// splitPCM cuts s16le 16 kHz mono audio into chunks of at most 30 s, cutting
// inside the pause nearest the end of the window, or at the quietest frame
// when no pause exists.
func splitPCM(pcm []byte) []span {
	total := len(pcm) / 2
	maxS := int(targetChunk / time.Second * sampleRate)
	minS := int(minChunk / time.Second * sampleRate)
	if total <= maxS {
		return []span{{0, len(pcm)}}
	}
	en := energies(pcm)
	var peak float64
	for _, e := range en {
		if e > peak {
			peak = e
		}
	}
	quiet := peak * 0.001
	if quiet < 100 {
		quiet = 100
	}
	var out []span
	start := 0
	for total-start > maxS {
		lo := (start + minS) / frameSamples
		hi := (start + maxS) / frameSamples
		if hi > len(en) {
			hi = len(en)
		}
		cut := -1
		minFrames := int(minPause / (20 * time.Millisecond))
		for f := hi - 1; f >= lo; {
			if en[f] > quiet {
				f--
				continue
			}
			end := f
			for f >= lo && en[f] <= quiet {
				f--
			}
			if end-f >= minFrames {
				cut = (f + 1 + end) / 2
				break
			}
		}
		if cut < 0 {
			best := en[lo]
			cut = lo
			for f := lo; f < hi; f++ {
				if en[f] <= best {
					best, cut = en[f], f
				}
			}
		}
		cutS := cut * frameSamples
		if cutS <= start {
			cutS = start + maxS
		}
		out = append(out, span{start * 2, cutS * 2})
		start = cutS
	}
	out = append(out, span{start * 2, len(pcm)})
	return out
}
