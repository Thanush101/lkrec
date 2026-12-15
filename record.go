package main

// record.go: one recording = one hidden, subscribe-only participant in the room. Each audio track's Opus packets are
// written unchanged into its own Ogg file (capture); when the call ends the tracks are merged without transcoding
// (remux.go) into <output_dir>/<name>.ogg and optionally uploaded.
// Crash safety: <name>.tracks/ holds call.json and one <track>.ogg.json per track, so a restarted process can finalize
// what a crashed one left behind (recoverOrphans in main.go).

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/livekit/protocol/auth"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/webrtc/v4"
)

type trackFile struct {
	path     string
	identity string
	offsetMs int64 // first packet, relative to the recorder joining
	packets  int64
	filled   int64
	right    bool  // agent side of the stereo file
	err      error // first write error (disk full, ...); capture stops writing but keeps draining the track
	capped   bool  // limits.max_track_mb reached
}

type callMeta struct {
	Room     string `json:"room"`
	CallID   string `json:"call_id"`
	Key      string `json:"key"`
	T0UnixMs int64  `json:"t0_unix_ms"`
}

type trackMeta struct {
	Identity string `json:"identity"`
	OffsetMs int64  `json:"offset_ms"`
	Right    bool   `json:"right"`
}

func writeJSONFile(path string, v any) error {
	b, _ := json.Marshal(v)
	return os.WriteFile(path, b, 0o600)
}

// spurt holds the first packets of a talkspurt until its wall-clock position can be estimated robustly.
type spurt struct {
	rtpGap int64 // silence the RTP clock says precedes the talkspurt (samples)
	ts0    uint32
	minPos int64 // min over queued packets of (arrival - RTP offset inside the talkspurt): wall position of its start
	pkts   [][]byte
}

func capture(t *webrtc.TrackRemote, t0 time.Time, tf *trackFile, done chan struct{}) {
	defer close(done)
	var w *oggW
	var end, lastTS uint32 // RTP time where the accepted audio ends; RTP time of the last accepted packet
	var gp uint64          // samples written so far (Ogg granule position minus pre-skip)
	var first time.Time    // arrival of the first packet = sample 0 of this track
	var sp *spurt          // talkspurt start being anchored, nil while packets are written directly
	maxBytes, maxGap := int64(cfg.Limits.MaxTrackMB)<<20, int64(cfg.Limits.MaxGapS)*48000
	put := func(p []byte) {
		if tf.err != nil || tf.capped {
			return
		}
		if w.bytes >= maxBytes {
			tf.capped = true
			return
		}
		gp += uint64(opusDur(p))
		if err := w.add(p, gp+312); err != nil {
			tf.err = err
		}
	}
	// flush writes the queued talkspurt start after the silence that puts it on the wall clock. Some senders
	// (libwebrtc fed by a NativeAudioSource that stops pushing frames while the bot is silent) advance the RTP clock by
	// less than the real pause, so the fill is the larger of the RTP gap and the arrival-time gap. The arrival position
	// is the minimum over the first anchor_pkts packets, so one packet processed late (CPU contention, network
	// jitter) does not add silence. Inside a talkspurt RTP time is followed exactly, so speech is never stretched.
	flush := func() {
		if gap := max(sp.rtpGap, sp.minPos-int64(gp)); gap > 0 && gap <= maxGap {
			for _, s := range silence {
				for gap >= int64(s.dur) {
					put(s.pkt)
					gap -= int64(s.dur)
					tf.filled++
				}
			}
		}
		for _, p := range sp.pkts {
			put(p)
			tf.packets++
		}
		sp = nil
	}
	for {
		pkt, _, err := t.ReadRTP()
		if err != nil {
			break
		}
		dur := opusDur(pkt.Payload)
		if dur == 0 {
			continue
		}
		if w == nil {
			if tf.err != nil {
				continue // could not create the file: drain only
			}
			first = time.Now()
			tf.offsetMs = first.Sub(t0).Milliseconds()
			ch := uint8(1)
			if pkt.Payload[0]&0x04 != 0 {
				ch = 2
			}
			if tf.err = writeJSONFile(tf.path+".json", trackMeta{tf.identity, tf.offsetMs, tf.right}); tf.err == nil {
				w, tf.err = newOgg(tf.path, ch)
			}
			if tf.err != nil {
				log.Printf("track file %s: %v", tf.path, tf.err)
				continue
			}
			end, lastTS = pkt.Timestamp, pkt.Timestamp-dur
		}
		if int32(pkt.Timestamp-lastTS) <= 0 { // duplicate or reordered late packet: drop
			st.lateDropped.Add(1)
			continue
		}
		arr := int64(time.Since(first).Seconds() * 48000)
		if gap := int64(int32(pkt.Timestamp - end)); gap > 0 || pkt.Marker { // a new talkspurt starts
			if sp != nil {
				flush()
			}
			sp = &spurt{rtpGap: gap, ts0: pkt.Timestamp, minPos: arr}
		}
		if sp != nil {
			sp.minPos = min(sp.minPos, arr-int64(pkt.Timestamp-sp.ts0))
			sp.pkts = append(sp.pkts, append([]byte(nil), pkt.Payload...)) // bounded: flushed after anchor_pkts packets
			if len(sp.pkts) >= cfg.AnchorPkts {
				flush()
			}
		} else {
			put(pkt.Payload)
			tf.packets++
		}
		lastTS, end = pkt.Timestamp, pkt.Timestamp+dur
	}
	if sp != nil {
		flush()
	}
	if w != nil {
		if err := w.close(); err != nil && tf.err == nil {
			tf.err = err
		}
	}
	st.gapFill.Add(tf.filled)
}

