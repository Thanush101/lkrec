package main

// main.go: lkrec, a lean LiveKit call recorder. An egress-style HTTP API starts one subscribe-only recording per room
// (record.go); the call's Opus packets are stored unchanged and remuxed into one Ogg Opus file with a channel per participant (remux.go).
// Safety: bearer-token auth, admission limits (max concurrent calls, min free disk, body size, name length),
// a Go soft memory limit, crash recovery of half-written calls at startup, graceful shutdown on SIGTERM.

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	cfg      Config
	mergeSem chan struct{}
	active   sync.Map // room -> *rec
	nActive  atomic.Int64
	wg       sync.WaitGroup // running recordings, waited for on shutdown
	st       struct {
		started, finished, failed, rejected, recovered, uploaded, uploadFailed, lateDropped, gapFill, mergeCPUms atomic.Int64
	}
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func logEvent(v map[string]any) {
	j, _ := json.Marshal(v)
	fmt.Println(string(j))
}

// authed checks the bearer token in constant time; with insecure_no_auth (loopback only, see config.go) it always passes.
func authed(r *http.Request) bool {
	if cfg.APIToken == "" {
		return true
	}
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(got), []byte(cfg.APIToken)) == 1
}

func freeDiskMB(dir string) int64 {
	var s syscall.Statfs_t
	if syscall.Statfs(dir, &s) != nil {
		return -1
	}
	return int64(s.Bavail) * int64(s.Bsize) >> 20
}

type startReq struct {
	Room   string `json:"room"`
	CallID string `json:"call_id"`
	Key    string `json:"key"` // S3 object key; empty = s3.prefix/<name>.ogg
}

// decode reads a small JSON body; unknown fields are rejected like the YAML config.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if !authed(r) {
		writeJSON(w, 401, map[string]any{"error": "unauthorized"})
		return false
	}
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]any{"error": "POST only"})
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, cfg.Limits.MaxBodyBytes))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		writeJSON(w, 400, map[string]any{"error": "bad request body"})
		return false
	}
	return true
}

func startRecording(w http.ResponseWriter, r *http.Request) {
	var q startReq
	if !decode(w, r, &q) {
		return
	}
	if q.Room == "" || len(q.Room) > cfg.Limits.MaxNameLen || len(q.CallID) > cfg.Limits.MaxNameLen || len(q.Key) > 1024 ||
		strings.Contains(q.Key, "..") {
		writeJSON(w, 400, map[string]any{"error": "room required; room/call_id/key too long or key contains '..'"})
		return
	}
	if nActive.Load() >= int64(cfg.Limits.MaxConcurrentCalls) {
		st.rejected.Add(1)
		writeJSON(w, 429, map[string]any{"error": "max_concurrent_calls reached"})
		return
	}
	if free := freeDiskMB(cfg.OutputDir); free < int64(cfg.Limits.MinFreeDiskMB) {
		st.rejected.Add(1)
		writeJSON(w, 507, map[string]any{"error": "free disk below limits.min_free_disk_mb", "free_mb": free})
		return
	}
	rc := &rec{stop: make(chan struct{})}
	if _, loaded := active.LoadOrStore(q.Room, rc); loaded {
		writeJSON(w, 200, map[string]any{"room": q.Room, "already": true})
		return
	}
	st.started.Add(1)
	nActive.Add(1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		meta, err := record(q.Room, q.CallID, q.Key, rc)
		active.Delete(q.Room)
		nActive.Add(-1)
		if err != nil {
			st.failed.Add(1)
			logEvent(map[string]any{"event": "recording_failed", "room": q.Room, "error": err.Error(), "meta": meta})
			return
		}
		st.finished.Add(1)
		logEvent(map[string]any{"event": "recording_finished", "meta": meta})
	}()
	writeJSON(w, 200, map[string]any{"room": q.Room, "id": "LKREC_" + q.Room})
}

func stopRecording(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Room string `json:"room"`
	}
	if !decode(w, r, &q) {
		return
	}
	v, ok := active.Load(q.Room)
	if ok {
		rc := v.(*rec)
		rc.once.Do(func() { close(rc.stop) })
	}
	writeJSON(w, 200, map[string]any{"stopping": ok})
}

func listRecordings(w http.ResponseWriter, r *http.Request) {
	if !authed(r) {
		writeJSON(w, 401, map[string]any{"error": "unauthorized"})
		return
	}
	rooms := []string{}
	active.Range(func(k, _ any) bool { rooms = append(rooms, k.(string)); return true })
	sort.Strings(rooms)
	writeJSON(w, 200, map[string]any{"active": rooms})
}

// health is unauthenticated and carries counters only (no room names).
func health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{"ok": true, "active": nActive.Load(), "started": st.started.Load(), "finished": st.finished.Load(),
		"failed": st.failed.Load(), "rejected": st.rejected.Load(), "recovered": st.recovered.Load(), "uploaded": st.uploaded.Load(),
		"upload_failed": st.uploadFailed.Load(), "late_dropped": st.lateDropped.Load(), "gap_filled_packets": st.gapFill.Load(),
		"merge_cpu_ms_total": st.mergeCPUms.Load(), "goroutines": runtime.NumGoroutine()})
}

