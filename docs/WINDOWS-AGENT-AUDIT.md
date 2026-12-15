# Windows agent acceptance review

Reviewed on 2026-12-14 at `87bce5c` on `main`. The separate write-only branch is outside this review.

**Decision — do not approve this build for shared Windows queues.** It opens USB printer interfaces and local TCP shares. Windows does not schedule these submissions as named queue jobs. The recent cancellation and rescan changes reduce delays but leave this architecture intact.

## Changes after the review

The checklist below describes the reviewed commit. The updated agent offers a
named Windows spooler backend. All agent printer sockets now require authentication.
Spooler jobs end in `spooled` or `failed` after dispatch. Direct jobs without
evidence of completion end in `sent_unknown`. See [installation and upgrade
guidance](INSTALL.md). Shared-printer compatibility still requires Windows lab tests.

## Release blockers at the reviewed commit

1. **Queue ownership.** [Windows discovery and I/O](../agent/cmd/cps-agent/usb_windows.go#L92) and [TCP discovery](../agent/cmd/cps-agent/backends_tcp.go#L268) bypass the named Windows queue. Remove both automatic paths from Windows mode, including periodic USB rescans. Do not silently fall back to either when the spooler fails.
2. **Other applications' labels.** [Cancellation while sending](../server/internal/job/service.go#L1008) can reach [Zebra.Cancel](../server/internal/driver/zebra.go#L59) and the [agent forwarder](../agent/cmd/cps-agent/agent.go#L470). [Zebra documents that ~JA cancels buffered formats and active batches](https://docs.zebra.com/us/en/printers/software/zpl-pg/c-zpl-zpl-commands/r-zpl-ja.html). It cannot enforce ownership. Disable device-wide cancellation for shared printers. Cancel queued CPS work locally and use [SetJob](https://learn.microsoft.com/en-us/windows/win32/printdocs/setjob) only after verifying an exact, still-owned Windows job. Reject ambiguous requests.
3. **Authorization.** [Listener creation](../agent/cmd/cps-agent/agent.go#L264) binds all interfaces. [Incoming data](../agent/cmd/cps-agent/agent.go#L344) carries no authenticated caller, printer authorization, job ID or declared size. [Service installation](../agent/cmd/cps-agent/service_windows.go#L127) creates a program firewall allowance on domain and private profiles. The enrollment token protects outbound HTTP calls. It does not protect these listeners. Enforce authenticated, bounded job submission and queue selection before accepting data.
4. **Evidence of delivery.** [TCP dispatch](../server/internal/driver/tcplink.go#L60) counts socket bytes without an agent submission acknowledgement. [Server confirmation](../server/internal/job/service.go#L715) can set `printed` even when its message says printing could not be confirmed. [The test](../server/internal/job/service_test.go#L93) explicitly expects this. A queue ID or an idle printer cannot prove which label printed. Preserve `sent_unknown` for uncertain delivery and never replay it automatically.

## How to read the checklist

Numbers follow the supplied checklist in order. **Yes** means supported by the reviewed code, including the absence of a prohibited automatic action. **Partial** means coverage depends on the backend, execution mode or server. **No** means missing or contradicted. **Unverified** requires runtime evidence. The last section lists Windows acceptance tests separately. Each row covers one requirement.

### 1. Windows Print Spooler integration

See [backend selection](../agent/cmd/cps-agent/config.go#L162) and [Windows port opening](../agent/cmd/cps-agent/usb_windows.go#L131).

| # | Result | Finding |
|---|---|---|
| 1.1 | No | No Windows spooler submission API. |
| 1.2 | Partial | Vendor drivers can remain installed. Windows queues and their installed drivers are not selectable destinations. |
| 1.3 | No | Dispatch uses a USB path or TCP address, never a configured Windows queue name. |
| 1.4 | No | Direct bytes do not constitute a Windows RAW document. No EPL profile. |
| 1.5 | No | Windows does not schedule agent submissions. |
| 1.6 | No | Direct access bypasses the spooler. |
| 1.7 | Yes | Service management targets cps-agent only. |
| 1.8 | Unverified | The desktop path does not request elevation for printing. Test access under a standard user. The service defaults to LocalSystem. |

### 2. Non-blocking operations

See [startup](../agent/cmd/cps-agent/agent.go#L162), [connection handling](../agent/cmd/cps-agent/agent.go#L344), [heartbeats](../agent/cmd/cps-agent/agent.go#L665) and [USB cancellation](../agent/cmd/cps-agent/usb_windows.go#L185).

| # | Result | Finding |
|---|---|---|
| 2.1 | Partial | Connection goroutines and background rescans exist. Initial discovery and status checks run inline in the agent loop. |
| 2.2 | Partial | The server enqueues work. The agent synchronously writes each received chunk in a connection goroutine. |
| 2.3 | Partial | The tray and service run the agent separately. Initial discovery delays readiness, and a slow write holds its connection handler. |
| 2.4 | Partial | Fixed timeouts exist. Poll frequency is configurable, operation deadlines are not. |
| 2.5 | No | A timed-out cancellation can retain a goroutine, pinned buffer and handle indefinitely in the agent process. Synchronous device opens lack a deadline. |
| 2.6 | Partial | Separate printers can print concurrently. Initial enumeration and sequential heartbeat status calls can delay every printer's registration or reporting. |
| 2.7 | Partial | Job retries and identification attempts are bounded. Device list resizing and cancellation completion lack a hard bound. |
| 2.8 | Partial | One rescan at a time and one pending USB handle per path. No total connection or worker limit. |
| 2.9 | Partial | Ordinary USB handles close after use. TCP control connections persist and stalled cancellation defers cleanup. |

### 3. Sharing and application compatibility

See [USB sharing flags](../agent/cmd/cps-agent/usb_windows.go#L131), [TCP control lifetime](../agent/cmd/cps-agent/backends_tcp.go#L61) and [service installation](../agent/cmd/cps-agent/service_windows.go#L63).

| # | Result | Finding |
|---|---|---|
| 3.1 | No | No shared Windows queue participation. |
| 3.2 | Partial | Requests shared read/write access, but still competes for the physical interface. |
| 3.3 | No | A successful TCP control socket can remain open across operations. |
| 3.4 | No | Uses the underlying USB printer interface directly, even though it does not open a literal USB001 or LPT name. |
| 3.5 | Yes | No Windows queue pause, purge or clear calls. |
| 3.6 | No | Device-wide cancellation can discard other applications' buffered work. |
| 3.7 | Yes | No Windows default printer changes. |
| 3.8 | Yes | No Windows printer property, port or driver configuration changes found. Device commands have separate risks in section 10. |
| 3.9 | Yes | No automatic printer driver installation, replacement or removal. |
| 3.10 | Unverified | No Windows coexistence result for Zebra Setup Utilities. |

### 4. Discovery

See [USB classification](../agent/cmd/cps-agent/usb.go#L208), [loopback probes](../agent/cmd/cps-agent/backends_tcp.go#L219), [rescan scheduling](../agent/cmd/cps-agent/agent.go#L559) and [configuration](../agent/cmd/cps-agent/config.go#L22).

| # | Result | Finding |
|---|---|---|
| 4.1 | No | Discovery uses Configuration Manager and loopback TCP. |
| 4.2 | No | No EnumPrinters level 4. |
| 4.3 | Partial | Direct USB and loopback shares only. No enumeration of installed parallel, shared or network queues. |
| 4.4 | Partial | Served paths and profiles are retained. Unserved devices can be probed again. |
| 4.5 | Partial | USB rescans every 30 seconds skip served paths. No queue refresh, removal reconciliation or periodic TCP rediscovery. |
| 4.6 | Partial | Some devices are skipped. Eligible USB devices and candidate TCP ports receive active commands by default. |
| 4.7 | Yes | Discovery sends no deliberate test label. An incompatible device could still print diagnostic bytes. |
| 4.8 | No | Device access does not establish queue visibility or print permission for the actual Windows identity. |
| 4.9 | No | Config.Printers is declared but not applied during discovery or listener creation. No manual Windows queue picker. |

### 5. Printer language detection

See [profile mapping](../pkg/printer/ieee1284.go#L68), [USB identification](../agent/cmd/cps-agent/usb.go#L233) and [query recognition](../agent/cmd/cps-agent/language.go#L46).

| # | Result | Finding |
|---|---|---|
| 5.1 | Partial | ZPL is supported. EPL in the ID maps to a ZPL profile. No native EPL/EPL2 or configurable queue profiles. |
| 5.2 | Partial | Uses IEEE-1284 and protocol replies, without installed Windows driver metadata. |
| 5.3 | No | No manual queue language setting. |
| 5.4 | No | Active Zebra discovery is required. |
| 5.5 | Partial | Supports ~HI. No dedicated device.languages or UQ detection flow. |
| 5.6 | Partial | USB profile checks reduce risk. TCP discovery sends commands to candidate ports without a verified read-back capability. |
| 5.7 | Partial | Heartbeat yields to local work. Other applications' activity is unknown, and a 500 ms sender pause releases the local job lock. |
| 5.8 | Yes | No empty-queue exclusivity inference. The agent has no queue visibility. |
| 5.9 | Yes | No automatic language or mode switch found in detection. |
| 5.10 | No | No configured fallback. A Zebra that fails identification is skipped. |

### 6. Bidirectional communication

See [Windows ID filtering](../agent/cmd/cps-agent/usb.go#L399), [status policies](../agent/cmd/cps-agent/language.go#L62) and [heartbeat errors](../agent/cmd/cps-agent/agent.go#L685).

| # | Result | Finding |
|---|---|---|
| 6.1 | Partial | Some office and receipt profiles tolerate missing status. Zebra discovery requires a response. |
| 6.2 | Partial | A generic write-only capability exists. Windows does not set it and requests read/write access. |
| 6.3 | Partial | Once discovered, data can be forwarded without a per-job response. A silent Zebra cannot enroll through discovery. |
| 6.4 | Partial | Some profiles suppress queries. Unidentified Zebras and silent supported profiles may receive recurring probes. |
| 6.5 | Partial | Short fixed deadlines exist, without an operator setting. |
| 6.6 | Partial | The profile is cached. No learned per-queue negative capability cache. |
| 6.7 | Partial | Some missing replies become unknown. A Zebra status error can become offline. |
| 6.8 | Partial | Missing replies can suppress enrollment or appear as a disconnect. |
| 6.9 | No | Windows skips adapters without a usable IEEE-1284 ID. No approved manual queue fallback. |
| 6.10 | Partial | Static profile exclusions exist. Repeated failures do not reliably disable further hardware queries. |

### 7. Job management

See [server submission](../server/internal/job/service.go#L193), [per-printer queues](../server/internal/job/service.go#L501), [dispatch attempts](../server/internal/job/service.go#L627) and [agent forwarding](../agent/cmd/cps-agent/agent.go#L437).

| # | Result | Finding |
|---|---|---|
| 7.1 | Partial | CPS creates job IDs. The agent receives an anonymous byte stream. |
| 7.2 | Partial | The server owns per-printer queues. The agent has a mutex per listener. |
| 7.3 | Partial | Server FIFO and local locking help. A mutex does not guarantee FIFO or whole-batch isolation across connections. |
| 7.4 | Yes | Separate logical printers can dispatch in parallel. |
| 7.5 | No | No Windows document boundary. Data is written in chunks, with lock release on label end or idle timeout. |
| 7.6 | Partial | Ordinary data bytes pass through. Control recognition depends on TCP chunk boundaries and can consume command-like data. |
| 7.7 | No | USB tracks transfer counts. No Windows WritePrinter count or whole-job acknowledgement. |
| 7.8 | No | No Windows spooler job ID. |
| 7.9 | Partial | Server deduplicates by client and external ID or idempotency key. The agent has no replay protection. |
| 7.10 | Yes | Server dispatch retries zero-byte failures. Partial writes and uncertain in-flight restart outcomes are not automatically replayed. |
| 7.11 | No | No owned Windows job mapping. A sending job can trigger device-wide cancellation. |

### 8. Status monitoring

See [heartbeat](../agent/cmd/cps-agent/agent.go#L665), [fleet polling](../server/internal/fleet/manager.go#L449) and [confirmation logic](../server/internal/job/service.go#L813).

| # | Result | Finding |
|---|---|---|
| 8.1 | No | Uses direct protocol queries. |
| 8.2 | No | No Windows printer change subscription. |
| 8.3 | Yes | poll_seconds controls heartbeats, default 15 seconds. |
| 8.4 | Unverified | Timers and skipped active devices reduce work. No measured idle or load budget. |
| 8.5 | No | No separate queue, submission and physical status records. Lock contention alone can report printing. |
| 8.6 | Partial | Some profiles tolerate absent consumable telemetry. Silent Zebra support is missing. |
| 8.7 | Partial | Some protocols return unknown. Other status errors can be classified offline. |
| 8.8 | No | The server can mark a job printed after only unknown or idle observations. Explanatory text does not correct the terminal state. |

### 9. Error handling and recovery

See [USB open retries](../agent/cmd/cps-agent/usb.go#L82), [queue replay](../server/internal/job/service.go#L157), [SQLite crash recovery](../server/internal/store/sqlite.go#L334) and [agent loss](../server/internal/job/agent_loss.go).

| # | Result | Finding |
|---|---|---|
| 9.1 | Partial | Open and write errors are surfaced. Existing registrations are not reconciled with removed paths. |
| 9.2 | Partial | Timed I/O and preemption help. Synchronous calls still share the process. No power-loss hardware result. |
| 9.3 | Partial | Separate print streams exist. Startup discovery and status collection are serial. Windows network queues are unsupported. |
| 9.4 | No | No spooler outage detection or recovery state. |
| 9.5 | Partial | Reopens paths and scans for new devices. A changed path with an existing printer ID can be rejected as a duplicate. |
| 9.6 | Partial | Server uses capped exponential backoff for safe dispatch failures. Agent USB open and identification retries use fixed delays. |
| 9.7 | Partial | Server distinguishes zero bytes from partial writes. The agent does not acknowledge downstream submission outcomes. |
| 9.8 | Partial | Registration and USB discovery repeat. No spooler-specific recovery or automatic rebinding of stale printer paths. |
| 9.9 | Partial | With SQLite, the server replays queued work and marks uncertain sending jobs sent_unknown. The agent has no durable inbox. Agent loss can also fail queued jobs. |
| 9.10 | Yes | Recovery actions restart cps-agent only. No automatic spooler restart or hardware reset found. |
| 9.11 | Partial | Per-printer errors are logged. No Windows queue error classification or demonstrated isolation from other applications. |

### 10. Printer command safety

See [maintenance authorization](../server/internal/httpapi/server.go#L84), [maintenance commands](../server/internal/httpapi/diagnostics.go#L260) and [raw forwarding](../agent/cmd/cps-agent/agent.go#L470). The automatic-action findings below do not validate arbitrary user-supplied printer programs.

| # | Result | Finding |
|---|---|---|
| 10.1 | Yes | No automatic factory reset found. |
| 10.2 | Yes | No automatic reboot found. |
| 10.3 | Partial | No built-in firmware update operation found. Unrestricted raw input prevents a guarantee. |
| 10.4 | Yes | Calibration is an explicit maintenance action, outside normal discovery and printing. |
| 10.5 | Partial | Software offsets avoid persistent writes. Admin maintenance can save settings, and raw data lacks an equivalent policy check. |
| 10.6 | Partial | No automatic font, graphic or format deletion found. Raw commands remain unrestricted. |
| 10.7 | Partial | Known queries are recognized. Other bytes can still reach the printer as data. |
| 10.8 | Partial | Server maintenance requires admin authorization. Direct agent traffic bypasses this boundary. |

### 11. Resource and service management

See [Windows service](../agent/cmd/cps-agent/service_windows.go#L63), [desktop guard](../agent/cmd/cps-agent/gui_windows.go#L17), [shutdown](../agent/cmd/cps-agent/agent.go#L853) and [server limits](../server/internal/job/service.go#L123).

| # | Result | Finding |
|---|---|---|
| 11.1 | Yes | Windows service supports unattended operation. |
| 11.2 | Partial | Tray mutex and service detection exist. No machine-wide guard across manual CLI instances and sessions. |
| 11.3 | Unverified | No Windows idle measurements. |
| 11.4 | Partial | Server has bounded queues and configurable payload limits. Agent listeners lack total connection, queued job and request size limits. |
| 11.5 | Partial | Shutdown closes listeners and connections and waits for handlers. No hard deadline on all waits. |
| 11.6 | Partial | Ordinary resources close. Detached operations may remain until the driver completes or the process exits. |
| 11.7 | Partial | Delayed automatic start and a background service runner are configured. Boot impact has not been measured. |
| 11.8 | Partial | No automatic shared queue purge on exit. An interrupted direct stream may leave a partial device job. Coexistence remains untested. |
| 11.9 | Yes | Installation and removal manage the agent service and firewall rule without changing printer definitions. |

### 12. Logging and security

See [log rotation](../agent/cmd/cps-agent/main.go#L217), [connection logs](../agent/cmd/cps-agent/agent.go#L364), [discovery logs](../agent/cmd/cps-agent/usb.go#L247) and [server access control](../server/internal/httpapi/middleware.go#L169).

| # | Result | Finding |
|---|---|---|
| 12.1 | No | No request-to-spooler ID correlation in the agent. |
| 12.2 | Partial | Model, printer ID, byte count, duration and errors appear across logs. No Windows queue name or structured spooler code. |
| 12.3 | Partial | Some timeouts and attempts are visible. No per-operation retry history in the agent. |
| 12.4 | Yes | File logs rotate at 10 MiB with a previous copy. Console output is separate. |
| 12.5 | Partial | Ordinary label bodies are not logged by default. Raw identification replies can appear in warnings. |
| 12.6 | No | Server HTTP and local panel authentication do not cover the incoming print sockets. |
| 12.7 | No | No enforced agent printer allowlist. |
| 12.8 | No | No authorization boundary for arbitrary printer programs or privileged control commands at agent ingress. |
| 12.9 | Partial | A desktop user can run the agent. The service defaults to LocalSystem, with no demonstrated least-privilege queue account. |

### 13. Windows acceptance tests

**All 17 remain unverified on Windows.** These are acceptance criteria for a controlled lab. Real printing requires prior approval. Use dedicated test queues, synthetic labels and a separate Windows test machine for outage, crash and service tests. Do not interrupt shared production services.

| # | Scenario | Required evidence |
|---|---|---|
| 13.1 | Zebra Setup Utilities | Concurrent output from both clients, intact labels, no lost access. |
| 13.2 | BarTender | Match submitted batches and quantities from both applications with queue records and output. |
| 13.3 | ERP/WMS | Concurrent unique external IDs, correct mapping, no duplicate shipment labels. |
| 13.4 | Microsoft Office | A supported Office document prints correctly on a compatible queue alongside a compatible CPS job. |
| 13.5 | Multiple clients, one queue | Windows records distinct jobs. Cancelling an owned CPS job leaves other clients' jobs unchanged. |
| 13.6 | Two queues, one device | Check job boundaries, ordering within each queue, overlap and cancellation scope. |
| 13.7 | Multiple printers | A stalled printer leaves healthy queues within the agreed latency budget. Server-only concurrency tests passed. |
| 13.8 | USB-to-parallel | A configured outbound-only queue accepts a job without a read-back probe. Physical status stays unknown. |
| 13.9 | Silent language detection | A diagnostic deadline expires, the configured language survives, and probes stop repeating. |
| 13.10 | Powered off or disconnected | UI remains responsive, outcome stays accurate, reconnect causes no automatic duplicate. |
| 13.11 | Unresponsive network printer | Worker count stays bounded, local jobs progress, timeout is observable. |
| 13.12 | Spooler outage and return | Operator-controlled lab outage. Agent leaves service management untouched and safely reconciles pending work. |
| 13.13 | Crash or abrupt shutdown | Interrupt before submission, after job ID allocation, during writes and after completion before acknowledgement. Record each outcome. |
| 13.14 | Restart without duplication | Correlate request IDs, Windows job IDs and output counts. Replay only provably unsubmitted work. |
| 13.15 | 24–72 hour soak | Record memory, handles, threads, queue depth, CPU, request latency, log rotation and duplicates over time. |
| 13.16 | Printer configuration integrity | Compare default printer, queue, driver, ports and device settings before and after. |
| 13.17 | Other clients during agent faults | Independent jobs continue during timeouts, cancellation, recovery and agent exit. |

## Recommended implementation order

1. **Establish job identity and authorization.** Keep the existing durable server FIFO as the source of truth. Send an authenticated, length-delimited request carrying the CPS job ID, approved queue ID, language, payload hash and size. Enforce limits before dispatch. Separate print, diagnostic and administrative permissions. For untrusted callers, prefer validated templates or rendering to unrestricted RAW input.
2. **Make Windows queue-only.** Enumerate local and connected queues under the running account via [EnumPrinters](https://learn.microsoft.com/en-us/windows/win32/printdocs/enumprinters). Require explicit selection and validate access through [OpenPrinter](https://learn.microsoft.com/en-us/windows/win32/printdocs/openprinter). Default active diagnostics off. Treat a queue as outbound-only unless a separately approved channel supports safe diagnostics.
3. **Isolate submission.** Run bounded helper processes with one active job per queue, independent deadlines and a global worker cap. [StartDocPrinter](https://learn.microsoft.com/en-us/windows/win32/printdocs/startdocprinter) and [WritePrinter](https://learn.microsoft.com/en-us/windows/win32/printdocs/writeprinter) can both block. Submit one complete native document per job, retain the returned ID, verify every byte count, finish the document and release the handle. RAW requires a language the printer understands. Host-rendered drivers need a separate rendering path.
4. **Persist and reconcile.** Durably claim an idempotency key before the first uncertain operation. Record the queue, request identity, spooler ID and submission state. Return the original result for a matching replay and reject mismatched content. Timeouts, helper crashes or lost acknowledgements after possible submission require reconciliation. Never assume stopping a helper cancelled a Windows job.
5. **Separate evidence.** Report queue acceptance, queue status and physical confirmation independently. Fix the server's blind confirmation branch before enabling outbound-only queues. Run the lab matrix above before declaring coexistence.

## Checks performed

Passed on macOS with fake and virtual printers. Windows checks were cross-target static analysis. No physical printer was accessed, no Windows service was manipulated and no long-duration run was performed.

```sh
go test -race -count=1 ./agent/... ./server/internal/job ./server/internal/store
go test -count=1 -run 'TestAgentRegistersAndServesAPrinter|TestTwoPrintersAreIndependent|TestAgentLossFailsQueuedJobs|TestTenantIsolation' ./server/test/e2e/
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go vet ./agent/...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go vet -tags gui ./agent/...
```
