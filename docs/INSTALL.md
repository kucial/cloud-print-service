# Installation

Cloud Print Service (CPS) is one server plus, optionally, an agent on each PC that has USB
printers. **The server runs standalone**: a single binary and a JSON config file, with the
operator panel built in. No database, no Docker and no Docker Compose are required.

| Component | What it is | Where it runs |
|---|---|---|
| `cps` | the server: API, operator panel (`/ui/`), print queues, printer status | one machine on the same LAN as the printers |
| `cpsctl` | admin CLI (tokens, agents, printers, diagnostics) | anywhere that can reach the server |
| `cps-agent` | makes USB printers on a PC reachable by the server | each packing PC with USB printers |

`dev/docker-compose.yml` is a development mock-up of a site (virtual printers, a demo
business system, two networks). It is not a deployment manifest.

---

## 1. Before you start

### Network

| From | To | Port | Why |
|---|---|---|---|
| business systems, browsers | server | 8080 (configurable) | API and panel |
| server | network printers | 9100 | print data and status |
| server | legacy agent listeners | 19100 and up, one per agent printer | authenticated, encrypted print and status traffic |
| agent PCs | server | 8080 | registration, heartbeats and job queue synchronization |
| server | LAN multicast (mDNS) | 5353/udp | optional printer discovery |

Current agents synchronize their local queues over outbound HTTP(S). No inbound printer ports are required. For legacy listeners restrict incoming traffic to the CPS server.

**Upgrade the server and all agents together.** Drain pending jobs and pause new
submissions during the upgrade. All agent listeners, including direct USB and
local TCP shares, require an authenticated connection. Older versions cannot
interoperate and there is no plaintext fallback. Existing enrolled agents reuse
their saved credential. Use HTTPS for the agent's server URL to protect enrollment,
registration, refresh and heartbeat requests. Connections to physical LAN printers
still use each printer's native protocol.

### Where the server keeps its data

Jobs, issued tokens, agent credentials and edits made in the panel are kept in **one
SQLite file** (`cps.db`), so a restart loses nothing: integrations stay logged in,
agents keep their credentials, queued jobs are sent after the restart, and a job that was
mid-send is never replayed automatically. Interrupted direct Windows spooler submissions
become `failed` with `submission_uncertain: true`; other interrupted direct sends become
`sent_unknown`. Jobs already stored in a Windows agent's local queue are not replayed by
the server: the agent finishes dispatch and reports the outcome when it reconnects.

| Setting | Default | Notes |
|---|---|---|
| `store_driver` | `sqlite` | `memory` keeps nothing across restarts (tests and demos only) |
| `data_path` | `$CPS_DATA_PATH`, else `cps.db` in the working directory | the directory is created if needed; the file is readable by the server's user only |

Live printer status, the list of agents and each printer's font list are not stored:
they come back by themselves within a minute of a restart. Settings saved **on the
printer itself** (label top / left shift, calibration) live in the printer.

Back it up while the server runs with SQLite's online backup (a plain copy of a busy
database may be inconsistent):

```bash
sqlite3 /var/lib/cps/cps.db ".backup '/backups/cps-$(date +%F).db'"
```

To restore, stop the server, put the backup in place as `cps.db` (removing any
`cps.db-wal` / `cps.db-shm` next to it), and start the server.

---

## 2. Install the server

### Download

