# lkrec: lean LiveKit call recorder

One static Go binary (~25 MB stripped; ~27 MB with S3) that records LiveKit calls without GStreamer, PulseAudio, Chromium, or Redis.

For each room, `lkrec` joins as a hidden, subscribe-only participant, writes every audio track's Opus packets unchanged to disk, and when the call ends repackages them—without decoding or mixing—into a single Ogg Opus file with one channel per participant. A normal call is stereo (`left = caller`, `right = agent`). After a human transfer the file has 3 channels (`caller = front-left`, `human = front-centre`, `agent = front-right`; players downmix the centre to both ears). Because speakers are not mixed together, overlapping speech loses nothing. Up to 8 participants fit one file; more, or one participant with two overlapping tracks, can use `merge.mode: mix` (or the optional `merge.ffmpeg` fallback).

It optionally uploads the finished `.ogg` file directly to S3 (or any S3-compatible store such as MinIO or Cloudflare R2) and removes the local file.

## Benchmarks (vs LiveKit Egress)

Measured on 4 pinned CPU cores running real `livekit-server` + `livekit-sip` with 40 s SIP/G.711 calls (6 caller turns + 1 s bot replies). Recordings were checked for clip completeness, zero dropouts, caller/bot sync drift ≤ 80 ms, and PESQ-WB audio quality:

| Recorder | Concurrent calls | Recorded / complete | Max drift | PESQ-WB | Total CPU (cores/call) | Live CPU (cores) | Peak PSS (MB) | Zero-fail |
|---|---:|---:|---:|---:|---:|---:|---:|:---:|
| LiveKit Egress (default `cpu_cost`) | 50 | 9 started / 0 | 460 ms | 4.07 | — | 0.24 | 266 | No |
| LiveKit Egress (`cpu_cost: 0.05`) | 50 | 50 / 0 | 500 ms | 3.95 | 0.038 | 1.50 | 1,127 | No |
| LiveKit Egress (`cpu_cost: 0.05`) | 100 | 100 / 0 *(200/600 turns lost)* | 2,920 ms | 3.34 | 0.031 | 1.90 | 2,207 | No |
| **`lkrec` (`merge.mode: remux`)** | **50** | **50 / 50** | **60–80 ms** | **4.34** | **0.0030** | **0.12** | **86** | **Yes** |
| **`lkrec` (`merge.mode: remux`)** | **75** | **75 / 75** | **60 ms** | **4.34** | **0.0028** | **0.17** | **113** | **Yes** |
| `lkrec` (`merge.mode: remux`) | 100 | 100 / 80 *(600/600 clips, 0 dropouts; 20 drifted ≤ 160 ms on 4 saturated cores)* | 160 ms | 4.34 | 0.0025 | 0.20 | 139 | No *(drift only)* |

**Why `lkrec` supports higher concurrency per host:**
1. **13x–16x lower memory:** **86 MB** vs **1,127 MB** at 50 calls, and **139 MB** vs **2,207 MB** at 100 calls (~1.4 MB/call vs ~22 MB/call) — packets stream straight to disk with no per-call Chromium/GStreamer subprocess.
2. **~12x less total CPU:** **0.0028–0.0030 cores/call** vs **0.038 cores/call** (and **0.12** vs **1.50** live cores at 50 calls) because `remux` skips Opus decode, mixing, and re-encoding.
3. **Higher audio quality (PESQ-WB 4.34 vs 3.95):** original Opus packets are preserved bit-exact instead of being re-encoded.
4. **Lower sync drift (60–80 ms vs 460–500 ms):** wall-clock talkspurt anchoring (`anchor_pkts`) avoids RTP-clock drift across silence pauses.

## Install

