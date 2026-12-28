# Agent local queue

Update the server before replacing an agent and drain existing work first. Every agent platform stores jobs in a persistent SQLite queue before dispatch. The agent configuration selects the backend and the physical printers that register with the server. Queue route names stay inside the agent.

The queue database is created beside the agent config in a `queue/` directory. Run `cps-agent -setup` on Windows, Linux, or macOS to enter the server, site, agent ID, enrollment token, and physical printer selections. Windows setup also asks whether to use the Windows spooler or direct USB. Linux and macOS setup lists USB printers. Setup saves the configuration and exits without opening the queue.

## Choose the backend

All platforms use the same local SQLite queue and `printers` selection. An empty or
omitted list allows every eligible printer, including future devices. Interactive setup
saves the selected physical keys. Press Enter during reconfiguration to retain saved
printers, including disconnected ones. The obsolete `local_queue` flag is ignored.

Windows chooses one discovery and dispatch backend. Both rescan every 30 seconds.
Linux and macOS ignore `windows_backend`.

- `spooler` (default) uses only Windows metadata. A present USB interface must map
  uniquely to one installed local printer. The agent checks this association again before
  submission. A unique USBPRINT port mapping works without a USB Monitor cache.
  Conflicting or ambiguous mappings leave the printer unavailable.
- `direct_usb` uses USB device IDs and known printer profiles. It skips PL-2305
  adapters (`067B:2305`) before opening them. Use `spooler` for those adapters.

If the spooler driver does not identify a known RAW language, setup asks for one.
Until it is set, that printer cannot register. `printer_formats` is keyed by the same
physical identifier as `printers`. For example, for a printer with key `SER42` that
accepts ESC/POS, the relevant fields are

```json
{
  "windows_backend": "spooler",
  "printers": ["SER42"],
  "printer_formats": {"SER42": "escpos"},
  "spool_timeout_seconds": 5
}
```

Use only a language the printer natively accepts. Options are `zpl`, `epl`, `zpl+epl`,
`escpos`, `pcl`, `postscript`, `pdf` and `escpr`. For devices without serial numbers,
the key can depend on the USB socket. Recheck the selection if you change sockets or
connect a different printer behind an adapter. Drain pending work before switching
backends or changing a printer's language.

## Print one test label

Choose **Devices → Edge agents → Agent queue → Print Test Label** or use **Devices → Printers → Test**. Each request creates one job. The panel displays the job ID and follows its status for up to a minute. If local delivery is paused the job waits for release. Check Printing → Print jobs before requesting another label.

Physical printer discovery supplies the native formats used by the server. Configure paper size and DPI in the server printer profile when needed. The test label uses that profile and reports the same spooler or direct-USB outcome as a normal job.

## Administration

Use an admin bearer credential. The base path is `/api/v1/admin/agents/{agent_id}/queue`.

| Method | Suffix | Result |
|---|---|---|
| GET | (none) | Active jobs, counts and paused flag |
| GET | /stats | Summary without job list |
| GET | /{job_id} | Stored state and Windows job ID if available |
| POST | /pause | Persistently block new grants for this agent |
| POST | /resume | Permit new grants |
| POST | /{job_id}/cancel | Optional JSON body `{"reason":"Wrong address"}` |

The existing tenant-scoped `POST /api/v1/jobs/{job_id}/cancel` also works. A server-queued job can be cancelled immediately. A locally accepted job returns 202 and `cancel_pending` until the agent removes its payload and acknowledges. Check the job again for completion. Repeated cancellation after confirmation returns 200. Once a dispatch grant wins, cancellation returns 409 even if the backend is still processing. An unknown or mismatched job returns 404.

## Delivery and recovery

Each printer polls `POST /api/v1/agents/queue/sync` with its agent credential. The first sync runs immediately after registration. After a delivery, storage confirmation, dispatch grant or cancellation, the next sync waits 100 ms. Each subsequent empty sync doubles the delay up to the selected idle limit. A queue that starts idle goes straight to that limit.