type rec struct {
	stop chan struct{}
	once sync.Once
}

// token lets the recorder join one room hidden and subscribe-only (no publish, no data, recorder flag).
func token(room string) (string, error) {
	f := false
	return auth.NewAccessToken(cfg.APIKey, cfg.APISecret).SetIdentity(cfg.IdentityPrefix + room).
		SetValidFor(time.Duration(cfg.Limits.TokenTTLS) * time.Second).
		SetVideoGrant(&auth.VideoGrant{RoomJoin: true, Room: room, Hidden: true, Recorder: true, CanPublish: &f, CanPublishData: &f}).
		ToJWT()
}

// safeName keeps file names inside output_dir: anything but [A-Za-z0-9._-] becomes '_' and leading dots are
// removed, so a room or call_id can never contain a path separator or "..".
func safeName(s string) string {
	s = strings.Map(func(c rune) rune {
		if c == '-' || c == '_' || c == '.' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return c
		}
		return '_'
	}, s)
	if s = strings.TrimLeft(s, "."); s == "" {
		s = "_"
	}
	return s
}

// claim picks a name no earlier recording uses (name, name_2, name_3, ...) and creates its tracks dir atomically,
// so a repeated call_id or a restarted recording never overwrites a file.
func claim(name string) (string, string, error) {
	for i := 1; i <= 1000; i++ {
		n := name
		if i > 1 {
			n = fmt.Sprintf("%s_%d", name, i)
		}
		if _, err := os.Stat(filepath.Join(cfg.OutputDir, n+".ogg")); err == nil {
			continue
		}
		dir := filepath.Join(cfg.OutputDir, n+".tracks")
		err := os.Mkdir(dir, 0o700)
		if err == nil {
			return n, dir, nil
		}
		if !os.IsExist(err) {
			return "", "", err
		}
	}
	return "", "", errors.New("too many recordings with this name")
}

