package main

// config.go: egress-style configuration. One YAML document, read from the file named by LKREC_CONFIG or taken
// verbatim from LKREC_CONFIG_BODY (like egress's EGRESS_CONFIG_FILE / EGRESS_CONFIG_BODY). Secrets and per-host
// values can be overridden from the environment so the YAML can be committed without them. Every tunable lives
// here; the values in defaults() are used only for keys the YAML omits. limits: holds the safety limits.

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

type MergeConfig struct {
	Mode          string   `yaml:"mode"`           // remux: zero-transcode stereo Ogg (default) | mix: ffmpeg decode+mix+encode
	Layout        string   `yaml:"layout"`         // mix only: stereo (left caller, right agent) | mono
	RightPrefixes []string `yaml:"right_prefixes"` // identities put on the agent (right) channel besides agent-kind participants
	KeepTracks    bool     `yaml:"keep_tracks"`    // keep the per-track files after a successful merge
	Concurrency   int      `yaml:"concurrency"`    // merges running at the same time
	FFmpeg        string   `yaml:"ffmpeg"`         // ffmpeg binary for mix mode / remux fallback; "" = none (fallback keeps per-track files)
	Bitrate       string   `yaml:"bitrate"`        // mix only: libopus bitrate
	Rate          string   `yaml:"rate"`           // mix only: output sample rate
}

type S3Config struct {
	Bucket         string `yaml:"bucket"` // empty = keep files on local disk only (needs a binary built with -tags s3)
	Prefix         string `yaml:"prefix"`
	Region         string `yaml:"region"`
	Endpoint       string `yaml:"endpoint"` // S3-compatible stores (MinIO, R2); empty = AWS
	ForcePathStyle bool   `yaml:"force_path_style"`
	KeepLocal      bool   `yaml:"keep_local"` // keep the local file after a successful upload
}

// Limits are the safety limits; they bound CPU, memory, disk and request abuse.
type Limits struct {
	MaxConcurrentCalls int   `yaml:"max_concurrent_calls"` // further /recordings/start get 429
	MaxCallS           int   `yaml:"max_call_s"`           // a recording is closed after this long
	MaxGapS            int   `yaml:"max_gap_s"`            // longest silence gap filled inside a track
	MaxTracksPerCall   int   `yaml:"max_tracks_per_call"`  // extra audio tracks in one room are ignored
	MaxTrackMB         int   `yaml:"max_track_mb"`         // a track file stops growing at this size
	MinFreeDiskMB      int   `yaml:"min_free_disk_mb"`     // /recordings/start gets 507 below this free space
	MemoryLimitMB      int   `yaml:"memory_limit_mb"`      // Go soft memory limit (GOMEMLIMIT); 0 = none
	TokenTTLS          int   `yaml:"token_ttl_s"`          // lifetime of the recorder's room-join token
	MaxNameLen         int   `yaml:"max_name_len"`         // longest accepted room / call_id
	MaxBodyBytes       int64 `yaml:"max_body_bytes"`       // largest accepted API request body
}

type Config struct {
	APIKey         string      `yaml:"api_key"`          // env LIVEKIT_API_KEY
	APISecret      string      `yaml:"api_secret"`       // env LIVEKIT_API_SECRET
	WsURL          string      `yaml:"ws_url"`           // env LIVEKIT_WS_URL
	HTTPAddr       string      `yaml:"http_addr"`        // env LKREC_HTTP_ADDR
	APIToken       string      `yaml:"api_token"`        // env LKREC_API_TOKEN; bearer token required on /recordings/*
	InsecureNoAuth bool        `yaml:"insecure_no_auth"` // allow no api_token; only accepted with a loopback http_addr
	OutputDir      string      `yaml:"output_dir"`       // env LKREC_OUTPUT_DIR
	IdentityPrefix string      `yaml:"identity_prefix"`
	EmptyGraceMs   int         `yaml:"empty_grace_ms"`   // room without a non-agent participant this long = call ended
	StartTimeoutMs int         `yaml:"start_timeout_ms"` // give up when nobody joins within this time
	AnchorPkts     int         `yaml:"anchor_pkts"`      // first packets of a talkspurt used to place it on the wall clock
	Merge          MergeConfig `yaml:"merge"`
	S3             S3Config    `yaml:"s3"`
	Limits         Limits      `yaml:"limits"`
}

