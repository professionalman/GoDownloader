# Server and API

GoDownloader is a Windows program. The same core can also run as a small web server with the pages in a browser. This page
is for developers and for people who run that server; the Windows program does not open a port and does not use this API.

## Start the server

You need Go (the version in `go.mod`), Node.js 20 and a C compiler.

```bash
cd web && npm ci && npm run build && cd ..
go run ./cmd/server
```

Then open <http://localhost:8080>. While you work on the pages, `cd web && npm run dev` serves them on
<http://localhost:5173>; start the server with `GODOWNLOADER_DEV_MODE=1` for that.

Files and torrents need no other program. qBittorrent and aria2 are optional and must be running if you choose them, for
example `qbittorrent-nox --webui-port=8081` (with its Web UI on) and `aria2c --enable-rpc --rpc-listen-port=6800`.

## Access

The server listens on this PC only and refuses other addresses. It has no user accounts: `GET /api/v1/auth/session` gives a
browser on this PC a session cookie and a CSRF cookie. Send both cookies with every request. Requests that change something
also need the value of the CSRF cookie in the header `X-CSRF-Token`.

## API

### Jobs

| Method | Endpoint | Description |
|---|---|---|
| `POST` | `/api/v1/jobs` | Create a download job |
| `POST` | `/api/v1/jobs/batch` | Submit multiple jobs |
| `POST` | `/api/v1/jobs/bulk` | Bulk pause / resume / cancel / retry / run now / remove from list (files stay) |
| `GET` | `/api/v1/jobs` | List all jobs |
| `GET` | `/api/v1/jobs/{id}` | Get job details |
| `POST` | `/api/v1/jobs/{id}/pause` | Pause a job |
| `POST` | `/api/v1/jobs/{id}/resume` | Resume a job |
| `POST` | `/api/v1/jobs/{id}/retry` | Retry a failed job |
| `POST` | `/api/v1/jobs/{id}/cancel` | Cancel a job |
| `DELETE` | `/api/v1/jobs/{id}` | Delete a job (with optional file removal) |
| `POST` | `/api/v1/jobs/{id}/run-now` | Start a waiting job before the others |
| `PUT` | `/api/v1/jobs/{id}/priority` | Change priority lane |
| `PUT` | `/api/v1/jobs/{id}/link` | Continue a paused or failed download of the built-in engine with another link to the same file: `{"source": "https://…"}` |
| `POST` | `/api/v1/jobs/{id}/checksum` | Compare a finished file with an MD5, SHA-1 or SHA-2 checksum, or with the line for it in a list: `{"checksum": "…"}` |
| `GET` | `/api/v1/jobs/recovery-summary` | What was recovered at the last start |

`POST /api/v1/jobs`, each entry of `inputs` in `POST /api/v1/jobs/batch`, and the batch itself take an optional `engine` for
plain web links: `"native_http"` (built-in) or `"aria2"`. Other names are refused with `INVALID_REQUEST`. Without it, the
settings decide. Videos, torrents, FTP and Google Drive links always use the engine that they need; the field `engine` of the
created job says which one it is. It stays the same for the life of the job. If the engine is aria2, chosen here or
in the settings, and the job would use a proxy that is not HTTP, the job is refused with `INVALID_PROXY_CONFIGURATION`. The same
happens with `system` when Windows has a proxy for the address of the link, or does not say whether it has one. If the proxy
is changed later, the job fails at its next start with the same reason.

### Torrents

| Method | Endpoint | Description |
|---|---|---|
| `POST` | `/api/v1/jobs/torrent` | Upload a `.torrent` file |
| `GET` | `/api/v1/jobs/{id}/torrent/files` | Get torrent file list |
| `POST` | `/api/v1/jobs/{id}/torrent/start` | Set file priorities and start |
| `POST` | `/api/v1/jobs/{id}/stop-seeding` | Stop seeding |
| `POST` | `/api/v1/jobs/{id}/torrent/trackers` | Add trackers to an owned public torrent |
| `PUT` | `/api/v1/jobs/{id}/torrent/seeding-policy` | Update seeding policy |

### Network & Capabilities

| Method | Endpoint | Description |
|---|---|---|
| `PUT` | `/api/v1/jobs/{id}/network` | Update live bandwidth limits |
| `GET` | `/api/v1/capabilities` | What each engine supports, for example pausing, limits and proxy types |
| `POST` | `/api/v1/folders/list` | The files of a folder that is shared on Google Drive |
| `POST` | `/api/v1/capabilities/resolve` | What is possible for one link, or for all links of a batch together: `{"source": "https://…", "engine": "aria2"}`; `engine` is optional. `directLinks` in the answer is the number of links whose engine can be chosen |
| `GET` | `/api/v1/jobs/{id}/capabilities` | What is possible for an existing job in its current state |

