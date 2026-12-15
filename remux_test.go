package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRemuxRecorded replays remux on per-track files kept by a real bench run (REC_KEEP_TRACKS=1).
// REMUX_FIXTURE = path of that run's recorder.log; skipped when unset.
func TestRemuxRecorded(t *testing.T) {
	logPath := os.Getenv("REMUX_FIXTURE")
	if logPath == "" {
		t.Skip("REMUX_FIXTURE not set")
	}
	f, err := os.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	n := 0
	for sc.Scan() {
		var ev struct {
			Meta struct {
				Tracks []struct {
					Identity string `json:"identity"`
					OffsetMs int64  `json:"offset_ms"`
					Packets  int64  `json:"packets"`
					Path     string `json:"path"`
				} `json:"tracks"`
			} `json:"meta"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil || len(ev.Meta.Tracks) == 0 {
			continue
		}
		var tracks []*trackFile
		for _, tr := range ev.Meta.Tracks {
			tracks = append(tracks, &trackFile{identity: tr.Identity, offsetMs: tr.OffsetMs, packets: tr.Packets, path: tr.Path,
				right: strings.HasPrefix(tr.Identity, "agent")})
		}
		out := filepath.Join(t.TempDir(), "out.ogg")
		if _, _, err := remux(tracks, out); err != nil {
			t.Errorf("remux %s: %v", ev.Meta.Tracks[0].Path, err)
		}
		n++
	}
	if n == 0 {
		t.Fatal("no recordings in fixture")
	}
}