func defaults() Config {
	return Config{
		WsURL: "ws://127.0.0.1:7880", HTTPAddr: "127.0.0.1:18791", OutputDir: "/var/lib/lkrec", IdentityPrefix: "eg_rec_",
		EmptyGraceMs: 1500, StartTimeoutMs: 60000, AnchorPkts: 10,
		Merge: MergeConfig{Mode: "remux", Layout: "stereo", Concurrency: 1, Bitrate: "32k", Rate: "16000"},
		S3:    S3Config{Prefix: "calls", Region: "us-east-1"},
		Limits: Limits{MaxConcurrentCalls: 200, MaxCallS: 4 * 3600, MaxGapS: 3600, MaxTracksPerCall: 8, MaxTrackMB: 256,
			MinFreeDiskMB: 1024, TokenTTLS: 6 * 3600, MaxNameLen: 200, MaxBodyBytes: 4096},
	}
}

// loadConfig reads the YAML (unknown keys are an error, so a typo cannot silently fall back to a default),
// applies the environment overrides and validates the result.
func loadConfig() (Config, error) {
	c := defaults()
	body := []byte(os.Getenv("LKREC_CONFIG_BODY"))
	if p := os.Getenv("LKREC_CONFIG"); p != "" && len(body) == 0 {
		var err error
		if body, err = os.ReadFile(p); err != nil {
			return c, err
		}
	}
	if len(bytes.TrimSpace(body)) > 0 {
		d := yaml.NewDecoder(bytes.NewReader(body))
		d.KnownFields(true)
		if err := d.Decode(&c); err != nil {
			return c, fmt.Errorf("config: %w", err)
		}
	}
	for env, dst := range map[string]*string{"LIVEKIT_API_KEY": &c.APIKey, "LIVEKIT_API_SECRET": &c.APISecret, "LIVEKIT_WS_URL": &c.WsURL,
		"LKREC_API_TOKEN": &c.APIToken, "LKREC_HTTP_ADDR": &c.HTTPAddr, "LKREC_OUTPUT_DIR": &c.OutputDir} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			*dst = v
		}
	}
	return c, c.validate()
}

func (c Config) validate() error {
	switch {
	case c.APIKey == "" || c.APISecret == "":
		return errors.New("api_key and api_secret are required (or LIVEKIT_API_KEY / LIVEKIT_API_SECRET)")
	case c.APIToken == "" && !c.InsecureNoAuth:
		return errors.New("api_token (LKREC_API_TOKEN) is required; set insecure_no_auth: true only for a loopback http_addr")
	case c.APIToken == "" && !loopback(c.HTTPAddr):
		return fmt.Errorf("insecure_no_auth refused: http_addr %q is not a loopback address", c.HTTPAddr)
	case c.Merge.Mode != "remux" && c.Merge.Mode != "mix":
		return fmt.Errorf("merge.mode must be remux or mix, got %q", c.Merge.Mode)
	case c.Merge.Mode == "mix" && c.Merge.FFmpeg == "":
		return errors.New("merge.mode mix needs merge.ffmpeg")
	case c.Merge.Concurrency < 1 || c.AnchorPkts < 1 || c.Limits.MaxConcurrentCalls < 1 || c.Limits.MaxTracksPerCall < 1 ||
		c.Limits.MaxCallS < 1 || c.Limits.MaxTrackMB < 1 || c.Limits.TokenTTLS < 1 || c.Limits.MaxNameLen < 1 || c.Limits.MaxBodyBytes < 64:
		return errors.New("merge.concurrency, anchor_pkts and the limits must be positive")
	}
	return nil
}

func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}
