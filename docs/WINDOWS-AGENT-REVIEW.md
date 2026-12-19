# Windows agent code review

Reviewed on 2026-12-18, covering the Windows agent paths (`spool.go`, `spool_windows.go`,
`usb_windows.go`, `service_windows.go`, and the Windows branches in `agent.go`,
`supervisor.go`, `panel.go`, `gui_windows.go`).

`GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go vet ./agent/...` (normal and `-tags gui`) and
`go test -count=1 ./agent/cmd/cps-agent/` pass. The findings below are design and
correctness issues rather than build failures.

## Follow-up

The original findings below describe commit `350ef8d`. The follow-up changes
address all six findings. The original line numbers refer to that commit.

| Finding | Change | Verification |
|---|---|---|
| 1 | The server accepts an explicit retryable rejection only with an error, zero bytes and no Windows job ID. A synchronous failed document start can report that evidence. If the helper started but failed to reply, the outcome remains uncertain. | `TestWindowsSpoolSubmission` covers recovery, retry exhaustion, contradictory replies, missing proof and lost acknowledgements. |
| 2 | The agent allows 5 seconds for authentication, a configurable receive window of 1–600 seconds (default 60), a separate worker timeout and 3 seconds for the reply. The server's write and overall deadlines still apply. | `TestSpoolTransferTimeout` uses a virtual clock to exercise both sides of the receive deadline. |
| 3 | Queue enumeration accepts the expected insufficient-buffer result, handles a successful empty list and propagates actual errors. | `TestWindowsQueueFailures` |
| 4 | The ASCII scan avoids both full-document copies. It accepts literal `! U1` in a field, checks spacing variants outside fields and blocks stored-format recall. Raw `^` and `~` are command prefixes even in field data. Use hexadecimal escaping for literal prefixes. | `TestSharedZPLFilter` checks command handling and allocations. |
| 5 | Detach and late completion are logged. A pending device's heartbeat reports the path, start time and recovery advice even without a status channel. The handle and pinned storage remain reserved until completion. A permanently stuck driver can still require an agent restart. | `TestUSBCancellationOwnership` |
| 6 | The service keeps running during configuration updates. Stop errors halt the operation. Failed updates attempt to restore the old configuration. A failed start after an upgrade also attempts to restart the previously running service. Removal succeeds only after Windows confirms absence. | `TestWindowsServiceUpgrade` and `TestWindowsServiceRemoval` use a fake service and virtual time. |

The helper retains its one-second `WaitDelay` to bound pipe cleanup. The tray
still avoids competing with an installed service, including a stopped one.
The Windows-only tests run in the optional Windows CI job. Cross-compilation
does not verify native driver behavior.

## Original issues

### 1. `SpoolResult.Rejected` conflates "not submitted" with "permanent rejection"

`agent/cmd/cps-agent/spool_windows.go:107-138`, consumed at
`server/internal/driver/winspool.go:69-74` and `server/internal/job/service.go:661-670`.

- `installedQueue` / `OpenPrinter` failures leave `Rejected=true`, which the server turns
  into `driver.ErrRejected`, so the job fails immediately with **no retry**. A transient
  spooler stop/restart, or access denied while the spooler is coming up, fails every job
  permanently instead of using the normal retry path.
- Conversely, `result.Rejected = false` is set *before* `StartDocPrinterW`, so a synchronous
  `StartDocPrinterW` failure (`job == 0`, line 135) returns
  `Rejected:false, Error:"StartDocPrinter: ..."` and the server records `SubmissionUncertain`
  even though no Windows job was started. That forces manual reconciliation for a provably
  unsubmitted job.
- A timeout killing the helper also returns `Rejected:false` regardless of whether it was
  killed during queue enumeration or mid-`StartDocPrinterW`, so pre-submission timeouts are
  also marked uncertain (`spool_windows.go:63-65`).

The single boolean cannot express the three states the server needs: permanent refusal
(bad data/format/unsafe ZPL), safe-to-retry failure (never reached `StartDocPrinterW`), and
submitted/unknown. Consider a result field that records the stage (e.g. `Started bool` set
as soon as `StartDocPrinterW` succeeds, or an error class), and let the server map
pre-`StartDocPrinterW` failures to the existing zero-byte retry path.

### 2. Fixed 10 s connection deadline contradicts configurable timeouts and the 32 MiB document limit

`agent/cmd/cps-agent/spool.go:163` (vs. `spool_timeout_seconds` 1–60 s at `spool.go:56-60`,
server `printer_dial_timeout` / `printer_write_timeout` at
`server/internal/driver/driver.go:108-112`, and `ConfirmTimeout` at
`server/internal/config/config.go:163`).