| Agent preset (`queue_polling`) | Waits after progress and consecutive empty syncs | Steady idle polls per printer |
|---|---|---|
| `balanced` (default) | 100 → 200 → 400 → 800 → 1,000 ms | About 1 per second |
| `responsive` | 100 → 200 → 400 → 500 ms | About 2 per second |

The delays start when the previous sync finishes. Both presets wait 3 seconds after a sync error. Heartbeats use the separate `poll_seconds` setting.

Jobs stay `queued` on the server until committed to SQLite beside agent.json under the queue directory. Local limits are 1,000 active documents and 512 MiB of payload per agent, with a 32 MiB document maximum. Server queue capacity and TTL apply before local acceptance. A paused queue can still fill. Payloads are cleared on completion and acknowledged records retained for seven days.

If the agent restarts with a USB device disconnected, it registers its local queue even with an empty printer list. You can still pause or cancel outstanding work. The agent reconciles receipts and cancellations without requesting documents or grants for the missing device. Dispatch resumes after discovery and registration. If the head document no longer matches the configured format, restore the original format or cancel that document to unblock the FIFO.

The agent asks for a fresh grant before each dispatch. Loss of connectivity stops new dispatches. Pauses and cancellations survive server restarts with SQLite. A granted job is `dispatching`. A lost grant reply or interrupted dispatch becomes `sent_unknown` on reconciliation and must be checked manually. Never replay automatically.

- **Spooler backend:** a Windows job ID and a complete write mean `spooled`. Only manual verification can confirm physical output. A definite pre-submission rejection is `failed`. Pending Windows queue jobs defer new grants, though Windows can still accept other applications' jobs between the idle check and submission.
- **Direct USB backend:** a complete write followed by a fresh printing → idle status transition reports `printed`. A partial write, a missing status reply, idle-only status, or protocols without completion status (ESC/POS, ESC/P-R, write-only devices) report `sent_unknown`. Failure to open the USB device before any byte is written reports `failed`. The agent never retries after bytes have been written.

The agent checks backend availability before requesting a grant. Changing `windows_backend`, physical-printer selections, or agent identity changes which printers are registered; drain the queue and reconcile outstanding receipts first. Keep the queue database with its original agent configuration. Do not run two instances for the same identity.

### Track a Windows job

Upgrade the server and the Windows agent. For new jobs on the `spooler` backend,
open **Jobs → Job details** or poll `GET /api/v1/jobs/{job_id}`. A response can include
the following fields.

```json
{
  "state": "spooled",
  "spooler_job_id": 128,
  "spooler_status": "printing",
  "spooler_updated_at": "2026-12-28T10:30:15Z"
}
```

`spooler_updated_at` is when CPS last recorded a change. Both observation fields
are absent until the first report. To receive changes live, include `job.spooler` in
`GET /api/v1/events?topics=job.state,job.spooler`. Use `job.state` for manual resolutions.

| Last observation | Meaning |
|---|---|
| `queued`, `spooling`, `printing` | Windows is processing the job. |
| `paused`, `offline`, `paper_out`, `error` | Check the queue and printer. Windows may resume the job. |
| `deleting`, `deleted` | Windows is deleting the entry or has reported it deleted. |
| `completed` | Windows reported completion. Paper may still be in transit. |
| `removed` | The matching entry was absent. A fast job can disappear before the first check. |
| `unavailable` | The agent could not verify the queue or read the job. It will check again. |

The agent checks the original local queue, Windows ID and CPS document title after
CPS acknowledges submission. It checks active jobs roughly every two seconds and
retries unavailable queues after 15 seconds. Tracking survives agent restarts and
ends on `completed`, `deleted` or `removed`, or after 24 hours. The last value can
be stale while disconnected. Queue changes never trigger another print.

**Verify the physical output** before confirming the result. The owner or an admin
can use **Job details** or send `POST /api/v1/jobs/{job_id}/resolve` with
`{"resolution":"printed","note":"Checked the label at packing station 3"}`.
Use `{"resolution":"failed"}` only after verifying that nothing printed and the job
can no longer print. Resolving a job does not cancel it in Windows. CPS retains the
Windows ID and last queue observation with the operator's decision.