// metrics serves the Prometheus text format without the client library (keeps the binary small).
func metrics(w http.ResponseWriter, _ *http.Request) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fds, _ := os.ReadDir("/proc/self/fd")
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	for _, x := range []struct {
		name, typ string
		v         int64
	}{
		{"lkrec_active_recordings", "gauge", nActive.Load()},
		{"lkrec_started_total", "counter", st.started.Load()},
		{"lkrec_finished_total", "counter", st.finished.Load()},
		{"lkrec_failed_total", "counter", st.failed.Load()},
		{"lkrec_rejected_total", "counter", st.rejected.Load()},
		{"lkrec_recovered_total", "counter", st.recovered.Load()},
		{"lkrec_uploaded_total", "counter", st.uploaded.Load()},
		{"lkrec_upload_failed_total", "counter", st.uploadFailed.Load()},
		{"lkrec_late_dropped_packets_total", "counter", st.lateDropped.Load()},
		{"lkrec_gap_filled_packets_total", "counter", st.gapFill.Load()},
		{"lkrec_merge_cpu_ms_total", "counter", st.mergeCPUms.Load()},
		{"lkrec_free_disk_mb", "gauge", freeDiskMB(cfg.OutputDir)},
		{"lkrec_goroutines", "gauge", int64(runtime.NumGoroutine())},
		{"lkrec_open_fds", "gauge", int64(len(fds))},
		{"lkrec_heap_inuse_bytes", "gauge", int64(m.HeapInuse)},
		{"lkrec_sys_bytes", "gauge", int64(m.Sys)},
	} {
		fmt.Fprintf(w, "# TYPE %s %s\n%s %d\n", x.name, x.typ, x.name, x.v)
	}
}

// recoverOrphans finalizes the calls a crashed or killed process left as <name>.tracks/ without <name>.ogg.
// It runs before the API opens, so no live recording owns these directories. A call that still cannot be merged
// keeps its tracks dir (nothing is deleted on failure) and is retried at the next start.
func recoverOrphans() {
	dirs, _ := filepath.Glob(filepath.Join(cfg.OutputDir, "*.tracks"))
	for _, dir := range dirs {
		name := strings.TrimSuffix(filepath.Base(dir), ".tracks")
		if _, err := os.Stat(filepath.Join(cfg.OutputDir, name+".ogg")); err == nil {
			continue // merged already (merge.keep_tracks)
		}
		var cm callMeta
		if b, err := os.ReadFile(filepath.Join(dir, "call.json")); err != nil || json.Unmarshal(b, &cm) != nil {
			continue
		}
		metas, _ := filepath.Glob(filepath.Join(dir, "*.ogg.json"))
		sort.Strings(metas)
		var tracks []*trackFile
		for _, mp := range metas {
			var tm trackMeta
			b, err := os.ReadFile(mp)
			if err != nil || json.Unmarshal(b, &tm) != nil {
				continue
			}
			path := strings.TrimSuffix(mp, ".json")
			pk, _ := readPackets(path)
			tracks = append(tracks, &trackFile{path: path, identity: tm.Identity, offsetMs: tm.OffsetMs, right: tm.Right, packets: int64(len(pk))})
		}
		meta, err := finalize(name, dir, cm.Key, tracks)
		meta["room"], meta["call_id"], meta["reason"] = cm.Room, cm.CallID, "recovered_after_restart"
		if err != nil {
			logEvent(map[string]any{"event": "recovery_failed", "meta": meta, "error": err.Error()})
			continue
		}
		st.recovered.Add(1)
		logEvent(map[string]any{"event": "recording_recovered", "meta": meta})
	}
}

func main() {
	var err error
	if cfg, err = loadConfig(); err != nil {
		log.Fatalf("config: %v", err)
	}
	if cfg.Limits.MemoryLimitMB > 0 {
		debug.SetMemoryLimit(int64(cfg.Limits.MemoryLimitMB) << 20)
	}
	if err := os.MkdirAll(cfg.OutputDir, 0o700); err != nil {
		log.Fatalf("output_dir: %v", err)
	}
	if err := initS3(); err != nil {
		log.Fatalf("s3: %v", err)
	}
	mergeSem = make(chan struct{}, cfg.Merge.Concurrency)
	recoverOrphans()

	mux := http.NewServeMux()
	mux.HandleFunc("/recordings/start", startRecording)
	mux.HandleFunc("/recordings/stop", stopRecording)
	mux.HandleFunc("/recordings", listRecordings)
	mux.HandleFunc("/healthz", health)
	mux.HandleFunc("/health", health) // alias used by the bench driver
	mux.HandleFunc("/metrics", metrics)
	srv := &http.Server{Addr: cfg.HTTPAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}

	// SIGTERM/SIGINT: stop accepting requests, stop every recording (each one finalizes its file), then exit.
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		srv.Shutdown(ctx)
		cancel()
		active.Range(func(_, v any) bool { rc := v.(*rec); rc.once.Do(func() { close(rc.stop) }); return true })
	}()
	log.Printf("lkrec listening on %s output_dir=%s merge=%s auth=%v max_calls=%d", cfg.HTTPAddr, cfg.OutputDir, cfg.Merge.Mode,
		cfg.APIToken != "", cfg.Limits.MaxConcurrentCalls)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	wg.Wait()
}
