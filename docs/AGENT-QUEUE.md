# Windows agent queue

Update the server before replacing the Windows agent. Drain existing work first. On Windows every printer uses the persistent local queue: jobs arrive over the agent's outbound connection and are committed to SQLite before dispatch through the selected print backend. Keep the agent identity, server URL, `windows_backend`, and queue names and formats stable while work is pending.

The queue database is created beside the agent config in a `queue/` directory. A fresh
Windows service install must configure `windows_backend` in
`%ProgramData%\cps-agent\agent.json` before `-enroll`/`-install`; otherwise registration is
refused. `spooler` also requires at least one `windows_queues` entry; `direct_usb` requires
none. Complete pre-enrollment files are provided in
[`examples/agent-windows-spooler.example.json`](../examples/agent-windows-spooler.example.json) and
[`examples/agent-windows-direct-usb.example.json`](../examples/agent-windows-direct-usb.example.json).

```text
Windows PC                                    CPS server
agent ephemeral TCP port  ─── opens HTTP(S) ──► TCP 8080 (example)
                          ─── register, heartbeat, sync, receipts ─►
                          ◄── documents, cancellations, grants ─────
  │
  ├── SQLite, one FIFO for each printer
  │
  ├── windows_backend=spooler ──► Windows spooler queue ◄── other applications
  │                                      │ USB001
  │                                      ▼
  │                                   Zebra GK888t
  │
  └── windows_backend=direct_usb ─► Windows USB printer driver ─► USB printer
```

The agent reuses one HTTP connection to the configured host. Windows chooses the local source port. A connection may be replaced after an idle timeout or disconnect. Set the server URL to HTTPS for deployment. There is no inbound printer listener, including on TCP 19100, for either backend. Older agents in direct or synchronous spooler mode retain their existing listeners.

## Choose the backend

`windows_backend` selects how a stored document reaches the printer. Every job passes through the local SQLite queue first in both modes.

- **`spooler`** submits one complete RAW job to a named Windows Print Spooler queue. Configure 1–32 queues visible to the account running the agent. Use the installed queue name and native RAW format: `zpl` (default), `epl`, `escpos`, `pcl`, `postscript` or `pdf`. `zpl+epl` advertises both label languages on one queue; each submitted document still uses one format. Optional `media_width_mm` and `media_height_mm` (both together) and `dpi` describe the label used by the admin test. When `windows_backend` is omitted and `windows_queues` is present, it defaults to `spooler`.
- **`direct_usb`** writes to a USB printer through the Windows USB printer driver. No Windows queue is required or used; leftover `windows_queues` entries are ignored while this backend is selected. The agent discovers USB printers by their IEEE-1284 device id and protocol, advertises each printer's native formats, and rescans periodically when a printer is plugged in. A dedicated USB printer accepts the full document, including ZPL control commands; the shared-spooler ZPL command filter does not apply.

`windows_backend` must be `spooler` or `direct_usb`; other values are rejected. The obsolete `local_queue` flag is ignored because local queuing is always enabled on Windows.

```json
{
  "windows_backend": "spooler",
  "windows_queues": [{"name":"ZDesigner GK888t","format":"zpl+epl","media_width_mm":60,"media_height_mm":40,"dpi":203}]
}
```

```json
{
  "windows_backend": "direct_usb"
}
```

The full configuration, including timeouts, is in
[`examples/agent-windows-spooler.example.json`](../examples/agent-windows-spooler.example.json). In desktop
settings choose the backend first, then enter queue names and formats for `spooler`.
`spool_timeout_seconds` limits one Windows spooler worker call (default 5, 1–60);
`spool_transfer_timeout_seconds` (default 60, 1–600) is retained for compatibility with
older inbound-transfer configurations.

Restart the agent and verify registration. An older strict server rejects the new registration field. Use **Agents → Agent queue** to pause before submitting a test. Verify the job reaches `agent_queued`, cancel it and check for `cancelled` before resuming. A document with multiple labels is one cancellation unit. The queue never cancels jobs submitted by other Windows applications.

## Print one test label

Choose **Agents → Agent queue → Print Test Label** or use **Printers → Test**. Each request creates one job. The panel displays the job ID and follows its status for up to a minute. If the queue is paused the job waits for release. Check Jobs before requesting another label.

For spooler queues that support both languages, `zpl+epl` advertises two formats on one Windows queue. Submit each job as either `zpl` or `epl`. The admin test prefers ZPL and uses the declared width and height in millimeters and resolution in dpi. The example above produces 480 × 320 dots. EPL-only queues receive one short EPL test. Windows driver defaults stay unchanged. Direct USB printers advertise the formats found for the attached device.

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

- **Spooler backend:** a Windows job ID and a complete write mean `spooled`, with physical output unconfirmed; the job never reports `printed`. A definite pre-submission rejection is `failed`. A busy Windows queue defers new grants, though Windows can still accept other applications' jobs between the idle check and submission.
- **Direct USB backend:** a complete write followed by a fresh printing → idle status transition reports `printed`. A partial write, a missing status reply, idle-only status, or protocols without completion status (ESC/POS, ESC/P-R, write-only devices) report `sent_unknown`. Failure to open the USB device before any byte is written reports `failed`. The agent never retries after bytes have been written.

The agent checks backend availability before requesting a grant. Changing `windows_backend`, queue names, or agent identity changes which printers are registered; drain the queue and reconcile outstanding receipts first. Keep the queue database with its original agent configuration. Do not run two instances for the same identity.
