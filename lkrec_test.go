package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func resetGlobals(t *testing.T, c Config) {
	t.Helper()
	prev := cfg
	cfg = c
	nActive.Store(0)
	active.Range(func(k, _ any) bool { active.Delete(k); return true })
	t.Cleanup(func() {
		cfg = prev
		nActive.Store(0)
		active.Range(func(k, _ any) bool { active.Delete(k); return true })
	})
}

func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"LKREC_CONFIG", "LKREC_CONFIG_BODY",
		"LIVEKIT_API_KEY", "LIVEKIT_API_SECRET", "LIVEKIT_WS_URL",
		"LKREC_API_TOKEN", "LKREC_HTTP_ADDR", "LKREC_OUTPUT_DIR",
	} {
		t.Setenv(k, "")
	}
}

func TestLoadConfigValidAndEnvOverrides(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("LKREC_CONFIG_BODY", "ws_url: ws://127.0.0.1:7880\nlimits:\n  max_concurrent_calls: 42\n")
	t.Setenv("LIVEKIT_API_KEY", "key1")
	t.Setenv("LIVEKIT_API_SECRET", "sec1")
	t.Setenv("LKREC_API_TOKEN", "tok1")
	t.Setenv("LKREC_HTTP_ADDR", "192.0.2.10:18791")

	c, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if c.APIKey != "key1" || c.APISecret != "sec1" || c.APIToken != "tok1" {
		t.Fatalf("unexpected credentials: %+v", c)
	}
	if c.HTTPAddr != "192.0.2.10:18791" || c.Limits.MaxConcurrentCalls != 42 {
		t.Fatalf("unexpected overrides/limits: %+v", c)
	}
}