`SetDeadline(now+10s)` covers both the unauthenticated handshake and reading the encrypted
job frame. The server uses `DialTimeout` (default 3 s) for the handshake and `WriteTimeout`
(default 5 s) for the job frame, so defaults fit in 10 s, but:

- raising `printer_write_timeout` (which the docs tell operators to do: "Set the server
  confirmation timeout long enough for the worker and network transfer") still leaves the
  agent aborting frame reads at 10 s;
- `spool_timeout_seconds` only bounds `submit`, not transfer;
- a 32 MiB document on a slow link can legitimately exceed 10 s even with defaults;
- an unauthenticated peer can hold one of the 8 accept slots for 10 s, whereas the direct
  path uses 5 s (`agent.go:397`).

Suggest a short handshake deadline (~3–5 s), then, after authentication/admission, reset the
read deadline based on `MaxSpoolBytes` and configured timeouts, and keep the existing 3 s
write deadline for the reply.

### 3. `installedQueue` produces a misleading error on success-with-zero-printers

`agent/cmd/cps-agent/spool_windows.go:86-89`.

The first `EnumPrintersW` call's `ok` is discarded. When no printer is installed, Windows can
return success with `size == 0`; Go's `err` is then `syscall.Errno(0)` (or a stale
last-error), producing `EnumPrinters size 0: The operation completed successfully.` Check
`ok == 0` first (real failure), then treat `ok != 0 && size == 0` as "no installed queues" /
queue not installed. The later `count` sanity check is fine.

### 4. `unsafeSharedZPL` is a fragile blacklist and allocates a full copy

`agent/cmd/cps-agent/spool.go:206-214`.

- It uppercases the entire document (`bytes.ToUpper`), so a 32 MiB job allocates another
  32 MiB per active worker (up to 4 × 32 MiB transient extra).
- It matches inside `^FD...^FS` field text: a label whose printed data contains `^ID`, `^CC`,
  `~HI`, `! U1`, etc. is rejected as a control command.
- It misses other device/persistent commands (e.g. `^XF` recall of a stored format, spacing
  variants of `! U1`), so it is not a real boundary.

Since the docs already state it is not exhaustive and RAW submission must come from trusted
clients, this is the clearest over-defensive/low-return guard. If kept, scan case-insensitively
without cloning the buffer and document the false-positive limitation; real protection should
stay at the server (validated templates / rendering) rather than substring matching.

### 5. Stalled USB cancellation permanently consumes a path

`agent/cmd/cps-agent/usb_windows.go:185-268`, `agent/cmd/cps-agent/usb.go:428-450`.

The pinning + unbuffered handoff is sound (cleanup runs exactly once, after
`GetOverlappedResult` returns), but if a driver never completes a cancelled request, the
worker goroutine, pinned buffer, handle and `activePorts` entry persist forever. That path
then returns `errUSBPending` for every future open, even after replugging at the same instance
path, until the agent restarts. This is documented as intentional ("At most one stalled worker
per path"), but there is no log/metric when a port detaches and no recovery path other than
restarting the service. At minimum log the detach; consider surfacing the stuck path in
heartbeat status so operators can see why jobs fail.

### 6. Windows service command edge cases (minor)

`agent/cmd/cps-agent/service_windows.go`

- `stopService` (`48-61`) ignores whether the service actually reached `Stopped` after 15 s;
  `installService` then proceeds to update and start, producing a misleading "failed to start"
  error.
- On an existing service, if `UpdateConfig` fails (`86-103`) the previously running service
  has already been stopped and is left stopped.
- `uninstallService` (`174-183`) waits only 5 s for the delete and logs `"service removed"`
  even if the service is still pending deletion; `OpenService` errors other than not-found
  (e.g. access denied) are also reported as "is not installed".

## Over-defensive vs. justified

- **Justified:** helper-process isolation for blocking Win32 calls (`spool_windows.go`), dual
  per-queue/global caps (`spoolBackend.reserve`), duplicated size/format validation in
  `serveSpool`, authenticated-before-reserve handshake, and the USB pinned-buffer/cancellation
  handoff. These match the audit requirements.
- **Over-defensive / low value:** the ZPL substring blacklist (finding 4); treating every
  pre-`StartDocPrinterW` failure as either terminal rejection or uncertain submission instead
  of the existing retry-safe zero-byte path (finding 1); the 1 s `WaitDelay` on the helper
  (`spool_windows.go:60`) adds nothing because the helper has no descendants keeping stdout
  open.
- **Pre-existing, small:** `gui_windows.go:31-45` blocks the tray app whenever the service
  entry exists, even if the service is stopped/disabled; the check only tests that
  `OpenService` succeeds.
