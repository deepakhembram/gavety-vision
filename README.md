# Gavety Vision — full Docker edition

All CCTV logic now runs in Docker. The agent binary no longer contains any camera / Frigate / AI code.

```
Dashboard ──► agent (Go binary)            thin bridge only: vision_manager.go (~250 lines)
                 │  HTTP, 127.0.0.1:5160, bearer token
                 ▼
          gavety_vision_core  (container, NEW)    devices, Frigate config, resolution detection,
                 │  docker.sock                    storage limits, AI hazard layer, events
                 ▼
          gavety_vision  (Frigate container, unchanged name / port 5150 / label)
                 ▲
          AI worker (optional container: Pi, laptop GPU, or cloud GPU)  ◄── POST /v1/analyze
```

Nothing changes for the dashboard: same WebSocket commands, same reply messages, same state files
(`/etc/gavety/vision_devices.json`, `vision_settings.json`, `vision_config.yml`), same Frigate
container name/port, so existing installs carry over.

## Folder

| Path | What |
|---|---|
| `core/` | The new container (Go). `Dockerfile`, source, tests. |
| `agent_shim/vision_manager.go` | **Replaces** the agent's `vision_manager.go`. |
| `worker/` | AI worker container (unchanged from the earlier delivery). |
| `compose/` | `docker-compose.yml` + `.env.example` to run everything without the agent. |
| `.github/workflows/docker-publish.yml` | Test + build + push to **Docker Hub and GHCR** (core: amd64+arm64, worker: amd64). |

## Test it — in this order

### 1. Core alone, on your Windows PC (Docker Desktop), no agent, no Pi
You need a camera or DVR reachable on your LAN.
```
cd vision_docker
docker build -t gavety-vision-core:dev core
cd compose
copy .env.example .env        (edit: CORE_IMAGE=gavety-vision-core:dev, GAVETY_CORE_TOKEN=<16+ chars>)
docker compose up -d vision-core
```
On Windows the paths `/etc/gavety` and `/mnt/gavety_storage` mean folders inside Docker Desktop's WSL;
for this quick test it is simplest to run step 1 on the Pi (same commands) or set `STATE_DIR` / `HDD_ROOT` to
WSL paths such as `/home/<you>/gavety/state`.

Then (replace TOKEN):
```
curl -H "Authorization: Bearer TOKEN" http://127.0.0.1:5160/v1/info
curl -X POST -H "Authorization: Bearer TOKEN" -d "{\"ip\":\"CAM_IP\",\"username\":\"admin\",\"password\":\"PASS\"}" http://127.0.0.1:5160/v1/devices/test
curl -X POST -H "Authorization: Bearer TOKEN" -d "{\"nickname\":\"Gate\",\"ip\":\"CAM_IP\",\"username\":\"admin\",\"password\":\"PASS\"}" http://127.0.0.1:5160/v1/devices
curl -X POST -H "Authorization: Bearer TOKEN" http://127.0.0.1:5160/v1/apply
```
Expected: `Connection successful`, `device saved`, and after ~15 s `Gavety Vision is ready`; Frigate UI on `http://localhost:5150`.

### 2. On the Raspberry Pi with the real agent
1. Back up: `cp vision_manager.go vision_manager.go.bak` in the agent source.
2. Copy `agent_shim/vision_manager.go` over it. **No other agent file changes.**
3. Get the core image onto the Pi: pushed from CI (step 3) **or** `docker build` on the Pi, or
   `docker save | ssh | docker load` from your PC (use `--platform linux/arm64` when building on the PC).
4. Build the agent with your image name:
   `go build -ldflags "-X main.visionCoreImage=deepakdipu/gavety-vision-core:<tag>"`
5. Restart the agent. Open Gavety Vision in the dashboard: list / add / test / delete camera, change storage drive.
   `docker ps` should show **`gavety_vision_core`** and **`gavety_vision`**; the app list must still show only
   *one* Vision app (the core has no `gavety.managed` label on purpose).

### 3. Publish to Docker Hub and GitHub
1. Push `vision_docker/` to a GitHub repo.
2. Repo → Settings → Secrets and variables → Actions:
   variable `DOCKERHUB_NAMESPACE`; secrets `DOCKERHUB_USERNAME`, `DOCKERHUB_TOKEN`.
