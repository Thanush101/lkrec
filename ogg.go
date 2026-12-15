package main

// ogg.go: minimal Ogg Opus writer (RFC 7845) and the Opus helpers the recorder needs. No codec library: packets
// are stored exactly as received.

import (
	"encoding/binary"
	"hash/crc32"
	"os"
	"time"
)

var oggCRC = func() *crc32.Table {
	var t crc32.Table
	for i := range t {
		r := uint32(i) << 24
		for j := 0; j < 8; j++ {
			if r&0x80000000 != 0 {
				r = (r << 1) ^ 0x04c11db7
			} else {
				r <<= 1
			}
		}
		t[i] = r
	}
	return &t
}()

func crcOgg(b []byte) uint32 {
	var c uint32
	for _, x := range b {
		c = (c << 8) ^ oggCRC[byte(c>>24)^x]
	}
	return c
}

// oggW buffers at most one page (50 packets, about 1 s of audio) before writing it, so a crash loses at most ~1 s
// and per-track memory stays a few KB.
type oggW struct {
	f      *os.File
	serial uint32
	seq    uint32
	segs   []byte
	body   []byte
	gp     uint64
	npk    int
	bytes  int64 // written to the file so far
}

func newOgg(path string, channels uint8) (*oggW, error) {
	head := append([]byte("OpusHead"), 1, channels, 0x38, 0x01) // version 1, channels, pre-skip 312
	head = binary.LittleEndian.AppendUint32(head, 48000)
	return newOggHead(path, append(head, 0, 0, 0)) // output gain 0, mapping family 0
}

// newOggHead creates a new file (never overwrites one, mode 0600) holding the OpusHead packet and empty OpusTags.
func newOggHead(path string, head []byte) (*oggW, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	w := &oggW{f: f, serial: uint32(time.Now().UnixNano())}
	w.packet(head, 0)
	if err := w.page(0x02); err != nil {
		f.Close()
		return nil, err
	}
	w.packet(append([]byte("OpusTags"), 0, 0, 0, 0, 0, 0, 0, 0), 0)
	if err := w.page(0); err != nil {
		f.Close()
		return nil, err
	}
	return w, nil
}

func (w *oggW) packet(p []byte, gp uint64) {
	n := len(p)
	for n >= 255 {
		w.segs = append(w.segs, 255)
		n -= 255
	}
	w.segs = append(w.segs, byte(n))
	w.body = append(w.body, p...)
	w.gp = gp
	w.npk++
}

func (w *oggW) page(flags byte) error {
	h := make([]byte, 27, 27+len(w.segs)+len(w.body))
	copy(h, "OggS")
	h[5] = flags
	binary.LittleEndian.PutUint64(h[6:], w.gp)
	binary.LittleEndian.PutUint32(h[14:], w.serial)
	binary.LittleEndian.PutUint32(h[18:], w.seq)
	h[26] = byte(len(w.segs))
	pg := append(append(h, w.segs...), w.body...)
	binary.LittleEndian.PutUint32(pg[22:], crcOgg(pg))
	w.seq++
	w.segs, w.body, w.npk = w.segs[:0], w.body[:0], 0
	n, err := w.f.Write(pg)
	w.bytes += int64(n)
	return err
}

func (w *oggW) add(p []byte, gp uint64) error {
	w.packet(p, gp)
	if w.npk >= 50 || len(w.segs) > 200 {
		return w.page(0)
	}
	return nil
}

func (w *oggW) close() error {
	err := w.page(0x04)
	if cerr := w.f.Close(); err == nil {
		err = cerr
	}
	return err
}

// opusDur returns the duration of one Opus packet in 48 kHz samples from its TOC byte (RFC 6716 section 3.1), 0 if malformed.
func opusDur(p []byte) uint32 {
	if len(p) == 0 {
		return 0
	}
	cfg := p[0] >> 3
	var fs uint32 // samples per frame
	switch {
	case cfg < 12: // SILK 10/20/40/60 ms
		fs = [4]uint32{480, 960, 1920, 2880}[cfg&3]
	case cfg < 16: // hybrid 10/20 ms
		fs = [2]uint32{480, 960}[cfg&1]
	default: // CELT 2.5/5/10/20 ms
		fs = [4]uint32{120, 240, 480, 960}[cfg&3]
	}
	switch p[0] & 3 {
	case 0:
		return fs
	case 1, 2:
		return 2 * fs
	}
	if len(p) < 2 {
		return 0
	}
	return uint32(p[1]&0x3f) * fs
}

// silence holds one CELT silence packet per frame size (20, 10, 5, 2.5 ms), largest first, so any gap that is a
// multiple of 2.5 ms (every Opus packet duration is) can be filled exactly.
var silence = []struct {
	dur uint32
	pkt []byte
}{{960, []byte{0xf8, 0xff, 0xfe}}, {480, []byte{0xf0, 0xff, 0xfe}}, {240, []byte{0xe8, 0xff, 0xfe}}, {120, []byte{0xe0, 0xff, 0xfe}}}
