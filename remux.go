package main

// remux.go: post-call "zero-transcode" merge for REC_MERGE_MODE=remux.
// Instead of decoding, mixing and re-encoding (ffmpeg, ~80% of the recorder's CPU), the original Opus packets of every
// track are placed on one 20 ms grid and written into ONE Ogg Opus file as an RFC 7845 multistream (channel mapping
// family 1): channel 0 (left) = caller side, channel 1 (right) = agent side (agents, then a human after a transfer,
// or REC_RIGHT_PREFIXES identities). Players downmix it to mono like any stereo file. Audio stays bit-exact.
// remux returns errFallback when the packets do not fit that model (packets other than single 20 ms frames, or two
// tracks speaking at the same time on one side); record() then uses the ffmpeg mix for that call.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"time"
)

var errFallback = errors.New("remux not possible")

const slotDur = 960 // one 20 ms Opus frame at 48 kHz

// readPackets returns the audio packets of an Ogg Opus file written by oggW (header packets skipped).
func readPackets(path string) ([][]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var pkts [][]byte
	var cur []byte
	for len(b) >= 27 && string(b[:4]) == "OggS" {
		nseg := int(b[26])
		if len(b) < 27+nseg {
			break // truncated last page (process killed mid-write): keep the complete pages
		}
		segs, body := b[27:27+nseg], b[27+nseg:]
		for _, l := range segs {
			if int(l) > len(body) {
				b = nil
				break
			}
			cur, body = append(cur, body[:l]...), body[l:]
			if l < 255 {
				pkts, cur = append(pkts, cur), nil
			}
		}
		b = body
	}
	if len(pkts) < 2 {
		return nil, fmt.Errorf("%s: no audio packets", path)
	}
	return pkts[2:], nil
}

// isSilence reports whether p carries no audio: one of the filler packets capture() writes into gaps, or a one-byte
// packet (TOC only, an empty DTX frame). Empty frames are replaced by the 20 ms filler because ffmpeg's native Opus
// decoder conceals them as lost packets inside a multistream file, which puts phantom audio on that channel.
func isSilence(p []byte) bool {
	if len(p) == 1 {
		return true
	}
	for _, s := range silence {
		if bytes.Equal(p, s.pkt) {
			return true
		}
	}
	return false
}

// slots places every real (non-filler) packet of the given tracks on the 20 ms grid of the call timeline.
func slots(tracks []*trackFile) (map[int][]byte, int, error) {
	m := map[int][]byte{}
	last := -1
	for _, t := range tracks {
		pkts, err := readPackets(t.path)
		if err != nil {
			return nil, 0, err
		}
		pos := t.offsetMs * 48 // samples since the recorder joined
		for _, p := range pkts {
			d := opusDur(p)
			if !isSilence(p) {
				if d != slotDur || p[0]&3 != 0 { // only single-frame 20 ms packets can be interleaved as-is
					return nil, 0, fmt.Errorf("%w: %s has a %d-sample packet (TOC %#x)", errFallback, t.identity, d, p[0])
				}
				s := int((pos + slotDur/2) / slotDur)
				if _, taken := m[s]; taken { // two tracks talking at once on one side: needs a real mix
					return nil, 0, fmt.Errorf("%w: overlapping audio at slot %d (%s)", errFallback, s, t.identity)
				}
				m[s] = p
				last = max(last, s)
			}
			pos += int64(d)
		}
	}
	return m, last + 1, nil
}

// selfDelimited converts a single-frame (code 0) Opus packet to the self-delimiting framing used for every stream
// but the last one inside a multistream packet (RFC 6716 appendix B).
func selfDelimited(p []byte) []byte {
	n := len(p) - 1
	out := []byte{p[0]}
	if n < 252 {
		out = append(out, byte(n))
	} else {
		out = append(out, byte(252+n&3), byte((n-252-n&3)/4))
	}
	return append(out, p[1:]...)
}

// maxChannels is the Ogg Opus channel-mapping-family-1 limit (RFC 7845 section 5.1.1.2).
const maxChannels = 8

// remux writes the call as one Ogg Opus file without decoding or mixing: one mono Opus stream per participant, packed as
// a multistream file with one channel each, so two people talking at once lose nothing. Channels are ordered caller side
// first, agent side last, so the usual call (caller, agent) is plain stereo (left caller, right agent) and a call with
// a human after a handoff (caller, human, agent) has the human in the centre channel of the 3-channel layout
// (players downmix it to both ears). A participant with two overlapping tracks, or more than maxChannels participants,
// needs the ffmpeg mix (errFallback).
func remux(tracks []*trackFile, out string) (int64, int64, error) {
	t0 := time.Now()
	var left, right [][]*trackFile
	byID := map[string]int{}
	for _, t := range tracks {
		if t.packets == 0 {
			continue
		}
		side := &left
		if t.right {
			side = &right
		}
		if i, ok := byID[t.identity]; ok { // a participant's side never changes, so i indexes the same side list
			(*side)[i] = append((*side)[i], t)
			continue
		}
		byID[t.identity] = len(*side)
		*side = append(*side, []*trackFile{t})
	}
	people := append(left, right...)
	if len(people) > maxChannels {
		return 0, 0, fmt.Errorf("%w: %d participants with audio, at most %d fit one file", errFallback, len(people), maxChannels)
	}
	var grid []map[int][]byte
	n := 0
	for _, s := range people {
		m, k, err := slots(s)
		if err != nil {
			return 0, 0, err
		}
		grid, n = append(grid, m), max(n, k)
	}
	if n == 0 {
		return 0, 0, fmt.Errorf("no audio")
	}
	head := append([]byte("OpusHead"), 1, byte(len(grid)), 0x38, 0x01) // version 1, channels, pre-skip 312
	head = binary.LittleEndian.AppendUint32(head, 48000)
	head = append(head, 0, 0) // output gain 0
	if len(grid) == 1 {
		head = append(head, 0) // mapping family 0: plain mono
	} else { // family 1: one mono stream per channel, channel i <- stream i
		head = append(head, 1, byte(len(grid)), 0)
		for i := range grid {
			head = append(head, byte(i))
		}
	}
	w, err := newOggHead(out, head)
	if err != nil {
		return 0, 0, err
	}
	fill := silence[0].pkt // 20 ms filler
	var gp uint64
	for s := 0; s < n; s++ {
		var pkt []byte
		for i, m := range grid {
			p, ok := m[s]
			if !ok {
				p = fill
			}
			if i < len(grid)-1 {
				p = selfDelimited(p)
			}
			pkt = append(pkt, p...)
		}
		gp += slotDur
		if err := w.add(pkt, gp+312); err != nil {
			w.close()
			return 0, 0, err
		}
	}
	if err := w.close(); err != nil {
		return 0, 0, err
	}
	ms := time.Since(t0).Milliseconds()
	return ms, ms, nil
}