3. `git tag v0.1.0 && git push origin v0.1.0` → images appear on Docker Hub and `ghcr.io/<owner>/…`.
   Pull requests only build and test (no push).
   Make the GHCR package public (Package settings) if the Pi should pull without logging in.

## Public API (outside apps: snapshots and live video, with API keys)

Lets another app on your network (and later the internet) read camera snapshots and live video. It is a
separate door from the control API: its own ports, **off by default**, read-only, and every caller needs a key.

**Turn it on.** The control API is only reachable inside the container, so use the built-in `ctl` command
(it reads the token from the container's own environment; `-` means "body comes from standard input", which avoids
PowerShell/cmd quoting problems). On the Pi you can also use plain `curl` against `127.0.0.1:5160`.
```
# PowerShell (Windows)
docker exec gavety_vision_core gavety-vision-core ctl GET /v1/public/settings
'{"http_enabled":true,"https_enabled":true}' | docker exec -i gavety_vision_core gavety-vision-core ctl POST /v1/public/settings -
# bash
echo '{"http_enabled":true}' | docker exec -i gavety_vision_core gavety-vision-core ctl POST /v1/public/settings -
```
The calls below are written as `METHOD /path  {body}`; give the same pieces to `ctl`.

```
# open the HTTP door (port 5180) and the HTTPS door (5181, self-signed certificate); add your box's LAN address
POST /v1/public/settings  {"http_enabled":true,"https_enabled":true,"https_names":["192.168.1.50","gavety.local"]}

# make a key for one app, limited to one camera; the secret appears in this reply ONCE
POST /v1/public/keys      {"name":"Factory dashboard","cameras":["<camera id>"],"max_viewers":2,"expires_in_days":90}
```
Camera ids come from `GET /v1/public/settings` (`cameras`). A key can have `all_cameras`, `can_snapshot`, `can_live`,
`from` (`"lan"` default, or `"any"` to also allow the internet), `max_viewers`, `expires_in_days`.

**What the outside app calls** (header `Authorization: Bearer gvk_...`):

| Call | Result |
|---|---|
| `GET /public/v1/cameras` | cameras this key may see (id + name only, never the camera address or login) |
| `GET /public/v1/cameras/{id}/snapshot.jpg?h=720` | newest frame |
| `POST /public/v1/cameras/{id}/stream-token` | `{"url":"/public/v1/stream/mjpeg?token=...","expires_in":30}` |
| `GET <that url>[&fps=5&h=720]` | live MJPEG. The link has no key in it, works **once**, for 30 s |

Why the extra step: video players and `<img>` tags cannot send headers, so the app (which holds the key on its
own server) asks for a short single-use link and gives that to the player.

**Limits** (`limits` in settings; keys can have their own `max_viewers`): `max_viewers_per_key` (2),
`max_viewers_per_camera` (5), `max_viewers_total` (10), `max_session_minutes` (60), `idle_timeout_seconds` (15),
`snapshot_rate_per_min` (60), `mjpeg_max_fps` (5), `when_full`: `"reject"` (HTTP 429) or `"drop_oldest"`.

**Watch and control** (control API): `GET /v1/public/sessions` (who is watching which camera now),
`POST /v1/public/sessions/{id}/kick`, `GET /v1/public/audit?key=&camera=&limit=`, `POST /v1/public/keys/{id}` (change),
`DELETE /v1/public/keys/{id}` (revoke and end its streams; `?purge=1` removes a revoked key from the list).

**Security rules built in:** only a hash of each key is stored; a key sees only its cameras (a camera it may not
see looks the same as one that does not exist); callers outside the LAN need `internet_enabled`, a key with
`from:"any"`, and HTTPS (`X-Forwarded-For` is ignored); 10 wrong keys from one address locks it out for 5 minutes;
every use, denial, start and end of a stream goes to an audit log (`vision_public_audit.jsonl`); revoking or
narrowing a key ends its open streams; the HTTPS certificate fingerprint is in the settings reply so an app can pin it.

### Reaching it from the internet (off by default)

Three things must all be true for a caller outside your LAN, otherwise it gets 403:
`"internet_enabled": true` in settings, the key has `"from": "any"`, and the call is over HTTPS.

Two ways to give it HTTPS:

