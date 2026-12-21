# Agent local queue

Update the server before replacing an agent and drain existing work first. Every agent platform stores jobs in a persistent SQLite queue before dispatch. The agent configuration selects the backend and the physical printers that register with the server. Queue route names stay inside the agent.

The queue database is created beside the agent config in a `queue/` directory. A fresh Windows service install must configure `windows_backend` in `%ProgramData%\cps-agent\agent.json` before enrollment. Spooler mode discovers installed physical printers automatically. Complete examples are provided in the Windows example files.

## Choose the backend

`windows_backend` selects how a stored document reaches a printer. `spooler` discovers physical Windows printers and submits through private spooler routes. `direct_usb` discovers USB printers and writes through the Windows USB driver. The optional `printers` list selects physical printers to register. An empty list registers all discovered printers. Paper size and DPI can be configured on the server printer profile.

The obsolete `local_queue` flag is ignored. Local queuing is enabled for every agent platform and backend.

```json
{
  "windows_backend": "spooler",
  "printers": [],
  "spool_timeout_seconds": 5
}
```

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

Each printer polls `POST /api/v1/agents/queue/sync` with its agent credential, typically every 500 ms when idle. Allow for per-printer request rates. Jobs stay `queued` on the server until committed to SQLite beside agent.json under the queue directory. Local limits are 1,000 active documents and 512 MiB of payload per agent, with a 32 MiB document maximum. Server queue capacity and TTL apply before local acceptance. A paused queue can still fill. Payloads are cleared on completion and acknowledged records retained for seven days.

If the agent restarts with a USB device disconnected, it registers its local queue even with an empty printer list. You can still pause or cancel outstanding work. The agent reconciles receipts and cancellations without requesting documents or grants for the missing device. Dispatch resumes after discovery and registration. If the head document no longer matches the configured format, restore the original format or cancel that document to unblock the FIFO.

The agent asks for a fresh grant before each dispatch. Loss of connectivity stops new dispatches. Pauses and cancellations survive server restarts with SQLite. A granted job is `dispatching`. A lost grant reply or interrupted dispatch becomes `sent_unknown` on reconciliation and must be checked manually. Never replay automatically.

- **Spooler backend:** a Windows job ID and a complete write mean `spooled`, with physical output unconfirmed; the job never reports `printed`. A definite pre-submission rejection is `failed`. A busy physical printer defers new grants, though Windows can still accept other applications' jobs between the idle check and submission.
- **Direct USB backend:** a complete write followed by a fresh printing → idle status transition reports `printed`. A partial write, a missing status reply, idle-only status, or protocols without completion status (ESC/POS, ESC/P-R, write-only devices) report `sent_unknown`. Failure to open the USB device before any byte is written reports `failed`. The agent never retries after bytes have been written.

The agent checks backend availability before requesting a grant. Changing `windows_backend`, physical-printer selections, or agent identity changes which printers are registered; drain the queue and reconcile outstanding receipts first. Keep the queue database with its original agent configuration. Do not run two instances for the same identity.