func TestLoadConfigRejectsUnknownFieldsAndBadConfig(t *testing.T) {
	cases := []struct {
		name string
		body string
		env  map[string]string
	}{
		{
			name: "unknown yaml key",
			body: "bogus_key: 123\n",
			env:  map[string]string{"LIVEKIT_API_KEY": "k", "LIVEKIT_API_SECRET": "s", "LKREC_API_TOKEN": "t"},
		},
		{
			name: "missing api_key and api_secret",
			body: "http_addr: 127.0.0.1:18791\n",
			env:  map[string]string{"LKREC_API_TOKEN": "t"},
		},
		{
			name: "missing api_token without insecure_no_auth",
			body: "http_addr: 127.0.0.1:18791\n",
			env:  map[string]string{"LIVEKIT_API_KEY": "k", "LIVEKIT_API_SECRET": "s"},
		},
		{
			name: "insecure_no_auth refused on non-loopback",
			body: "http_addr: 0.0.0.0:18791\ninsecure_no_auth: true\n",
			env:  map[string]string{"LIVEKIT_API_KEY": "k", "LIVEKIT_API_SECRET": "s"},
		},
		{
			name: "invalid merge mode",
			body: "merge:\n  mode: invalid\n",
			env:  map[string]string{"LIVEKIT_API_KEY": "k", "LIVEKIT_API_SECRET": "s", "LKREC_API_TOKEN": "t"},
		},
		{
			name: "mix mode without ffmpeg",
			body: "merge:\n  mode: mix\n",
			env:  map[string]string{"LIVEKIT_API_KEY": "k", "LIVEKIT_API_SECRET": "s", "LKREC_API_TOKEN": "t"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			t.Setenv("LKREC_CONFIG_BODY", tc.body)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if _, err := loadConfig(); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestLoadConfigAllowsInsecureNoAuthOnLoopback(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("LKREC_CONFIG_BODY", "http_addr: 127.0.0.1:18791\ninsecure_no_auth: true\n")
	t.Setenv("LIVEKIT_API_KEY", "k")
	t.Setenv("LIVEKIT_API_SECRET", "s")
	if _, err := loadConfig(); err != nil {
		t.Fatalf("expected loopback insecure_no_auth to pass, got %v", err)
	}
}

func TestHTTPHealthAndMetrics(t *testing.T) {
	c := defaults()
	c.OutputDir = t.TempDir()
	c.APIToken = "secret"
	resetGlobals(t, c)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	health(rec, req)
	if rec.Code != 200 {
		t.Fatalf("health status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["ok"] != true {
		t.Fatalf("expected ok=true, got %v", payload)
	}

	mReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	mRec := httptest.NewRecorder()
	metrics(mRec, mReq)
	if mRec.Code != 200 {
		t.Fatalf("metrics status=%d", mRec.Code)
	}
	body := mRec.Body.String()
	for _, want := range []string{"lkrec_active_recordings", "lkrec_heap_inuse_bytes", "lkrec_sys_bytes"} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q", want)
		}
	}
}

func TestHTTPAuthAndInputValidation(t *testing.T) {
	c := defaults()
	c.OutputDir = t.TempDir()
	c.APIToken = "top-secret"
	c.Limits.MaxConcurrentCalls = 1
	resetGlobals(t, c)

	authHdr := "Bearer top-secret"

	// 401 on missing / wrong token
	for _, hdr := range []string{"", "Bearer wrong"} {
		req := httptest.NewRequest(http.MethodPost, "/recordings/start", strings.NewReader(`{"room":"r1"}`))
		if hdr != "" {
			req.Header.Set("Authorization", hdr)
		}
		rr := httptest.NewRecorder()
		startRecording(rr, req)
		if rr.Code != 401 {
			t.Fatalf("expected 401 for auth %q, got %d", hdr, rr.Code)
		}
	}

	// 405 on GET /recordings/start
	reqGet := httptest.NewRequest(http.MethodGet, "/recordings/start", nil)
	reqGet.Header.Set("Authorization", authHdr)
	rrGet := httptest.NewRecorder()
	startRecording(rrGet, reqGet)
	if rrGet.Code != 405 {
		t.Fatalf("expected 405, got %d", rrGet.Code)
	}

	// 400 on unknown field, empty room, and path traversal key
	for _, body := range []string{`{"room":"r1","extra":1}`, `{"room":""}`, `{"room":"r1","key":"../evil.ogg"}`} {
		req := httptest.NewRequest(http.MethodPost, "/recordings/start", strings.NewReader(body))
		req.Header.Set("Authorization", authHdr)
		rr := httptest.NewRecorder()
		startRecording(rr, req)
		if rr.Code != 400 {
			t.Fatalf("expected 400 for body %s, got %d (%s)", body, rr.Code, rr.Body.String())
		}
	}

	// 429 when max_concurrent_calls reached
	nActive.Store(1)
	reqCap := httptest.NewRequest(http.MethodPost, "/recordings/start", strings.NewReader(`{"room":"r1"}`))
	reqCap.Header.Set("Authorization", authHdr)
	rrCap := httptest.NewRecorder()
	startRecording(rrCap, reqCap)
	if rrCap.Code != 429 {
		t.Fatalf("expected 429 at capacity, got %d", rrCap.Code)
	}
	nActive.Store(0)

	// GET /recordings: 401 without token, 200 with token
	reqListUnauth := httptest.NewRequest(http.MethodGet, "/recordings", nil)
	rrListUnauth := httptest.NewRecorder()
	listRecordings(rrListUnauth, reqListUnauth)
	if rrListUnauth.Code != 401 {
		t.Fatalf("expected 401 on GET /recordings without token, got %d", rrListUnauth.Code)
	}

	active.Store("room-z", &rec{stop: make(chan struct{})})
	active.Store("room-a", &rec{stop: make(chan struct{})})
	reqList := httptest.NewRequest(http.MethodGet, "/recordings", nil)
	reqList.Header.Set("Authorization", authHdr)
	rrList := httptest.NewRecorder()
	listRecordings(rrList, reqList)
	if rrList.Code != 200 {
		t.Fatalf("expected 200, got %d", rrList.Code)
	}
	var listed struct {
		Active []string `json:"active"`
	}
	if err := json.Unmarshal(rrList.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Active) != 2 || listed.Active[0] != "room-a" || listed.Active[1] != "room-z" {
		t.Fatalf("unexpected active list: %+v", listed.Active)
	}

	// POST /recordings/stop on unknown room
	reqStop := httptest.NewRequest(http.MethodPost, "/recordings/stop", strings.NewReader(`{"room":"missing"}`))
	reqStop.Header.Set("Authorization", authHdr)
	rrStop := httptest.NewRecorder()
	stopRecording(rrStop, reqStop)
	if rrStop.Code != 200 || !strings.Contains(rrStop.Body.String(), `"stopping":false`) {
		t.Fatalf("unexpected stop response: %d %s", rrStop.Code, rrStop.Body.String())
	}
}

func TestOpusDurAndSelfDelimited(t *testing.T) {
	if got := opusDur(nil); got != 0 {
		t.Fatalf("empty opusDur=%d, want 0", got)
	}
	if got := opusDur([]byte{0x08}); got != 960 { // SILK 20 ms, code 0
		t.Fatalf("SILK 20ms=%d, want 960", got)
	}
	if got := opusDur([]byte{0x60}); got != 480 { // Hybrid 10 ms, code 0
		t.Fatalf("Hybrid 10ms=%d, want 480", got)
	}
	if got := opusDur([]byte{0xf8}); got != 960 { // CELT 20 ms, code 0
		t.Fatalf("CELT 20ms=%d, want 960", got)
	}
	if got := opusDur([]byte{0xfb, 0x02}); got != 1920 { // CELT 20 ms, code 3, 2 frames
		t.Fatalf("CELT code3 2x20ms=%d, want 1920", got)
	}

	short := append([]byte{0xf8}, bytes.Repeat([]byte{0xaa}, 10)...)
	sdShort := selfDelimited(short)
	if len(sdShort) != len(short)+1 || sdShort[0] != 0xf8 || sdShort[1] != 10 {
		t.Fatalf("unexpected short selfDelimited: %x", sdShort)
	}

	long := append([]byte{0xf8}, bytes.Repeat([]byte{0xbb}, 300)...)
	sdLong := selfDelimited(long)
	if len(sdLong) != len(long)+2 || sdLong[0] != 0xf8 {
		t.Fatalf("unexpected long selfDelimited len=%d", len(sdLong))
	}
	decodedLen := int(sdLong[1]) + 4*int(sdLong[2])
	if decodedLen != 300 {
		t.Fatalf("decoded RFC 6716 length=%d, want 300", decodedLen)
	}
}

func writeSynthTrack(t *testing.T, dir, name, identity string, offsetMs int64, right bool, pkts int) *trackFile {
	t.Helper()
	path := filepath.Join(dir, name)
	w, err := newOgg(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	pkt := []byte{0xf8, 0x01, 0x02, 0x03} // single-frame 20 ms CELT packet
	var gp uint64
	for i := 0; i < pkts; i++ {
		gp += slotDur
		if err := w.add(pkt, gp+312); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	return &trackFile{
		path:     path,
		identity: identity,
		offsetMs: offsetMs,
		packets:  int64(pkts),
		right:    right,
	}
}

func readOpusHead(t *testing.T, oggPath string) []byte {
	t.Helper()
	b, err := os.ReadFile(oggPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 30 || string(b[:4]) != "OggS" {
		t.Fatalf("not an Ogg file: %s", oggPath)
	}
	nseg := int(b[26])
	segLen := int(b[27])
	head := b[27+nseg : 27+nseg+segLen]
	if string(head[:8]) != "OpusHead" {
		t.Fatalf("missing OpusHead: %q", head)
	}
	return head
}

func TestRemuxMonoStereoAndThreeChannel(t *testing.T) {
	dir := t.TempDir()

	// 1. Mono (1 participant -> mapping family 0)
	t1 := writeSynthTrack(t, dir, "mono.ogg", "sip_123", 0, false, 5)
	outMono := filepath.Join(dir, "out_mono.ogg")
	if _, _, err := remux([]*trackFile{t1}, outMono); err != nil {
		t.Fatalf("mono remux failed: %v", err)
	}
	headMono := readOpusHead(t, outMono)
	if headMono[9] != 1 || headMono[18] != 0 {
		t.Fatalf("mono OpusHead channels=%d family=%d, want 1/0", headMono[9], headMono[18])
	}
	if pkts, err := readPackets(outMono); err != nil || len(pkts) != 5 {
		t.Fatalf("mono readPackets=%d err=%v, want 5", len(pkts), err)
	}

	// 2. Stereo (caller left, agent right -> mapping family 1, 2 channels)
	cTrack := writeSynthTrack(t, dir, "caller.ogg", "sip_caller", 0, false, 5)
	aTrack := writeSynthTrack(t, dir, "agent.ogg", "agent_ai", 40, true, 5) // +2 slots offset
	outStereo := filepath.Join(dir, "out_stereo.ogg")
	if _, _, err := remux([]*trackFile{cTrack, aTrack}, outStereo); err != nil {
		t.Fatalf("stereo remux failed: %v", err)
	}
	headStereo := readOpusHead(t, outStereo)
	if headStereo[9] != 2 || headStereo[18] != 1 || headStereo[19] != 2 || headStereo[20] != 0 {
		t.Fatalf("unexpected stereo OpusHead: %x", headStereo)
	}
	if pkts, err := readPackets(outStereo); err != nil || len(pkts) != 7 {
		t.Fatalf("stereo packets=%d err=%v, want 7", len(pkts), err)
	}

	// 3. 3-channel handoff (caller, human, agent -> mapping family 1, 3 channels)
	hTrack := writeSynthTrack(t, dir, "human.ogg", "human-1", 20, false, 4)
	outThree := filepath.Join(dir, "out_three.ogg")
	if _, _, err := remux([]*trackFile{cTrack, hTrack, aTrack}, outThree); err != nil {
		t.Fatalf("3-channel remux failed: %v", err)
	}
	headThree := readOpusHead(t, outThree)
	if headThree[9] != 3 || headThree[18] != 1 || headThree[19] != 3 {
		t.Fatalf("unexpected 3-channel OpusHead: %x", headThree)
	}

	// 4. Overlapping audio from same participant returns errFallback
	dup := writeSynthTrack(t, dir, "caller_dup.ogg", "sip_caller", 0, false, 3)
	outOverlap := filepath.Join(dir, "out_overlap.ogg")
	if _, _, err := remux([]*trackFile{cTrack, dup}, outOverlap); !errors.Is(err, errFallback) {
		t.Fatalf("expected errFallback on overlap, got %v", err)
	}
}