### Tracker Subscriptions

| Method | Endpoint | Description |
|---|---|---|
| `GET` | `/api/v1/tracker-sources` | List tracker subscriptions |
| `POST` | `/api/v1/tracker-sources` | Create a tracker subscription |
| `PUT` | `/api/v1/tracker-sources/{id}` | Update a subscription |
| `DELETE` | `/api/v1/tracker-sources/{id}` | Delete a subscription |
| `POST` | `/api/v1/tracker-sources/{id}/refresh` | Refresh one subscription |
| `POST` | `/api/v1/tracker-sources/refresh` | Refresh all enabled subscriptions |

### Media sign-in and tools

| Method | Endpoint | Description |
|---|---|---|
| `GET` / `PUT` | `/api/v1/media-auth` | Read or change how media downloads sign in |
| `POST` / `DELETE` | `/api/v1/media-auth/cookies` | Import or remove a cookie file |
| `GET` | `/api/v1/tools/yt-dlp` | State of yt-dlp |
| `POST` | `/api/v1/tools/yt-dlp/install`, `/update`, `/check-update` | Install, update or check yt-dlp |
| `GET` | `/api/v1/tools/media-dependencies` | State of FFmpeg, FFprobe and the JavaScript runtime |
| `POST` | `/api/v1/tools/components/{name}/install` | Install or update `ffmpeg` or `deno` |

### Media, Categories & Queue

| Method | Endpoint | Description |
|---|---|---|
| `POST` | `/api/v1/jobs/{id}/format` | Select media format |
| `GET` | `/api/v1/categories` | List download categories |
| `POST` | `/api/v1/categories` | Create a category |
| `PUT` | `/api/v1/categories/{id}` | Update a category |
| `DELETE` | `/api/v1/categories/{id}` | Delete a category |
| `GET` | `/api/v1/queue` | Queue snapshot and capacity |
| `PUT` | `/api/v1/queue/reorder` | Reorder jobs within a lane |
| `GET` | `/api/v1/settings` | Get current settings |
| `PUT` | `/api/v1/settings` | Update settings |
| `GET` | `/api/v1/config` | Default download folder of the server |
| `POST` | `/api/v1/open-folder` | Open that folder on the PC of the server |
| `GET` | `/api/v1/sync/snapshot` | Jobs, queue and event position in one answer |
| `GET` | `/api/v1/events` | SSE stream for live updates |

`network.directEngine` and `network.torrentEngine` in the settings choose the engine for new downloads; existing ones keep
theirs. The read-only field `directEngineAutomatic` is the engine that `""` means for web links. `aria2`, also read-only, says
whether aria2 answered the last request and when that was: `{"ready": false, "checkedAt": "…"}`. Reading the settings does not
contact aria2.

| Setting | Values |
|---|---|
| `network.directEngine` | `""` (default: built-in, or `DIRECT_ENGINE`), `"native_http"` (built-in), `"aria2"` |
| `network.torrentEngine` | `""` (automatic), `"torrent"` (built-in), `"qbittorrent"` |
| `downloadHours` | The times at which downloads may run: `{"enabled": true, "from": "23:00", "to": "07:00", "days": [0, 1, 2, 3, 4, 5, 6]}` |

The times are in the time zone of the server. `days` are those on which `from` is, and 0 is Sunday. When `to` is not later than
`from`, it is on the next day. While downloads wait for these times, the queue snapshot gives `waiting_for_hours` as their
`waitingReason`, and `hoursBeginAt`. Outside of the times, the bulk action
`run_now` lets a download ignore them until it is finished. Within the times it only puts the download first.

Automatic means the built-in torrent engine, except when qBittorrent is already used with GoDownloader: a `QBIT_*` variable
is set, a qBittorrent connection is saved, or a torrent in the list was added with qBittorrent. This is checked at the start.
The read-only field `torrentEngineAutomatic` says which one it is now. The built-in torrent engine uses the proxy of the
settings or of the job (HTTP or SOCKS5); qBittorrent uses its own.

---

## Server settings

All settings are optional environment variables. The defaults work for a typical local setup.

<details>
<summary><strong>Core Settings</strong></summary>