1. **Direct:** forward a router port to the HTTPS door (5181). Browsers will complain about the self-signed certificate,
   so either let the calling app pin the fingerprint (`cert_sha256` in the settings reply) or use your own certificate:
   `"tls_cert_file": "/path/fullchain.pem", "tls_key_file": "/path/privkey.pem"` (for example Let's Encrypt files
   mounted into the container). Renewed files are picked up without a restart.
2. **Behind a reverse proxy** (Caddy, nginx, a tunnel): the proxy handles HTTPS and forwards to the HTTP door. List the
   proxy in `"trusted_proxies": ["172.18.0.2"]`. Only connections from those addresses are believed when they send
   `X-Forwarded-For` / `X-Forwarded-Proto`; the real caller is the first address from the right that is not a trusted proxy.
   Without this a proxy on your LAN would make every internet caller look local. Do not list public ranges.

Extra protection for internet callers: `internet_limits` (default 3 viewers in total, 1 per key, 2 frames per second),
5 wrong keys (not 10) lock an address out, and turning `internet_enabled` off ends their open streams.
A key can also be limited to the address of the app that uses it: `"allowed_ips": ["203.0.113.10", "10.0.0.0/24"]`
(this checks who calls with the key; a stream link is single-use and may be played from anywhere the key's `from` allows).
The settings reply has a `warnings` list for combinations that are allowed but probably a mistake.

**Not done yet:** serving it through Gavety's own remote path on the Pi (not checked how that path copes with live video),
the keys + monitor page in the Vision UI, recordings and events, webhooks, WebRTC and RTSP. MJPEG frames come from the same
frame source the Vision page uses for live snapshots, so their resolution and rate follow the camera's detect stream.

## AI compute: run it here, or on another PC — and ask questions

### The one switch
`vision_ai.json` (or **Vision page → AI tab**, standalone mode) has a `compute` block:
```json
"compute": {
  "mode": "remote",                       // "local" or "remote" - the whole switch
  "local":  {"worker_url": "http://127.0.0.1:8800",   "llm_url": "http://127.0.0.1:11434", "llm_api": "ollama"},
  "remote": {"worker_url": "http://192.168.1.50:8800", "token": "<worker token>",
             "llm_url": "http://192.168.1.50:11434", "llm_api": "ollama"},
  "fallback_to_local": true,              // remote worker down -> use the local one
  "ask_model": "qwen3:4b"                 // question model; a bigger name on a bigger GPU
}
```
- **worker** = `worker/` (`python -m gavety_worker.server --config config.pc.example.json`): detectors + Qwen3-VL.
  The app sends one still every few seconds (change-gated, as before) - never the whole video.
- **llm** = an Ollama server (`llm_api: "ollama"`) or an OpenAI-style one such as vLLM / llama.cpp (`"openai"`).
- Models are only names. `qwen3-vl:2b` (1.9 GB, fits a 4 GB GPU), `4b`, `8b`, `30b`, `32b` exist on Ollama (needs Ollama 0.12.7+).
  I could not confirm an Ollama tag for Qwen3.8-27B; type whatever name `ollama list` (or your vLLM `/v1/models`) shows.
- An explicit `"provider"` in the file or on a camera still wins over the switch.
- Detector: `type: "rtdetr"` (Apache-2.0) replaces YOLO (Ultralytics is AGPL).

### Sending events from another machine
The PC that does the AI posts what it found to `POST /public/v1/events` with an API key that has **`can_ingest`**
(off by default; the key's camera list applies). `{"events":[{"camera","event","ts","severity","conf","attrs":{"class","direction","gate","load_state","plate"},"snapshot_b64","client_id"}]}`.
- Up to 50 events / 8 MB per request; **all or nothing** (one bad event rejects the request).
- `client_id` makes a retry safe: a repeated id is ignored, also after a restart.
- `severity` `warning`/`critical` raise the same alert hook as local detections.
- `vehicle_count.py --post-to http://PI_IP:5180 --key gvk_... --camera-name cam1_ch1` does this, with a spool file so a network cut loses nothing.
```
ctl POST /v1/public/keys '{"name":"gpu-pc","all_cameras":true,"can_ingest":true}'
```

### Ask questions
`POST /v1/ai/ask {"question":"how many loaded trucks exited today?"}` (loopback, bearer token; the UI and the agent shim use it).
The model only chooses the filters of one fixed query; the app counts, and the answer must contain the app's number, else
the app writes the sentence itself. Every answer has an evidence line. "Today" uses `timezone` in `vision_ai.json` (e.g. `"Asia/Kolkata"`)
or the machine's time zone - set `TZ` on the container.

**Not built yet:** number-plate reading and loaded/empty classification (they need your own pictures; they will be new
`attrs` on the same events), an AI tab inside the Gavety dashboard (the Pi/dashboard path needs the agent to forward the new commands:
see the three handlers added to `agent_shim/vision_manager.go`), external apps asking questions over the public API.

### Run it from the repo root: "deploy from git" or plain `docker compose` ("sidecar mode")
The repo root `docker-compose.yml` **builds `./core` from source** and runs **Frigate as a second service**. It uses no Docker
socket and no host folders, only named volumes, so tools that refuse those (Gavety "Deploy from GitHub") accept it, and so does any
machine with Docker Compose. In this mode the core does not call `docker`: it writes Frigate's config to a shared volume
(`GAVETY_FRIGATE_CONFIG`), restarts Frigate through Frigate's own API (`POST /api/restart`), and measures / tests camera pictures
with `ffprobe` inside the core image (the Dockerfile's `sidecar` target; the default target is unchanged).
Env switches: `GAVETY_FRIGATE_MODE=sidecar`, `GAVETY_FRIGATE_URL`, `GAVETY_FRIGATE_RTSP`, `GAVETY_FRIGATE_CONFIG`, `GAVETY_FRIGATE_MEDIA`.
Open `http://<machine>:5170`. On a plain Docker host, set `PUBLIC_BIND=0.0.0.0` / `UI_BIND=0.0.0.0` so your GPU PC can reach it.
Limits: Frigate runs on the CPU (no hardware decoding / Coral: they need device access, which deploy-from-git refuses), and
Gavety's deployer publishes only the page port (5170), so the public API ports (5180/5181) are not reachable from other machines there.
**Verified:** Go tests with a fake Frigate and a fake ffprobe (docker is a script that fails if called). **Not verified:** a real
Frigate, real cameras, and Frigate's `/api/restart` on the real image.

## Rollback
Restore `vision_manager.go.bak`, rebuild the agent, `docker rm -f gavety_vision_core`. State files are
untouched by the Docker edition, so the old binary continues with the same cameras.

## Optional one-line edit (not required)
When someone uninstalls the Vision app, the core container is not removed (it is idle, harmless).
To remove it together, in `docker_manager.go` `handleDockerRemove`, inside/after the
`if appID == "vision" && removeVolumes {` block add:
```go
if appID == "vision" { exec.Command("docker", "rm", "-f", "gavety_vision_core").Run() }
```

## Security notes
- The core mounts `/var/run/docker.sock` (root-equivalent). Its API listens on `127.0.0.1` only, needs a bearer
  token (auto-generated by the agent into `/etc/gavety/vision_core_token`, mode 0600) and refuses to start without one.
- Camera passwords stay in `vision_devices.json` (0600) and are never returned by the API.

## What was verified here, and what was NOT

Verified (in the build sandbox):
- Core: `go vet`, `gofmt`, **20 tests, also under `-race` (3 runs) + 1 end-to-end test against the real Python worker (passed)**: auth (401 without/with wrong token), save/edit/delete,
  password never returned and preserved on blank edit, test-connection, two-pass apply writes the *detected* resolution,
  exact `docker run` flags (label, restart, shm, port, mounts), last-camera delete stops Frigate, snapshot path traversal
  blocked, plus all earlier AI tests (zones, N-of-M, cooldown, change gate, circuit breaker, providers).
- Shim: type-checked together with **your whole package**: identical error set to the original `vision_manager.go`
  (the only errors are third-party imports I could not download), and a deliberate break was caught.
- Shim ↔ real core binary over HTTP (fake docker): same 2-message save→apply sequence, list without password,
  test-connection ok/error, settings with drives, delete.
- Worker: 10 tests pass (mock engine, http + queue modes, RT-DETR post-processing, Qwen3-VL thinking-off + old-Ollama retry).
- AI compute / ingest / ask (this branch): Go tests incl. `-race`: time-zone-correct "today", aliases, injection and bad-input rejection, all-or-nothing + repeat-safe ingest (also after restart), key permission + camera scope, wrong model numbers replaced, Ollama **and** OpenAI wire formats against fake servers, tokens never returned. Smoke-tested on the real compiled binary with the Python client and a fake model server.
  **NOT verified:** a real Qwen3-VL / Qwen3 / 27B model, RT-DETR on a real picture, real GPU speed, the new AI tab in a real browser (only its script syntax was checked).

NOT verified (no Docker daemon / network / Pi here):
- Actually running the containers; building the images (`docker build`), arm64 build on a Pi.
- Starting real Frigate from inside the core container, and a real camera/DVR.
- The GitHub Actions workflow itself (YAML is valid; never executed) and pushing to Docker Hub / GHCR.
- Full `go build` of the *agent* with the shim (module proxy blocked here) — use step 2 on your machine as the real test.
- Image names `gavety/…` are placeholders; set your Docker Hub namespace.
- Windows path mapping in step 1 (see note there).

## Updating the core without rebuilding the agent (app catalog)
The Vision entry in `aws/app-catalog.json` can carry the core image:
```json
{ "id": "vision", ..., "companion_image": "deepakdipu/gavety-vision-core:0.1.0" }
```
Two small edits in the agent's `docker_manager.go`:
```go
// 1. in type CatalogApp
CompanionImage string `json:"companion_image,omitempty"`

// 2. in fetchAppCatalog(), right after appCatalogMu.Unlock()
for _, a := range result.Apps {
	if a.ID == "vision" { visionApplyCatalogImage(a.CompanionImage) }
}
```
On each catalog refresh (hourly) the bridge pulls the new image **first**, remembers it in
`/etc/gavety/vision_core_image`, and restarts only the core (Frigate and recordings are not touched).
A failed pull changes nothing and is retried next hour. Without the field, the built-in default is used.
The AWS backend needs no code change: it serves the catalog file as-is.

## Hybrid: the same Vision app on the Pi **and** on any PC (like Jellyfin)
One app, two ways to reach it:

| | On a Gavety box (Pi) | On a PC with Docker |
|---|---|---|
| How you open it | log in to Gavety, then open Vision in the dashboard | open `http://localhost:5170` directly |
| Login | the Gavety login (the agent already enforces it) | **none** by default; optional password |
| Who serves the page | the agent (popup) | the core container itself |
| Camera/Frigate | same core + Frigate containers | same core + Frigate containers |

The standalone page is **off by default** (so nothing changes on a Gavety box). `vision.html` is one file used in both
modes (`core/ui/vision.html`; copy it to the agent's `opt/vision.html`).

**Run on a PC:**
```
cd compose
copy .env.standalone.example .env
docker compose -f docker-compose.standalone.yml up -d
```
Open `http://localhost:5170`, add a camera. Done.

Settings (environment): `GAVETY_UI_ADDR` (turns the page on, e.g. `0.0.0.0:5170`), `GAVETY_UI_PASSWORD` (require a
password), `GAVETY_FRIGATE_URL` (default `http://127.0.0.1:5150`; on a PC use `http://host.docker.internal:5150`),
`GAVETY_UI_ALLOWED_HOSTS` (extra host names, e.g. behind a reverse proxy).

**Open means open.** With no password, anyone who can reach the port can watch and change cameras. So the compose
file publishes it on `127.0.0.1` (this PC only) by default; set `UI_BIND=0.0.0.0` only on a network you trust, and set
`GAVETY_UI_PASSWORD` if others can reach it. Built-in protections even in open mode: browsers on other websites cannot
drive it (custom-header check + host-name check against DNS rebinding), and Frigate's own API (`/api/config` holds the
camera passwords) is never exposed: live view and recordings go through a read-only allow-listed proxy.
Plain HTTP: use a trusted LAN/VPN or put HTTPS in front. Note that Frigate's own port 5150 is published by the core,
exactly as on the Pi, and Frigate has no login of its own.

**Windows note (not verified on a real Docker Desktop):** `DATA_DIR` (default `/srv/gavety`) is a path inside
Docker's Linux VM, so recordings live in Docker's disk image, not on `C:`. Check free space for long retention.