Each GitHub release (<https://github.com/kucial/cloud-print-service/releases>, tags `v*`)
has `cps-server-<version>-<os>-<arch>` archives with `cps`, `cpsctl` and `config.example.json`, for
Linux, macOS and Windows, plus `SHA256SUMS`. The server image is
`ghcr.io/kucial/cloud-print-service:<version>` (or `:latest`), for linux/amd64 and
linux/arm64; use it in place of `docker build` below. Or build it yourself:

### Build

The server is built from source (Go 1.26 or newer). From the repository root:

```bash
# for the machine you are on
go build -o cps    ./server/cmd/cps
go build -o cpsctl ./server/cmd/cpsctl

# or for a Linux server from any OS — no C toolchain needed
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o cps    ./server/cmd/cps
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o cpsctl ./server/cmd/cpsctl
```

The panel is compiled into `cps`; there is nothing else to copy.

To convert PDFs for receipt, label and PCL printers, install poppler and fonts on the
server too: they are what turns a PDF into dots. PDFs for office printers that take PDF,
and images for every printer, work without them.

```bash
sudo apt install poppler-utils fonts-liberation fonts-wqy-zenhei   # Debian/Ubuntu
brew install poppler                                               # macOS
```

The server logs `PDF conversion available` at start when it finds `pdftoppm`; set
`pdf_tools_dir` in the config if it is not on the PATH. The Docker image includes them.

### Configure

Start from `server/config.example.json`, or from this minimal config:

```json
{
  "addr": ":8080",
  "token_default_ttl": "90d",
  "agent_enroll_ttl": "1d",
  "api_keys": {
    "<generate-an-admin-key>": { "client_id": "ops", "role": "admin" },
    "<generate-a-key-for-erp>": { "client_id": "erp", "role": "client" }
  },
  "printers": [
    {
      "printer_id": "wh1-pack-01",
      "name": "Packing station 1",
      "site": "wh1",
      "driver": "zebra9100",
      "host": "192.168.10.21",
      "port": 9100,
      "enabled": true,
      "paper_size": "100x150mm"
    }
  ],
  "discovery": { "enabled": true, "site": "wh1" },
  "ui": { "enabled": true, "path": "/ui/", "title": "Cloud Print Service" }
}
```

- **Keys:** generate each one with `openssl rand -hex 24`. Never reuse the `dev-key-…`
  values from the examples. Admin keys can do everything; give business systems `client`.
- **Printers:** list network printers here. USB printers are added by agents (section 5),
  not in this file.
- Every other setting has a working default; see `server/internal/config/config.go`.

The server looks for its config in this order: `-config <path>`, then `$CPS_CONFIG`, then
`./config.json`. An invalid config stops the server with a message naming the problem.

#### ZPL preview limits

The business and admin ZPL preview routes share two concurrent slots per server.
If both are busy, CPS returns HTTP 429 (`preview_busy`) with `Retry-After: 1`.
Each preview allows up to 16,384 dots per side and 16,777,216 pixels in total.
CPS rounds each side up after applying the paper size and resolution. A 4×6 inch
label fits at 600 dpi. For larger pages such as A4, use 300 dpi if you receive
HTTP 422 (`invalid_request`) for exceeding the limit.

CPS caches successful previews in memory for five minutes from rendering.
Both routes share a least-recently-used cache of up to 100 results and 16 MiB.
Identical requests from the same client and role share one render when the
effective settings match. A hit reports `X-Render-Duration-Ms: 0`. The key
contains a digest of the ZPL. Rendered images can contain label data, and
responses keep `Cache-Control: no-store` for browsers and proxies.
Replacing the renderer or restarting CPS clears the cache.

For SVG and PDF, the built-in Zebrash backend starts a copy of the running
executable for each preview. This releases the SVG font cache on exit and keeps
PDF font changes local to the request. The service needs permission to execute
its own binary. These renders time out after 25 seconds. PNG runs in process.

#### Custom / CJK fonts for ZPL preview

The built-in ZPL preview renderer (`zebrash`) bundles only Latin/symbol fonts (`0`, `B`,
`GS`, DejaVu Sans Mono). If your ZPL templates reference custom or CJK fonts via `^CW` or
`^A@` (for example `^CW1,E:SIMHEI.TTF`), register local `.ttf` files under `render` so
`POST /api/v1/preview` and the panel's Printing → ZPL preview page can draw them:

```json
"render": {
  "backend": "auto",
  "default_font": "simhei",
  "fonts": [
    {
      "id": "simhei",
      "label": "SimHei",
      "path": "/etc/cps/fonts/SimHei.ttf",
      "printer_names": ["E:SIMHEI.TTF", "E:NOTOSANS.TTF"]
    }
  ]
}
```

- **Format & size:** TrueType `.ttf` only (`.otf`, `.ttc`, and `.fnt` are not supported).
  Fonts are pre-encoded as `:Z64:` `~DU` payloads at startup, so large CJK `.ttf` files
  (> 3 MB) work without hitting `zebrash`'s 3 MB plain-hex `~DU` cap.
- **Matching & fallback:** CPS inspects `^CW` and `^A@` font paths in the ZPL and matches
  each against `printer_names` (case-insensitive; multiple custom fonts on one label are
  resolved independently). Unmatched paths fall back to `render.default_font` if set, and
  emit a warning in the `X-Render-Warnings` response header and server log.
- **Printing** defaults to native ZPL. Set `font_mode` per request to render matching text on the server.

#### Rasterize custom ZPL fonts

**Register each weight separately** in the server's `render.fonts` list. CPS uses the
outlines in the selected TrueType file. It has no `font_weight` option and does not
synthesize bold. Give each file a unique `id` and a distinct ZPL name in `printer_names`.
If two entries share a name, CPS uses the first match.

Keep only entries for licensed files CPS can read, adjust the paths and restart CPS.
In Docker, mount the font directory
read-only with `-v "$PWD/fonts:/etc/cps/fonts:ro"`. On macOS use the
[Arial and Tahoma configuration](../examples/arial-tahoma-macos.json) if those files exist.

```json
{
  "render": {
    "fonts": [
      {"id":"arial","label":"Arial","path":"/etc/cps/fonts/Arial.ttf","printer_names":["E:ARIAL.TTF"]},
      {"id":"arial-bold","label":"Arial Bold","path":"/etc/cps/fonts/Arial Bold.ttf","printer_names":["E:ARIALBD.TTF"]},
      {"id":"tahoma","label":"Tahoma","path":"/etc/cps/fonts/Tahoma.ttf","printer_names":["E:TAHOMA.TTF"]},
      {"id":"tahoma-bold","label":"Tahoma Bold","path":"/etc/cps/fonts/Tahoma Bold.ttf","printer_names":["E:TAHOMABD.TTF"]}
    ]
  }
}
```

**Select the weight in ZPL.** In this `POST /api/v1/jobs` example, the first line uses
Arial and the second uses Arial Bold. The two numbers in `^A@N,36,36` set height and
width in dots. Changing the name to `E:ARIALBD.TTF` selects the bold file.

```json
{
  "printer_id": "wh1-pack-01",
  "external_id": "sample-001",
  "font_mode": "rasterize",
  "zpl": "^XA^CI28^FO60,60^A@N,36,36,E:ARIAL.TTF^FDChina,USA.123^FS^FO60,120^A@N,36,36,E:ARIALBD.TTF^FDChina,USA.123^FS^XZ"
}
```

To compare all four faces, open the [sample ZPL](../examples/arial-tahoma.zpl) in
Preview and select **Rasterize custom fonts**. The sample also shows how
`^CW2,E:TAHOMABD.TTF` assigns Tahoma Bold to `^A2N`. Check the text width before
printing, since a bold line can take more space at the same size.

![Arial and Tahoma in regular and bold at 36 dots](../examples/arial-tahoma-weights.png)

- Both preview endpoints and individual batch items accept the same field.
  Use `?font_mode=rasterize` for raw ZPL. Omit it or set `native` for the default.
  Changing mode requires a new external ID. Preview excludes CPS offsets.
- CPS converts registered, normally oriented `^FO` fields with explicit dot sizes and
  literal `^FD` text into monochrome `^GFA` graphics. Use `^CI28` for UTF-8.
  Built-in fonts, unregistered printer fonts, inline fonts and barcodes stay native.
  The preview fallback never substitutes a font in a print job.
- Unsupported matched fields (including `^FT`, `^TB`, `^FH` and rotation), missing
  glyphs or unavailable configuration fail before queuing. Use standard ZPL delimiters
  and ASCII graphics. Rasterization allows up to 4,096 rasterized rows, 4,096 bytes per field,
  1,024 dots per font dimension and 16 megapixels of work per request. Expanded
  jobs must also fit `max_payload_bytes`.
- Admins can list IDs and display labels with `GET /api/v1/admin/fonts`. The test
  endpoint takes one or two distinct configuration IDs. To print both Arial weights, use
  `POST /api/v1/printers/{printer_id}/test?font_mode=rasterize&font_id=arial&font_id=arial-bold`.
  The panel's **Both (Arial + Tahoma)** option compares `arial` and `tahoma`.
  CPS rejects samples that would overlap the codes.

#### Tune rasterized text

Set `render.rasterize` alongside `render.fonts` in the CPS server configuration and
restart CPS. This example enables 2× sampling for jobs that select rasterization.
The server still sends native ZPL by default.

```json
{
  "render": {
    "rasterize": { "supersampling": 2, "threshold": 128, "hinting": "none" }
  }
}
```

| Setting | Built-in default | Effect |
|---|---|---|
| `supersampling` | `1` | Choose `1`, `2` or `4` samples per axis. CPS averages the coverage of each square before applying the cutoff. At 2× and 4× the source mask consumes 4× and 16× the pixel budget respectively. |
| `threshold` | `128` | A dot prints black when coverage reaches this value (1–255). Lower values darken thin strokes. Higher values lighten them and can erase fine details. |
| `hinting` | `"none"` | `vertical` rounds the baseline and line height to whole dots. `full` also rounds horizontal advances and can change wrapping. Choose `truetype` to run the registered font’s hint instructions on the printer dot grid. |

The printer receives a one-bit graphic at its original dot resolution. This preview
compares 31-dot text at three thresholds with hinting set to `none`.

![Arial and Tahoma at three sampling rates and coverage thresholds](../examples/arial-tahoma-rasterize.png)

To override just the threshold, send this job to `POST /api/v1/jobs`. It inherits
the server's sampling rate and hinting. Overrides apply only to this request.

```json
{
  "printer_id": "wh1-pack-01",
  "external_id": "sample-002",
  "font_mode": "rasterize",
  "rasterize": { "threshold": 110 },
  "zpl": "^XA^FO60,60^A@N,31,31,E:ARIAL.TTF^FDChina,USA.123^FS^XZ"
}
```

- Both preview routes and individual batch items use the same `rasterize` object.
  Use a fresh external ID when changing overrides. Replaying the original request
  after a server configuration change returns the stored job.
- Raw jobs and test labels accept the settings as individual query parameters.
  For example, use `POST /api/v1/jobs/raw?printer_id=wh1-pack-01&external_id=sample-003&font_mode=rasterize&threshold=110`
  or `POST /api/v1/printers/wh1-pack-01/test?font_mode=rasterize&font_id=arial&supersampling=2&hinting=full`.
  The test response reports the effective settings in `label.rasterize`.
- In the panel, enable **Rasterize custom fonts** in Preview or select a custom
  sample in Printer Settings. Leave each control at **Server default** to inherit
  that value. Clear the threshold field to reset it.
- Supplying options in native mode or using an invalid value fails validation.
  For batches, CPS reports failures per item.

#### Try TrueType hinting at small sizes

Select **TrueType instructions** in Preview or Printer Settings, or set
`"hinting":"truetype"` in the server's `render.rasterize` or a request's
`rasterize` object. Use trusted TrueType files registered on the server.
The default remains `none`.

For 6.75 pt Arial at 300 dpi and 100% scale, the nearest whole size is
28 dots (6.75 × 300 ÷ 72 = 28.125). Register Arial under `E:ARIAL.TTF`, then
[preview this request](../examples/arial-truetype-preview.json) without printing.
Set `CPS_URL` to the server base URL and `CPS_TOKEN` to your bearer token.

```sh
curl -fsS "$CPS_URL/api/v1/preview" \
  -H "Authorization: Bearer $CPS_TOKEN" -H 'Content-Type: application/json' \
  --data-binary @examples/arial-truetype-preview.json -o arial.png
```

![Full metric rounding and TrueType instructions at 28 dots, with thresholds 96, 110 and 128](../examples/arial-tahoma-truetype.png)

The [64 × 47 mm comparison label](../examples/arial-tahoma-truetype.zpl) embeds
the 300 dpi samples as graphics. Use native ZPL mode for this file, including
on v0.3.10. The samples use the macOS Arial and Tahoma files and 2× sampling.

Compare `full` and `truetype` with the same font
file, size and threshold. If strokes look thin, try 110 or 96. TrueType instructions
can move outline points and change text widths. Check wrapping before printing.
CPS runs the instructions at 28 dots before supersampling. The effect depends on
the instructions in the file. Windows drivers and Excel may produce different dots.

An unsupported font program or missing glyph fails the request before queuing.
Choose `full` to use metric rounding without the interpreter. When changing
settings on an accepted job, use a new external ID.

#### Align rasterized text

With `font_mode=rasterize`, use [Zebra's `^FB` field block](https://docs.zebra.com/us/en/printers/software/zpl-pg/c-zpl-zpl-commands/r-zpl-fb.html)
after `^FOx,y` and before `^FD`. Each block starts at the specified top-left position.
For example, these fields center and right-align text within the same 600-dot width.

```zpl
^XA^CI28
^FO40,40^A@N,36,36,E:ARIAL.TTF^FB600,1,0,C,0^FDChina,USA.123^FS
^FO40,100^A@N,36,36,E:ARIALBD.TTF^FB600,1,0,R,0^FDChina,USA.123^FS
^XZ
```

The parameters are `^FBwidth,maxLines,spacing,alignment,indent`. Width is required
(1–16,384 dots). The defaults are one line, zero extra spacing, left alignment and
zero indent. Use `L` for left, `C` for center, `R` for right or `J` to distribute
space between words. The last justified line stays left-aligned.

For multiple lines, set a higher line limit. CPS wraps at spaces and splits long
identifiers at character boundaries without inserting hyphens. Use `\&` in ZPL
(`\\&` in a JSON string) for a forced break. Spacing adjusts the font's line height
in dots. Indent moves the left edge of the second and later lines inward.
CPS returns HTTP 422 if the text needs more lines than allowed or a glyph cannot fit.
The same rules apply to registered `^CW` aliases. Omit `^FB` for the original
single-line placement.

[Download the ZPL for all four alignments](../examples/arial-tahoma-alignment.zpl)

![Arial and Tahoma showing left, center, right and justified text](../examples/arial-tahoma-alignment.png)

### Run it as a service (Linux, systemd)

```bash
sudo useradd --system --no-create-home cps
sudo install -m 755 cps cpsctl /usr/local/bin/
sudo install -d -m 750 -o cps /etc/cps /var/lib/cps
sudo install -m 640 -o cps config.json /etc/cps/config.json
```

`/etc/systemd/system/cps.service`:

```ini
[Unit]
Description=Cloud Print Service
After=network-online.target
Wants=network-online.target

[Service]
User=cps
Environment=CPS_DATA_PATH=/var/lib/cps/cps.db
ExecStart=/usr/local/bin/cps -config /etc/cps/config.json
Restart=on-failure
RestartSec=3

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now cps
journalctl -u cps -f        # logs are JSON lines on stdout
```

On Windows or macOS, run `cps -config config.json` directly, or under your usual service
manager.

### Or run it in Docker

One container is enough; Compose is not needed.

```bash
docker build -f server/Dockerfile -t cps .
docker run -d --name cps --restart unless-stopped \
  -p 8080:8080 \
  -v "$PWD/config.json:/etc/cps/config.json:ro" \
  -v cps-data:/var/lib/cps \
  cps
```

The image keeps its database in `/var/lib/cps`; the `cps-data` volume is what keeps it
when the container is replaced. Without a volume, upgrading the container loses jobs,
tokens and agent credentials.

The container runs as a non-root user (uid 10001), so the mounted config must be
readable by it (e.g. `chmod 644 config.json`, or `chown 10001` it).

For **printer discovery** (mDNS), the container must see the printer LAN's multicast
traffic: on Linux use `--network host` instead of `-p 8080:8080`. Without discovery, the
bridge network is fine.

### HTTPS

`cps` serves plain HTTP. For HTTPS, put a reverse proxy in front and keep `cps` on the
LAN. The panel uses a live event stream (`/api/v1/events`), so the proxy must not buffer
responses. With Caddy:

```
print.example.com {
    reverse_proxy 127.0.0.1:8080 {
        flush_interval -1
    }
}
```

With nginx, add `proxy_buffering off;` and `proxy_read_timeout 1h;` to the location.

### Check it

```bash
curl http://<server>:8080/healthz                 # 200 OK
export CPSCTL_URL=http://<server>:8080 CPSCTL_ADMIN_KEY=<your-admin-key>
cpsctl status                                     # service ready, N printers
cpsctl printers                                   # every printer, usable or not and why
```

Open `http://<server>:8080/ui/` and log in with the admin key.

---

## 3. Add network printers

Either declare them in `config.json` (section 2), or let discovery find them: printers
that advertise over mDNS appear under **Discovery** in the panel, and `cpsctl discover
adopt <device-key> --printer-id wh1-pack-02 --site wh1` adds one. Adopted printers are
not stored yet: after a restart they are listed as discovery candidates again (adopting
one again restores its panel edits). To keep a printer permanently, put it in the config.

Zebra printers must be in **ZPL mode** to report status. Check one with:

```bash
cpsctl diag wh1-pack-01      # what the printer says about itself, plus any mismatches
cpsctl test wh1-pack-01      # prints an alignment label sized to its media
```

### Receipt and office printers

The `driver` says how CPS talks to a printer; its kind and the formats it takes follow
from it, and are learned from the printer where it can say.

| printer | `driver` | port | status from | takes as is |
|---|---|---|---|---|
| Zebra and ZPL label printers | `zebra9100` | 9100 | `~HS` | ZPL |
| ESC/POS receipt printers (Epson TM, Xprinter, …) | `escpos9100` | 9100 | DLE EOT | ESC/POS |
| office printers with IPP (most network laser/inkjet) | `ipp` | 631 | IPP printer state and the job's own state | what the printer reports (PDF, JPEG, URF, …) |
| office printers on JetDirect | `pdl9100` | 9100 | PJL | what PJL reports (PCL, PostScript) |
| Epson inkjets without IPP (EcoTank L-series, Expression) | `escpr9100` | 9100 | reachability only | ESC/P-R (CPS renders PDF/PNG/JPEG to it, in colour at 360 dpi, on A4) |

```json
{ "printer_id": "wh1-desk-01", "name": "Front desk", "driver": "escpos9100",
  "host": "192.168.10.40", "media_width_mm": 80, "enabled": true },
{ "printer_id": "hq-office-01", "name": "Office 3F", "driver": "ipp",
  "host": "192.168.10.60", "path": "ipp/print", "enabled": true }
```

- Prefer `ipp` for an office printer that has it: copies go as a job attribute, and a
  job is confirmed by the printer's own record of it, not by watching its status.
- Discovery finds IPP printers (`_ipp._tcp`) and JetDirect printers that advertise their
  languages; receipt printers rarely advertise, so declare them.
- `formats` can be declared to keep a printer to fewer formats than it reports.
- Receipt printers: set `media_width_mm` to 58 or 80. It sets the test page's columns and
  how wide converted images print.
- Calibration, offsets, fonts and `diag` are label-printer tools; for other printers the
  panel hides them and the API answers 409.

---

## 4. Credentials for business systems

Issue each business system its own token, and give it to that system once, in the panel
under **Tokens** or with `cpsctl`:

```bash
cpsctl token issue --client-id wms --ttl 365d     # the secret is shown once
cpsctl token list                                 # who has access, last used
cpsctl token rotate <token-id>                    # replace a leaked or expiring one
cpsctl token revoke <token-id>
```

Tokens are stored (as hashes) in the server's database, so they survive restarts. Keep
the `api_keys` in `config.json` for administrators and break-glass access.

In **Print jobs**, administrators see jobs from every submitting client, including
operator test prints. Use the client filter to select ERP, WMS or another system.
Search and filters cover the entire retained history. Each page shows up to 50 jobs.
Open a row’s attempt history to inspect delivery. Business accounts can see
only their own jobs. Cancellation permissions are unchanged.

For the same admin view over HTTP, use `GET /api/v1/jobs?scope=visible`.
Filter with `client_id`, `printer_id`, `state` or `q`. To fetch older jobs, pass
the returned `next_before` value as `before` and keep the same filters. The final
page omits `next_before`. Use `GET /api/v1/jobs/{job_id}/attempts?scope=visible`
for the delivery log. Omitting `scope` keeps both calls client-specific.

The **Tokens** panel and `cpsctl token list` show two counters per credential.
**API requests** include heartbeats and queue polls, even while printers are idle.
**Print jobs** count new jobs submitted by a business token (including test prints)
or dispatches authorized for an agent token. Each new batch item counts once.
Retries of the same job and extra copies do not increase the job count.
The same job can appear under both the submitting token and the agent token,
so do not add those totals together. Check the job state for evidence of printing.
Job counts start at zero on upgrade or token rotation. Earlier activity is unavailable.

The panel and CLI include the latest request counts and last-use times on refresh.
CPS saves these statistics to SQLite every 60 seconds and on graceful shutdown.
An abrupt stop can lose updates since the last successful save. If a save fails,
CPS logs a warning and retries the pending counts on the next flush. Print job
counts still update immediately.

The API is described at `http://<server>:8080/docs/` (OpenAPI at `/openapi.yaml`).

---

## 5. Install the agent (USB printers)

Get `cps-agent` from a release: on GitHub, every `v*` release carries
`cps-agent-<version>-<os>-<arch>` archives for Windows and Linux, the two ASUS router
packages, and `vprint-<version>-<os>-<arch>` (`vprint` + `zplpng`), with `SHA256SUMS`. On the Gitea mirror, a tag like `agent-v0.2.0` publishes the
agent files the same way. A manual run of either release workflow leaves the files as a
workflow artifact. All of them are built by `packaging/release.sh`.

The agent serves label, receipt and office printers. On Linux and routers it uses direct USB
mode and tells printers apart by the
printer's USB device id (maker, model, command set): a Zebra is confirmed with `~HI`, a
receipt printer (ESC/POS) and an office printer (PCL/PostScript) are asked in their own
language. Each appears on the server with its driver, kind and formats. Host-based
inkjets that need a vendor driver to render pages cannot be served. Every agent platform stores jobs in a local queue first, then dispatches through its selected
backend. Windows spooler and direct USB use the same physical-printer selection model.

On the server side, each agent needs a one-time enrollment token. In the panel, **Devices → Edge agents →
Enroll agent** makes one and shows the command for each kind of host; or with `cpsctl`:

```bash
cpsctl agent enroll --ttl 24h
```

Set the agent ID and optional site on the device during setup. The default ID is
the device hostname. Choose a unique ID if more than one device shares that name.

The panel sends `POST /api/v1/admin/agents/enroll` with `{}`. The agent spends the
one-time token on that endpoint with its ID or hostname and receives a bootstrap
token for that ID. Its first registration exchanges that token for a long-lived
credential (default 365 days). Once enrolled, `cps-agent` checks its remaining lifetime via
`GET /api/v1/auth/me` and automatically refreshes the credential when under 30 days remain
(`POST /api/v1/agents/token/refresh`, atomic save to `agent.json`, then
`POST /api/v1/agents/token/ack` to retire the old token), so active hosts never need manual
re-enrollment. Without `--ttl`, the one-time enrollment token defaults to `1d` (configurable
via `agent_enroll_ttl` in `config.json`).

### Queue polling

Select **Queue polling** in the agent settings or `cps-agent -setup`, or set
`"queue_polling": "balanced"` in `agent.json` and restart the agent. The preset
applies to each printer on that agent. Changing it does not require re-enrollment.

- **Balanced** (`balanced`) waits up to 1 second between idle polls. This is the default for new and existing configurations without a preset.
- **Responsive** (`responsive`) waits up to 500 ms between idle polls. Choose it when reducing the wait for the first job matters more than idle request volume.

Both presets wait 100 ms after queue progress and gradually slow down while idle.
The heartbeat interval stays independent. See [queue timing](AGENT-QUEUE.md#delivery-and-recovery).

### Windows deployment options

On Windows there are two ways to run it. Pick one per PC: both would compete for the
same printer.

| | desktop app (`cps-agent-gui.exe`) | service (`cps-agent.exe -install`) |
|---|---|---|
| set up with | a page: server address and token | an Administrator command prompt |
| runs | while someone is signed in (optional start at login) | from boot, signed in or not |
| shows status | tray icon and a status page | `agent.log`, `cpsctl agent list` |
| suits | a packing desk with one regular user | shared or unattended PCs |

### Windows: local queue and backend

The CLI and desktop app ask for the backend first, then show physical printers by model.
Choose the printers to connect to CPS. Set paper size and DPI on the server.

- **`spooler` (default)** reads installed printer and connected USB interface metadata.
  The agent never opens a USB device or requests an IEEE-1284 ID in this mode. Windows
  must have a unique USB association for the printer. If prompted, choose the RAW language
  the **printer** supports. Choose `skip` in the CLI or deselect the printer in the desktop
  app if unsure. A Windows driver alone cannot make the printer understand a RAW language.
  Successful submission reports `spooled`. To see [Windows queue updates](AGENT-QUEUE.md#track-a-windows-job),
  upgrade the server and Windows agent. Open **Jobs → Job details** to check the last
  observation and record the outcome after verifying the queue and physical output.
- **`direct_usb`** reads IEEE-1284 IDs from eligible USB printers and requires a recognized
  profile. It bypasses Windows print queues. A complete write followed by a fresh
  `printing → idle` transition can report `printed`.
- **PL-2305 USB-to-parallel adapters (`067B:2305`)** require `spooler`. A device ID request
  has been observed to stall printing on this adapter. Direct USB skips it before opening it.
  Avoid running separate USB ID probes.

Both backends rescan every 30 seconds. Neither switches to the other when discovery fails.
See [agent configuration](AGENT-QUEUE.md#choose-the-backend) for `printers` and `printer_formats`.
Legacy `windows_queues` entries are ignored.

### Windows: service

Already installed? Follow [Upgrade the Windows service](#upgrade-the-windows-service).

1. Copy `cps-agent.exe` to the PC, for example `C:\Program Files\cps-agent\`.
2. Open a **Command Prompt as Administrator** in the agent folder. Enter the server, site,
   agent ID and one-time token when prompted. Press Enter to keep the hostname and skip the site.

   ```bat
   cps-agent.exe -setup -install -config "%ProgramData%\cps-agent\agent.json"
   ```

3. Check the selected printers in the panel. `cpsctl agent list` shows the last heartbeat.

To edit an existing configuration, run the same command without `-install`. Setup saves
and exits without opening the local queue. Restart the service to apply changes.
For unattended installation, start from the [spooler example](../examples/agent-windows-spooler.example.json)
and supply `-enroll "<token>" -install` with the same `-config` path.

### Linux

The agent uses the kernel's USB printer devices (`/dev/usb/lp0`, …).

Interactive setup lists USB printers by their IEEE-1284 metadata. Enter the server, site,
agent ID and one-time token when prompted. Setup saves your selection and exits.

```bash
sudo useradd --system --groups lp --no-create-home cps-agent
sudo install -m 755 cps-agent /usr/local/bin/
sudo install -d -m 700 -o cps-agent /etc/cps-agent
sudo -u cps-agent cps-agent -setup -config /etc/cps-agent/agent.json
```

`/etc/systemd/system/cps-agent.service`:

```ini
[Unit]
Description=Cloud Print Service agent
After=network-online.target
Wants=network-online.target

[Service]
User=cps-agent
ExecStart=/usr/local/bin/cps-agent -config /etc/cps-agent/agent.json
Restart=always
RestartSec=30

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl enable --now cps-agent
```

### ASUS router with koolshare firmware

On an ASUS router running koolshare firmware (official-mod or Merlin-mod) on the
hnd/axhnd/axhnd.675x platform, such as the TUF-AX3000 or RT-AX86U, the agent installs
from the software center and is configured on its own page. It serves the USB printer
plugged into the router.

1. Get `cpsagent-<version>-koolshare.tar.gz` from the release, or build it yourself:
   `packaging/koolshare/build.sh` writes `dist/cpsagent.tar.gz`. Don't rename the file,
   except after the first `-`: the software center takes the plugin name (`cpsagent`)
   from the part before it.
2. Software Center → Offline install: upload the file and install.
3. Open **Cloud Print Agent** in the software center. Fill in the server URL and the
   enrollment token, plus the agent ID (default: the router's host name) and the site,
   switch it on and press **Apply**. The server takes the agent ID from this page,
   not from `cpsctl agent enroll --id`.
4. The page shows the enrollment, the USB printers found and the log. The printer appears
   in the panel within about 30 seconds.

Turn off the router's own printer server (USB Application → Network Printer Server):
it keeps the USB printer open, and the page warns while it is running.

The agent advertises the router's LAN address unless the page sets another one. When no
printer is found it retries every 30 seconds, so a printer plugged in later is picked up.

| | |
|---|---|
| config and credential | `/koolshare/configs/cpsagent/agent.json` (on the jffs partition, survives reboots) |
| log | in RAM, `/tmp/upload/cpsagent_log.txt` (shown on the page, kept under 256 KB) |
| started by | the software center on boot (`/koolshare/init.d/S99cpsagent.sh`) |
| re-enroll | enter a new token and Apply; if it fails, the previous enrollment is kept |
| remove | uninstall it in the software center; this also deletes the credential |

### ASUS router or AiMesh node without koolshare

An AiMesh node has no software center (and no admin page of its own), and a router may
run stock or Merlin firmware without koolshare. There, use `cps-agent-asuswrt.tar.gz`
(from the release, or `packaging/asuswrt/build.sh`) over SSH:

```sh
# copy the file to the device's /tmp first (scp)
tar -xzf /tmp/cps-agent-asuswrt.tar.gz -C /jffs
/jffs/cps-agent/cps-agent.sh enroll http://<server>:8080 <token> <site> <agent-id>
/jffs/cps-agent/cps-agent.sh status
```

`cps-agent.sh` also takes `start`, `stop`, `restart`, `log` and `uninstall`. On
Asuswrt-Merlin, `cps-agent.sh autostart on` starts the agent on boot from
`/jffs/scripts/services-start` (and turns on JFFS custom scripts). Stock firmware runs
nothing from `/jffs` on boot: start it by hand after a reboot.

A node gets its address from the main router: reserve a fixed IP for it there, since the
server dials that address. To advertise another address or port, put `HOST=...` or
`BASE_PORT=...` in `/jffs/cps-agent/settings`. The log is `/tmp/cps-agent.log`.

### macOS

Only for development: macOS has no kernel USB printer device, so build the agent with
libusb (`brew install libusb`, then `go build -tags usb_libusb ./agent/cmd/cps-agent`).

---

## 6. Upgrading

- **Server:** back up the SQLite database first (section 1), replace the binary (or pull
  the new image while keeping the `cps-data` volume), and restart. Hard-refresh `/ui/` once
  so the browser picks up the new embedded panel bundle.
- **Agent (Windows service)** — [Upgrade the Windows service](#upgrade-the-windows-service)
  with the existing credential and local queue.
- **Agent (Windows desktop GUI):** right-click the tray icon → **Quit**, replace
  `cps-agent-gui.exe`, and double-click it to start again.
- **Agent (Linux / ASUS router):** replace `cps-agent`, then restart the systemd unit
  (`sudo systemctl restart cps-agent`) or router script; `agent.json` is reused as is.

### Upgrade the Windows service

For a PC already running `cps-agent` as a service, run the **new** `cps-agent.exe`
with `-install` and the **existing** `-config` path. Windows runs the executable
in that location on every start. The command updates and restarts the service.
There is no need to uninstall, run setup or request a new enrollment token.

1. **Prepare the PC.** Pause new submissions to its printers. Let pending jobs
   finish, including jobs in the Windows print queue. Keep the desktop app closed.
   Open **Command Prompt (cmd.exe) as Administrator** and inspect the service.

   ```bat
   sc.exe qc cps-agent
   ```

   Record the old executable and the path following `-config` in `BINARY_PATH_NAME`.
   Keep that `agent.json` and its adjacent `queue` directory in place. The file
   contains the credential. If the service is missing, check the
   [first installation steps](#windows-service) before continuing.

2. **Install from a permanent folder.** Extract the matching Windows agent ZIP
   from [Releases](https://github.com/kucial/cloud-print-service/releases) to a
   new folder under `C:\Program Files\cps-agent` that only administrators can
   modify. Keep the previous version for rollback. Open the elevated prompt in
   the new folder. Verify the version, then run the upgrade. Replace the default
   config path below if step 1 showed a different one.

   ```bat
   .\cps-agent.exe -version
   .\cps-agent.exe -install -config "%ProgramData%\cps-agent\agent.json"
   ```

   Expect `service updated and restarted`. Keep the new folder in place.
   If reusing the **same executable path**, stop the service with
   `net stop cps-agent`, wait for it to stop, save a copy of the old executable,
   replace it and run the same `-install` command.

3. **Verify before resuming submissions.** Check the executable and config paths
   again and look for `RUNNING` in the service state.

   ```bat
   sc.exe qc cps-agent
   sc.exe query cps-agent
   ```

   In **Devices → Edge agents** or with `cpsctl agent list`, confirm the new version,
   a fresh heartbeat and the expected printer count. If the agent stays offline,
   check `agent.log` beside `agent.json` for a recent `registered with server`
   entry or an error.

**Rollback.** If the installer reports an error, check the service path and state
first. The installer attempts to restore the previous service configuration if
the update fails. To switch back manually, run the previous executable with
`-install` and the same `-config` path. For a same-folder upgrade, stop the
service before restoring the old executable. Repeat the checks in step 3.
Keep the queue intact and check physical output before resubmitting any
`sent_unknown` job.

---

## 7. Troubleshooting

| Symptom | Likely cause | What to do |
|---|---|---|
| Printer stays *not usable*, state `unknown` | the printer does not answer status queries | set it to ZPL mode; run `cpsctl diag <printer-id>` |
| Agent logs `no local printers found` | no USB printer seen, a Zebra not in ZPL mode, or a printer whose device id does not say what it is | check the USB cable and driver; the log line names any printer that did not identify itself, with its device id |
| Agent registered, printer *not usable* | heartbeats stopped, queue sync failed, or no USB printer found in `direct_usb` mode | `cpsctl agent list` for the last heartbeat; check the server URL and outbound connectivity on Windows, and check the agent log for backend startup errors |
| Agent will not start or enroll: `windows_backend` error | unknown backend | set `windows_backend` to `spooler` or `direct_usb` and select a discovered printer |
| Agent gets 401 | its credential was revoked, or the server's database was replaced or lost (e.g. `store_driver: "memory"` restart) | in the desktop app, click **Re-enroll…** or **Reset credential** on the 401 banner; for the CLI/service, re-enroll with a new token |
| Server will not start: `cannot open the data store` | `data_path` is not writable by the server's user | fix the directory's owner, or point `data_path` / `CPS_DATA_PATH` elsewhere |
| Labels print shifted or clipped | the printer's offset or calibration | print `cpsctl test <printer-id>`; adjust *label top* / *left shift* in the panel's Edit tab, or calibrate |
| Chinese prints as blanks or boxes | the font is not on the printer | the printer's fonts are listed in the panel's Info tab and in the API as `available_fonts` |
| Job refused: `format_not_supported` | the printer cannot take that format and CPS cannot convert it (ZPL to a receipt printer, PCL to IPP) | send PDF or PNG, or the printer's own language; the printer's `formats` lists what it takes |
| Job refused: `pdf_conversion_unavailable` | the PDF needs converting and the server has no poppler | install `poppler-utils` (section 2) or use the Docker image |
| Converted PDF prints without text | the PDF does not embed its fonts and the server has none to stand in | install `fonts-liberation` (and `fonts-wqy-zenhei` for Chinese) |
| Receipt or office printer shows state `unknown` | it prints but does not report status (no PJL, or a write-only USB interface) | expect `sent_unknown` without evidence of completion. Check the output before resolving. ESC/POS ready status alone also gives `sent_unknown` |

Day-to-day operations are in [RUNBOOK.md](RUNBOOK.md).


## Outbound agent local queue

Every agent uses a persistent local queue before dispatching through its configured backend. Agent-managed printers use one outbound HTTP(S) connection to the server and no inbound printer listener. See [agent queue setup and cancellation](AGENT-QUEUE.md) for buffering, cancellation and recovery.