| Variable | Default | Description |
|---|---|---|
| `LISTEN_ADDR` | `127.0.0.1:8080` | Server listen address |
| `MAX_CONCURRENT_DOWNLOADS` | `3` | Maximum simultaneous downloads |
| `DOWNLOAD_DIR` | `./downloads` | Default download directory |
| `DATA_DIR` | `./data` | Application data storage |
| `DB_PATH` | `./downloader.db` | Database file (the option `--db <file>` wins) |
| `TEMP_DIR` | `<DATA_DIR>/tmp` | Unfinished downloads |
| `WEB_DIR` | `./web/dist` | Built frontend directory |
| `MIN_FREE_SPACE_BYTES` | `1073741824` | Minimum free disk space reserve (1 GiB) |
| `DEFAULT_CONFLICT_POLICY` | `rename` | Filename conflict policy: `rename`, `overwrite`, `fail` |

</details>

<details>
<summary><strong>Engine Connections</strong></summary>

| Variable | Default | Description |
|---|---|---|
| `DIRECT_ENGINE` | built-in engine | Engine for new direct downloads: `native` or `aria2`; the choice in Settings wins |
| `ARIA2_RPC_URL` | `http://localhost:6800/jsonrpc` | aria2 JSON-RPC endpoint |
| `ARIA2_SECRET` | — | aria2 RPC secret |
| `QBIT_URL` | `http://127.0.0.1:8081` | qBittorrent Web API address |
| `QBIT_USERNAME` | `admin` | qBittorrent username |
| `QBIT_PASSWORD` | — | qBittorrent password |
| `QBIT_TIMEOUT` | `30` | qBittorrent request timeout (seconds) |
| `YTDLP_PATH` | `yt-dlp` | Path to yt-dlp binary |
| `FFMPEG_PATH` | `""` | Path to FFmpeg binary (empty = auto-detect via PATH) |

</details>

<details>
<summary><strong>Network & Security</strong></summary>

| Variable | Default | Description |
|---|---|---|
| `GLOBAL_DOWNLOAD_LIMIT_BYTES_PER_SECOND` | `0` | Global download limit (0 = unlimited) |
| `DEFAULT_TORRENT_DOWNLOAD_LIMIT_BYTES_PER_SECOND` | `0` | Default per-torrent download limit |
| `DEFAULT_TORRENT_UPLOAD_LIMIT_BYTES_PER_SECOND` | `0` | Default per-torrent upload limit |
| `DEFAULT_PROXY_MODE` | `disabled` | `disabled`, `system`, or `custom` |
| `DEFAULT_PROXY_PROTOCOL` | — | `http`, `https`, or `socks5` |
| `DEFAULT_PROXY_HOST` / `DEFAULT_PROXY_PORT` | — | Custom proxy endpoint |
| `DEFAULT_PROXY_USERNAME` / `DEFAULT_PROXY_PASSWORD` | — | Proxy credentials |
| `DEFAULT_NO_PROXY` | — | Comma-separated proxy bypass list |
| `DEFAULT_USER_AGENT` | — | Default User-Agent |
| `V0.7_SETTINGS_ENCRYPTION_KEY` | — | AES-256-GCM key for persisted secrets |
| `MANAGE_QBIT_GLOBAL_NETWORK_SETTINGS` | `false` | Opt-in for managed qBittorrent proxy settings |

</details>

<details>
<summary><strong>Download Tuning</strong></summary>

| Variable | Default | Description |
|---|---|---|
| `DEFAULT_MAX_ATTEMPTS` | `0` | Retry attempts (0 = engine default) |
| `DEFAULT_RETRY_WAIT_SECONDS` | `0` | Wait between retries (0–3600s) |
| `DEFAULT_CONNECT_TIMEOUT_SECONDS` | `0` | Connection timeout (0 = engine default) |
| `DEFAULT_REQUEST_TIMEOUT_SECONDS` | `0` | Request timeout (0 = engine default) |
| `DEFAULT_ARIA2_SPLIT` | `5` | aria2 split count (1–16) |
| `DEFAULT_ARIA2_MAX_CONNECTIONS_PER_SERVER` | `4` | Connections per server for direct downloads (1–16) |
| `DEFAULT_ARIA2_MIN_SPLIT_SIZE_BYTES` | `20971520` | aria2 minimum split size (1 MiB–1 GiB) |
| `DEFAULT_SEEDING_MODE` | `none` | Seeding policy: `none`, `unlimited`, `ratio`, `duration`, `ratio_or_duration` |
| `DEFAULT_SEED_RATIO` | — | Ratio threshold for ratio-based modes |
| `DEFAULT_SEED_TIME_SECONDS` | — | Time threshold for duration-based modes |
| `TRACKER_AUTO_APPLY` | `false` | Auto-apply tracker entries to new public torrents |

</details>