### Prebuilt Linux binaries (S3-enabled)
Download the latest release binary from [GitHub Releases](https://github.com/Thanush101/lkrec/releases):

```bash
curl -fsSL https://github.com/Thanush101/lkrec/releases/latest/download/lkrec_s3_linux_amd64 -o lkrec
chmod +x lkrec
sudo install -m 0755 lkrec /usr/local/bin/lkrec
```
(`lkrec_s3_linux_arm64` and non-S3 `lkrec_linux_{amd64,arm64}` binaries are also attached to each release.)

### Docker (GHCR)
```bash
docker pull ghcr.io/thanush101/lkrec:latest
```
See `docker-compose.snippet.yaml` for a hardened Compose setup (`network_mode: host`, `read_only: true`, `mem_limit: 512m`).

### Build from source
Requires Go 1.27+ (or Docker):
```bash
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o lkrec .            # local disk only
CGO_ENABLED=0 go build -tags s3 -trimpath -ldflags "-s -w" -o lkrec .   # + S3 upload (AWS SDK)
docker build --build-arg TAGS=s3 -t lkrec:latest .                       # scratch image, non-root
```
Direct dependencies (`go.mod`): `livekit/server-sdk-go/v2`, `livekit/protocol`, `pion/webrtc/v4`, `gopkg.in/yaml.v3`, and `aws-sdk-go-v2` (only when built with `-tags s3`).

## Quickstart

```bash
export LIVEKIT_API_KEY=your_livekit_key
export LIVEKIT_API_SECRET=your_livekit_secret
export LKREC_API_TOKEN=$(openssl rand -hex 24)
LKREC_CONFIG=lkrec.example.yaml ./lkrec
```
- **Stop:** send `SIGTERM` (`systemctl stop lkrec` / `docker stop`). Every active recording is stopped and finalized before exit.
- **systemd:** see `lkrec.service` (hardened unit with `DynamicUser=yes`, `MemoryMax=512M`, `ProtectSystem=strict`).
- **Config:** `lkrec.example.yaml` documents every key; unknown YAML keys are rejected at startup so typos never silently fall back to defaults. Secrets belong in environment variables.

## HTTP API

`/recordings*` endpoints require `Authorization: Bearer $LKREC_API_TOKEN`. Request JSON bodies reject unknown fields.

| Method & path | Body | Result |
|---|---|---|
| `POST /recordings/start` | `{"room": "...", "call_id": "...", "key": "s3 key (optional)"}` | `200 {"room","id"}`; `200 {"room","already": true}` if already recording; `400` bad input; `401` unauthorized; `429` at `limits.max_concurrent_calls`; `507` below `limits.min_free_disk_mb` |
| `POST /recordings/stop` | `{"room": "..."}` | `200 {"stopping": true/false}`. A recording also stops automatically when the room empties for `empty_grace_ms`, closes, or reaches `max_call_s` |
| `GET /recordings` | — | `200 {"active": [...]}` |
| `GET /healthz` (alias `/health`) | — | `200` JSON counters (no auth, no room names) |
| `GET /metrics` | — | Prometheus text metrics: active calls, started/finished/failed/rejected/recovered, uploads, late/gap-filled packets, free disk, goroutines, open FDs, heap |

Finished, failed, and recovered recordings are emitted on stdout as one JSON line each (`event`: `recording_finished` / `recording_failed` / `recording_recovered`) with the output path, S3 URL, per-track packet counts, and stop reason.

Output files are named `<output_dir>/<call_id or room>.ogg` (sanitized to `[A-Za-z0-9._-]`; collisions get `_2`, `_3`, ...).

## Mapping from LiveKit Egress

| LiveKit Egress | `lkrec` |
|---|---|
| `StartRoomCompositeEgress(room, audio_only=true, file)` | `POST /recordings/start` `{"room", "call_id", "key"}` |
| `StopEgress(egress_id)` | `POST /recordings/stop` `{"room"}` |
| `ListEgress(active)` | `GET /recordings` |
| Egress webhooks (`egress_ended`) | JSON log lines on stdout; poll `/healthz` or scrape `/metrics` |
| `EGRESS_CONFIG_FILE` / `EGRESS_CONFIG_BODY` | `LKREC_CONFIG` / `LKREC_CONFIG_BODY` |
| `cpu_cost` / `max_cpu_utilization` admission | `limits.max_concurrent_calls`, `limits.min_free_disk_mb` |
| `s3: {access_key, secret, bucket, region}` | `s3: {bucket, region, endpoint}` with AWS default credential chain (EC2/ECS instance role or `AWS_*` env) |
| Redis + psrpc multi-node dispatch | None: run one `lkrec` next to LiveKit or pick a host in your app |

## Crash safety

While a call runs, `<name>.tracks/` holds `call.json` and one Ogg file plus `.json` sidecar per track. If `lkrec` is killed mid-call, the next startup finalizes orphaned track directories into `<name>.ogg` (and uploads to S3 if configured) before opening the HTTP API (`recording_recovered`).

## Memory bounds

Packets are flushed straight to disk page by page. Only the first `anchor_pkts` packets of a talkspurt are held in memory (~1 KB), so memory per call is ~1 MB (mainly the WebRTC peer connection). `limits.max_concurrent_calls` caps concurrency, `limits.max_track_mb` caps each track file, and `limits.memory_limit_mb` sets Go's soft `GOMEMLIMIT`.

## Playback note

The output is standard Ogg Opus with channel-mapping family 1 (`libopus`-based browsers, players, and `ffmpeg` decode it directly). A 3-channel call is labelled `3.0 (FL, FC, FR)`. To extract a single channel:

```bash
ffmpeg -i call.ogg -af "pan=mono|c0=c2" human.wav
```
(`ffmpeg` orders the decoded channels `FL, FR, FC`, so `c0 = caller`, `c1 = agent`, `c2 = human`.)

## License

[MIT](LICENSE)