func record(room, callID, key string, r *rec) (map[string]any, error) {
	t0 := time.Now()
	base := callID
	if base == "" {
		base = room
	}
	name, dir, err := claim(safeName(base))
	if err != nil {
		return nil, err
	}
	if err := writeJSONFile(filepath.Join(dir, "call.json"), callMeta{room, callID, key, t0.UnixMilli()}); err != nil {
		return nil, err
	}
	var mu sync.Mutex
	var tracks []*trackFile
	var dones []chan struct{}
	disc := make(chan struct{}, 1)
	cb := &lksdk.RoomCallback{
		ParticipantCallback: lksdk.ParticipantCallback{
			OnTrackSubscribed: func(t *webrtc.TrackRemote, pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
				if t.Kind() != webrtc.RTPCodecTypeAudio {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if len(tracks) >= cfg.Limits.MaxTracksPerCall {
					log.Printf("room %s: track limit %d reached, ignoring %s", room, cfg.Limits.MaxTracksPerCall, pub.SID())
					return
				}
				tf := &trackFile{identity: rp.Identity(), right: isRight(rp), path: filepath.Join(dir, fmt.Sprintf("%02d_%s.ogg", len(tracks), safeName(pub.SID())))}
				d := make(chan struct{})
				tracks, dones = append(tracks, tf), append(dones, d)
				go capture(t, t0, tf, d)
			},
		},
		OnDisconnected: func() {
			select {
			case disc <- struct{}{}:
			default:
			}
		},
	}
	tok, err := token(room)
	if err != nil {
		return nil, err
	}
	lr, err := lksdk.ConnectToRoomWithToken(cfg.WsURL, tok, cb, lksdk.WithAutoSubscribe(true))
	if err != nil {
		os.RemoveAll(dir) // nothing recorded
		return nil, err
	}
	joinMs := time.Since(t0).Milliseconds()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	grace, startTimeout := time.Duration(cfg.EmptyGraceMs)*time.Millisecond, time.Duration(cfg.StartTimeoutMs)*time.Millisecond
	maxCall := time.Duration(cfg.Limits.MaxCallS) * time.Second
	var emptySince time.Time
	ever := false
	reason := ""
loop:
	for {
		select {
		case <-r.stop:
			reason = "api_stop"
			break loop
		case <-disc:
			reason = "room_closed"
			break loop
		case <-tick.C:
			if time.Since(t0) >= maxCall {
				reason = "max_call_s"
				break loop
			}
			n := 0
			for _, p := range lr.GetRemoteParticipants() {
				if k := p.Kind(); k != lksdk.ParticipantAgent && k != lksdk.ParticipantEgress {
					n++
				}
			}
			if n > 0 {
				ever, emptySince = true, time.Time{}
			} else if ever {
				if emptySince.IsZero() {
					emptySince = time.Now()
				} else if time.Since(emptySince) >= grace {
					reason = "room_empty"
					break loop
				}
			} else if time.Since(t0) >= startTimeout {
				reason = "start_timeout"
				break loop
			}
		}
	}
	callSec := time.Since(t0).Seconds()
	lr.Disconnect()
	mu.Lock()
	ds := append([]chan struct{}(nil), dones...)
	mu.Unlock()
	for _, d := range ds {
		select {
		case <-d:
		case <-time.After(3 * time.Second):
		}
	}
	mu.Lock()
	defer mu.Unlock()
	meta, err := finalize(name, dir, key, tracks)
	meta["room"], meta["call_id"], meta["reason"], meta["join_ms"], meta["call_s"] = room, callID, reason, joinMs, callSec
	for _, t := range tracks {
		if t.err != nil && err == nil {
			err = fmt.Errorf("track %s: %w", t.identity, t.err)
		}
	}
	return meta, err
}

// finalize merges the tracks of one call into <name>.ogg (remux; ffmpeg mix only as configured fallback; without
// ffmpeg an unmergeable call keeps its per-track files), removes the tracks dir and uploads when S3 is configured.
// A failed upload keeps the local file.
func finalize(name, dir, key string, tracks []*trackFile) (map[string]any, error) {
	meta := map[string]any{"name": name}
	var tl []map[string]any
	audio := 0
	for _, t := range tracks {
		tl = append(tl, map[string]any{"identity": t.identity, "offset_ms": t.offsetMs, "packets": t.packets, "gap_filled": t.filled, "capped": t.capped})
		if t.packets > 0 {
			audio++
		}
	}
	meta["tracks"] = tl
	if audio == 0 {
		os.RemoveAll(dir)
		meta["merge_mode"] = "none"
		return meta, errors.New("no audio")
	}
	out := filepath.Join(cfg.OutputDir, name+".ogg")
	mergeSem <- struct{}{}
	mode := cfg.Merge.Mode
	cpu, err := int64(0), errFallback
	if mode == "remux" {
		cpu, _, err = remux(tracks, out)
	}
	if errors.Is(err, errFallback) {
		meta["merge_fallback"] = err.Error()
		if mode, err = "mix", nil; cfg.Merge.FFmpeg == "" {
			mode = "tracks"
		} else {
			cpu, err = mix(tracks, out)
		}
	}
	<-mergeSem
	meta["merge_mode"], meta["merge_cpu_ms"] = mode, cpu
	st.mergeCPUms.Add(cpu)
	if err != nil || mode == "tracks" {
		os.Remove(out) // a partial merge output must not look like a finished recording
		meta["tracks_dir"] = dir
		return meta, err
	}
	meta["path"] = out
	if !cfg.Merge.KeepTracks {
		os.RemoveAll(dir)
	}
	if s3Enabled() {
		if key == "" {
			key = cfg.S3.Prefix + "/" + name + ".ogg"
		}
		if err := upload(key, out); err != nil {
			st.uploadFailed.Add(1)
			return meta, err
		}
		st.uploaded.Add(1)
		meta["s3"] = "s3://" + cfg.S3.Bucket + "/" + key
		if !cfg.S3.KeepLocal {
			os.Remove(out)
			delete(meta, "path")
		}
	}
	return meta, nil
}

// isRight reports whether a participant belongs on the agent (right) channel of a stereo recording.
func isRight(rp *lksdk.RemoteParticipant) bool {
	if rp.Kind() == lksdk.ParticipantAgent {
		return true
	}
	for _, p := range cfg.Merge.RightPrefixes {
		if strings.HasPrefix(rp.Identity(), p) {
			return true
		}
	}
	return false
}

// mix decodes every non-empty track, delays it by its join offset and mixes it with ffmpeg into one Ogg/Opus file:
// mono (all tracks summed) or, with merge.layout stereo, left = caller side and right = agent side.
func mix(tracks []*trackFile, out string) (int64, error) {
	args := []string{"-v", "error", "-n"}
	var f strings.Builder
	var left, right []string
	for _, t := range tracks {
		if t.packets == 0 {
			continue
		}
		n := len(left) + len(right)
		args = append(args, "-i", t.path)
		fmt.Fprintf(&f, "[%d:a]aresample=48000,adelay=%d:all=1[a%d];", n, t.offsetMs, n)
		if cfg.Merge.Layout == "stereo" && t.right {
			right = append(right, fmt.Sprintf("[a%d]", n))
		} else {
			left = append(left, fmt.Sprintf("[a%d]", n))
		}
	}
	amix := func(in []string, label string) {
		fmt.Fprintf(&f, "%samix=inputs=%d:normalize=0:duration=longest[%s]", strings.Join(in, ""), len(in), label)
	}
	ch := "1"
	if len(left) > 0 && len(right) > 0 {
		amix(left, "l")
		f.WriteString(";")
		amix(right, "r")
		f.WriteString(";[l][r]join=inputs=2:channel_layout=stereo[m]")
		ch = "2"
	} else {
		amix(append(left, right...), "m")
	}
	args = append(args, "-filter_complex", f.String(), "-map", "[m]", "-ac", ch, "-ar", cfg.Merge.Rate, "-c:a", "libopus",
		"-b:a", cfg.Merge.Bitrate, "-application", "voip", out)
	cmd := exec.Command(cfg.Merge.FFmpeg, args...)
	b, err := cmd.CombinedOutput()
	var cpu int64
	if cmd.ProcessState != nil {
		cpu = (cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()).Milliseconds()
	}
	if err != nil {
		return cpu, fmt.Errorf("ffmpeg: %v %s", err, string(b))
	}
	return cpu, nil
}
