# Changelog

All notable changes to Cloud Print Service (CPS) are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [v0.3.11] - 2026-12-29

### Added
- [TrueType instruction hinting](docs/INSTALL.md#try-truetype-hinting-at-small-sizes) for registered ZPL fonts. Select `hinting: "truetype"` in rasterization settings to fit glyph outlines to printer dots before supersampling.

## [v0.3.10] - 2026-12-29

### Added
- [Custom font rasterization](docs/INSTALL.md#tune-rasterized-text) supports server defaults and per-request overrides for supersampling, threshold and metric hinting. Preview and printer test panels expose the same controls.
- Rasterized ZPL text supports left, center, right and justified alignment with `^FB`, including wrapped lines, line spacing and hanging indents. See the [alignment example](examples/arial-tahoma-alignment.zpl).

## [v0.3.9] - 2026-12-29

### Added
- The Windows agent tracks [spooled jobs](docs/AGENT-QUEUE.md#track-a-windows-job) for up to 24 hours. Upgrade the server and agent to see queue updates in Job details, the API (`spooler_status` and `spooler_updated_at`) and the `job.spooler` event stream.
- Operators can resolve a `spooled` job as `printed` or `failed` after checking the Windows queue and physical output. A queue update alone never confirms printing or triggers a retry.
- The setup guide and [ZPL examples](examples/arial-tahoma.zpl) show how to register and select regular and bold Arial and Tahoma fonts.

## [v0.3.8] - 2026-12-28

### Added
- ZPL jobs and previews support `font_mode=rasterize` for registered custom fonts. Printer settings offer individual Arial and Tahoma samples or a comparison on one label.

### Changed
- The alignment label starts with the printer name and centers a smaller QR code above the Code 128 barcode.
- The alignment label omits the standard Zebra font grid. Selected custom fonts show `China,USA.123` below the codes.

### Fixed
- The admin panel now shows jobs and delivery attempts from all submitting clients. Operators can filter by system, search older jobs and page through history. Business accounts remain isolated.
- ZPL alignment labels explicitly select Code 128 C and center the eight digits below the bars. This keeps the barcode inside the border and the digits clear of the font samples on printers with different barcode defaults.

## [v0.3.7] - 2026-12-28

### Added
- ZPL alignment labels show the configured CPS offsets in millimeters and samples of built-in fonts and symbols. The [64 × 47 mm example](examples/cps-alignment-64x47-300dpi-zero.zpl) uses 300 dpi and zero offsets.

### Changed
- The alignment label uses a smaller heading and more space between printer details. When CPS cannot select a Chinese font, the reason stays in the test response and the label uses the space for more samples.
- CPS limits preview memory use and caches rendered labels per client. The virtual printer limits gallery memory while keeping saved images available on disk.
- The Windows agent guide and release package now cover service upgrades and rollback.

### Fixed
- The alignment label sets the barcode height before drawing the QR code to prevent overlap with Code 128. It reserves a quiet zone on both sides of the bars.

## [v0.3.6] - 2026-12-23

### Changed
- Agent queue polling now offers Balanced (default) and Responsive presets. Both wait 100 ms after queue progress. Empty polls back off to 1 second or 500 ms respectively. The 3-second delay after sync errors is unchanged.
- Choose a preset in the agent settings, via `cps-agent -setup`, or with `queue_polling` in `agent.json`. Existing installations default to Balanced and keep their credentials.

## [v0.3.5] - 2026-12-23

### Changed
- CPS batches API request counts and last-use timestamps every minute and saves them on graceful shutdown. The panel and CLI include pending counts. Print job counts still update immediately.
- If a database write fails, CPS retries the pending statistics on the next flush. An abrupt stop can lose request statistics since the last successful save.

## [v0.3.4] - 2026-12-23

### Added
- The Tokens panel and `cpsctl token list` show API requests and print jobs separately. The admin token list API exposes the new `print_jobs` counter.
- Business tokens count newly accepted jobs. Agent tokens count dispatch authorizations. Heartbeats and idle polls only increase the API request count. Check job status for print results.
- Existing SQLite installations keep their tokens and API request counts. Job counts start at zero on upgrade, with no manual database migration.

## [v0.3.3] - 2026-12-22

### Added
- The admin panel and `cpsctl` can issue a one-time enrollment token before the operator chooses an agent ID and optional site on the device.
- Interactive setup lists physical printers on Windows, Linux and macOS. Windows packages include `usbmonitor.ps1` for passive diagnostics.

### Fixed
- Windows spooler discovery uses Windows metadata without opening USB devices. Direct USB skips PL-2305 adapters to avoid stalling printing during device ID requests.
- Dynamic Print Monitor can match a unique connected USBPRINT interface even when the USB Monitor cache is absent. Conflicting mappings remain blocked.
- Setup recognizes the ZDesigner 105SL 300DPI driver as ZPL. Discovery and enrollment were verified with a PL-2305 adapter. Physical printing remains unverified.
- Running `cps-agent -setup` alone now exits after saving the configuration, avoiding contention with a running agent's local queue.

## [v0.3.2] - 2026-12-21

### Breaking Changes
- Windows agent configuration no longer accepts `windows_queues`. Existing config files ignore the obsolete field, while panel requests containing it are rejected. Select physical printers with `printers`; Windows spooler routes stay private.

### Added
- `cps-agent -setup` provides an interactive Windows CLI setup. It displays discovered printer models, maps selected printers to spooler queues, prompts for native formats, and supports direct USB setup.
- Every agent platform now has a durable local queue, including local TCP-share backends.

### Fixed
- Windows startup and the native settings panel discover physical printers automatically and keep spooler routes private.
- Physical printer selection consistently controls which agent printers register with the server.

## [v0.3.1] - 2026-12-21

### Added
- `cps-agent -setup` provides an interactive Windows CLI setup. It displays discovered printer models, maps selected printers to spooler queues, prompts for native formats, and supports direct USB setup.

### Fixed
- Windows startup and the native settings panel preserve explicit spooler queues and an existing `direct_usb` backend.
- Queue discovery falls back to installed queues when Windows cannot expose a USB model or a model match is unavailable.

## [v0.3.0] - 2026-12-19

### Breaking Changes
- Windows agents now persist every job in a local SQLite queue and ignore the legacy `local_queue` setting. Drain pending jobs and upgrade the server before the agents.
- For direct USB printing, set `"windows_backend": "direct_usb"`. Agents with configured `windows_queues` default to `spooler`. Changing the backend or queue names changes printer IDs, so update affected clients. See the [Windows setup guide](docs/INSTALL.md#windows-local-queue-and-backend).

### Added
- Windows agents pull jobs over a shared outbound connection. Administrators can inspect the local queue, cancel pending jobs, and review Windows spooler receipts in the panel.
- Windows queues can advertise both ZPL and EPL, along with media size and DPI. Test labels support either language.
- The admin panel groups pages into five sections and includes a bilingual setup and upgrade guide. Existing page links still work.

### Fixed
- Agents reconcile outstanding jobs after reconnecting, even when a USB printer is offline. Uncertain submissions are never automatically replayed.
- USB status checks no longer interrupt paused print streams. Failed Windows service upgrades restore the previous settings.

## [v0.2.0] - 2026-12-15

### Breaking Changes
- **Authenticated encrypted agent sockets**: Upgrade `cps` and `cps-agent` together. Agent printer connections now require authenticated encryption and reject plaintext traffic.

### Added
- **Windows RAW spooler queue support** (`winspool`): `cps-agent` can now serve either direct USB printers or named Windows RAW print queues, recording spooler acceptance separately from physical print confirmation and preventing uncertain submissions from being replayed.
- `docs/WINDOWS-AGENT-AUDIT.md`: audit of Windows agent USB/spooler behavior and security model.

### Changed
- **Stricter automatic print confirmation**: automatic `printed` confirmation now requires a completed printer job record or a `printing` → `idle` transition; unconfirmed direct jobs remain `sent_unknown` for manual review.

### Fixed
- `cps-agent`: prevent live heartbeat status checks and periodic USB rescans from blocking or interrupting active USB print jobs (release `a.mu` before USB I/O, prioritize print jobs by preempting in-flight heartbeat probes, skip already-served USB handles during rescans, and honor context deadlines in `usb.query`).
- `cps-agent` (Windows): run periodic USB discovery asynchronously, bound stalled `CancelIoEx`/`GetOverlappedResult` waits with safe detached cleanup (`activePorts`), and require a readable IEEE-1284 ID (`MFG`/`MDL`/`CMD`) before sending `~HI` during Windows discovery.

## [v0.1.9] - 2026-12-14

### Added
- `cps-agent`: USB `~HI` probe retry (up to 3 attempts with 1s backoff) and periodic 30s background USB rescan to pick up newly powered-on or newly plugged-in printers without disturbing active ones.
- `cps-agent`: idempotent Windows `-install` (stops, updates binary/config path and firewall rule, and restarts an existing service in place without needing `-uninstall`) and CLI `-server` flag.
- Runtime 10 MB log rotation in both `cps` (`log_file`) and `cps-agent` (`agent.log`).

### Fixed
- `cps-agent`: Windows `-uninstall` waits for SCM to stop and remove the service entry (preventing `ERROR_SERVICE_MARKED_FOR_DELETE`); `-install` resolves `-config` to an absolute path and rolls back on start failure.
- `cps-agent`: write CRLF (`\r\n`) line endings to `agent.log` on Windows for Windows 7 Notepad compatibility, and fix concurrent `Write`/`Flush` race in `nonBlockingWriter`.

## [v0.1.8] - 2026-12-14

### Added
- `cps-agent` desktop GUI: distinct **Credential rejected (401)** (`auth_error`) phase, red status banner with actionable hint, **Re-enroll…** shortcut, and **Reset credential** (`POST /api/reset`) action to clear a stale token while preserving server/site/agent settings.

### Fixed
- `fleet`: prevent delayed background status probes (`p.probe`) from overwriting newer `ObservedAt` status observations from `ApplyStatus` (eliminating a race in `TestTogglePrinterEnabled`).
- `cps-agent`: flush buffered CLI logs before `os.Exit` so `-enroll` and startup errors are never dropped silently, and log failed panel enrollment attempts to `agent.log` / Recent log.

## [v0.1.7] - 2026-12-11

### Added
- Server-side custom/CJK TrueType (`.ttf`) font loading for ZPL previews via `render.fonts` and `render.default_font` in server config. Pre-encodes `.ttf` files as `:Z64:` `~DU` payloads at startup so fonts larger than 3 MB bypass `zebrash`'s 3 MB plain-hex cap, automatically matches `^CW`/`^A@` printer font names (including multiple custom fonts per label), falls back to `render.default_font`, and reports resolved font ID(s) in `X-Render-Font`.
- Unregistered preview font warnings surfaced in both `X-Render-Warnings` response headers and server logs when ZPL references a `^CW`/`^A@` font not configured in `render.fonts`.

### Changed
- Split GitHub Pages build/deploy workflow jobs and upgraded Pages actions to Node 24 versions.

## [v0.1.6] - 2026-12-10

### Added
- `POST /api/v1/preview` endpoint for business (`client`) and `admin` tokens to render ZPL previews without touching physical printers, inheriting paper size and DPI from `printer_id` when provided.
- Software-only ZPL print offset (`^GB` clipping) in job dispatch without mutating preview output.
- Full Zebra `^HH` diagnostics parser including dotted memory lines.
- Operator panel improvements: enhanced diagnostics view, copy buttons, offset inputs, modal UX, and quick edit action.
- `business-demo` updated to use `POST /api/v1/preview` with a client token.

### Fixed
- `cps-agent`: pass `NULL` `pDeviceID` to `CM_Get_Device_Interface_ListW` on Windows 7.

## [v0.1.5] - 2026-12-10

### Added
- Windows 7 SP1 support in `cps-agent` via `OpenProcessToken` and `go-legacy-win7` release builds.
- `RelativeTime` component and UI refinements in the operator panel.

### Fixed
- Preserve last observed hardware status when a printer is disabled in the fleet registry.

## [v0.1.4] - 2026-12-09

### Added
- Automatic agent credential refresh in `cps-agent` and configurable `agent_enroll_ttl` (default `1d`).

## [v0.1.3] - 2026-12-09

### Added
- `GET /api/v1/auth/me` token self-check endpoint reporting `client_id`, `role`, `kind`, and expiry metadata.
- Unlimited TTL token support in token issuance (`cpsctl`, API, and operator panel).
- Immediate printer disable/enable synchronization and `cpsctl` commands.
- Operator panel Integration Guide tab and `vprint`/`zplpng` release archives.

### Fixed
- Operator panel printer disable UI, full-width login input, and live/polling/paused SSE controls.

## [v0.1.2] - 2026-12-08

### Added
- Structured server logging, PDF/image conversion telemetry, request IDs, and `GET /api/v1/admin/debug/summary` support summary.
- Version stamping in `cps` release builds.

### Fixed
- Hardened job state transitions, persistence contexts, fleet safety, token scoping, and atomic bootstrap token consumption.
- Hardened TCP link cleanup, IPP content length, ZPL slicing, ESC/POS bounds, and agent stream/USB handling.
- Preserved host files and boot hooks during ASUS router agent uninstall.
- Fixed operator panel SSE/settings/preview issues and `business-demo` SSE race conditions.

## [v0.1.1] - 2026-10-24

### Added
- Agent enrollment directly from the operator panel Agents view.
- Project site improvements: quick start from release archives/container image, AI-agent docs links (`llms.txt`, `llms-full.txt`, `AGENTS.md`).

### Changed
- Standardized release archive naming to `<component>-<version>-<platform>` (`cps-server-*`, `cps-agent-*`).

### Fixed
- Spend one-time agent enrollment tokens upon redemption by `cps-agent`.

## [v0.1.0] - 2026-10-24

### Added
- Initial release of Cloud Print Service (`cps`, `cpsctl`, `cps-agent`, `vprint`, `business-demo`).
- Printer drivers for label (ZPL over TCP 9100 / USB), receipt (ESC/POS), office (IPP, PCL/PostScript), and Epson inkjet (ESC/P-R) printers, plus PDF/image conversion.
- Never-retry-after-flush dispatch state machine (`printed`, `sent_unknown`, `failed`), SQLite persistence, per-printer queues, and bulk job status queries.
- Edge agent (`cps-agent`) for USB printers across Linux, macOS, Windows (service + GUI), and ASUS routers, plus mDNS LAN discovery and adoption.
- Embedded operator panel (`/ui/`), OpenAPI 3.0 docs (`/docs/`, `/openapi.yaml`, `/openapi.json`), bilingual project site (`site/`), and GitHub Release / GHCR publishing workflow.

[Unreleased]: https://github.com/kucial/cloud-print-service/compare/v0.3.11...HEAD
[v0.3.11]: https://github.com/kucial/cloud-print-service/compare/v0.3.10...v0.3.11
[v0.3.10]: https://github.com/kucial/cloud-print-service/compare/v0.3.9...v0.3.10
[v0.3.9]: https://github.com/kucial/cloud-print-service/compare/v0.3.8...v0.3.9
[v0.3.8]: https://github.com/kucial/cloud-print-service/compare/v0.3.7...v0.3.8
[v0.3.7]: https://github.com/kucial/cloud-print-service/compare/v0.3.6...v0.3.7
[v0.3.6]: https://github.com/kucial/cloud-print-service/compare/v0.3.5...v0.3.6
[v0.3.5]: https://github.com/kucial/cloud-print-service/compare/v0.3.4...v0.3.5
[v0.3.4]: https://github.com/kucial/cloud-print-service/compare/v0.3.3...v0.3.4
[v0.3.3]: https://github.com/kucial/cloud-print-service/compare/v0.3.2...v0.3.3
[v0.3.2]: https://github.com/kucial/cloud-print-service/compare/v0.3.1...v0.3.2
[v0.3.1]: https://github.com/kucial/cloud-print-service/compare/v0.3.0...v0.3.1
[v0.3.0]: https://github.com/kucial/cloud-print-service/compare/v0.2.0...v0.3.0
[v0.2.0]: https://github.com/kucial/cloud-print-service/compare/v0.1.9...v0.2.0
[v0.1.9]: https://github.com/kucial/cloud-print-service/compare/v0.1.8...v0.1.9
[v0.1.8]: https://github.com/kucial/cloud-print-service/compare/v0.1.7...v0.1.8
[v0.1.7]: https://github.com/kucial/cloud-print-service/compare/v0.1.6...v0.1.7
[v0.1.6]: https://github.com/kucial/cloud-print-service/compare/v0.1.5...v0.1.6
[v0.1.5]: https://github.com/kucial/cloud-print-service/compare/v0.1.4...v0.1.5
[v0.1.4]: https://github.com/kucial/cloud-print-service/compare/v0.1.3...v0.1.4
[v0.1.3]: https://github.com/kucial/cloud-print-service/compare/v0.1.2...v0.1.3
[v0.1.2]: https://github.com/kucial/cloud-print-service/compare/v0.1.1...v0.1.2
[v0.1.1]: https://github.com/kucial/cloud-print-service/compare/v0.1.0...v0.1.1
[v0.1.0]: https://github.com/kucial/cloud-print-service/releases/tag/v0.1.0
