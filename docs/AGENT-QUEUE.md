# Windows agent queue

Update the server before replacing the Windows agent. Drain existing work first. Local queuing is mandatory for all Windows printers. Legacy local_queue and windows_backend values are ignored. Keep the agent identity, server URL, Windows queue names and formats stable while work is pending.

```text
Windows PC                                    CPS server
agent ephemeral TCP port  ─── opens HTTP(S) ──► TCP 8080 (example)
                          ─── register, heartbeat, sync, receipts ─►
                          ◄── documents, cancellations, grants ─────
  │
  ├── SQLite, one FIFO for each printer
  ▼
Windows spooler ◄── other applications
  │ USB001
  ▼
Zebra GK888t
```

The agent reuses one HTTP connection to the configured host. Windows chooses the local source port. A connection may be replaced after an idle timeout or disconnect. Set the server URL to HTTPS for deployment. There is no inbound printer listener, including on TCP 19100. Older agents in direct or synchronous spooler mode retain their existing listeners.

In desktop settings enter the exact queue names and formats, or merge these keys into the Windows agent configuration, keeping existing identity and credential fields. Use the installed queue name and native RAW format.

```json
{
  "windows_queues": [{"name":"ZDesigner GK888t","format":"zpl+epl","media_width_mm":60,"media_height_mm":40,"dpi":203}]
}
```

Restart the agent and verify registration. An older strict server rejects the new registration field. Use **Agents → Agent queue** to pause before submitting a test. Verify the job reaches `agent_queued`, cancel it and check for `cancelled` before resuming. A document with multiple labels is one cancellation unit. The queue never cancels jobs submitted by other Windows applications.

## Print one test label

Choose **Agents → Agent queue → Print Test Label** or use **Printers → Test**. Each request creates one job. The panel displays the job ID and follows its status for up to a minute. If the queue is paused the job waits for release. Check Jobs before requesting another label.

For printers that support both languages, `zpl+epl` advertises two formats on one Windows queue. Submit each job as either `zpl` or `epl`. The admin test prefers ZPL and uses the declared width and height in millimeters and resolution in dpi. The example above produces 480 × 320 dots. EPL-only queues receive one short EPL test. Windows driver defaults stay unchanged.

## Administration

Use an admin bearer credential. The base path is `/api/v1/admin/agents/{agent_id}/queue`.

| Method | Suffix | Result |
|---|---|---|
| GET | (none) | Active jobs, counts and paused flag |
| GET | /stats | Summary without job list |
| GET | /{job_id} | Stored state and Windows ID if available |
| POST | /pause | Persistently block new grants for this agent |
| POST | /resume | Permit new grants |
| POST | /{job_id}/cancel | Optional JSON body `{"reason":"Wrong address"}` |

The existing tenant-scoped `POST /api/v1/jobs/{job_id}/cancel` also works. A server-queued job can be cancelled immediately. A locally accepted job returns 202 and `cancel_pending` until the agent removes its payload and acknowledges. Check the job again for completion. Repeated cancellation after confirmation returns 200. Once a dispatch grant wins, cancellation returns 409 even if Windows is still processing. An unknown or mismatched job returns 404.

## Delivery and recovery

Each printer polls `POST /api/v1/agents/queue/sync` with its agent credential, typically every 500 ms when idle. Allow for per-printer request rates. Jobs stay `queued` on the server until committed to SQLite beside agent.json under the queue directory. Local limits are 1,000 active documents and 512 MiB of payload per agent, with a 32 MiB document maximum. Server queue capacity and TTL apply before local acceptance. A paused queue can still fill. Payloads are cleared on completion and acknowledged records retained for seven days.

The agent asks for a fresh grant before each submission. Loss of connectivity stops new dispatches. Pauses and cancellations survive server restarts with SQLite. A granted job is `dispatching`. A lost grant reply or interrupted Windows submission becomes `sent_unknown` on reconciliation and must be checked manually. Never replay automatically. A Windows job ID and a complete write mean `spooled`, with physical output unconfirmed. A definite pre-submission rejection is `failed`. A busy Windows queue defers new grants. Windows can still accept other applications' jobs between the idle check and submission.

Before changing identities or queue names, clear the queue and reconcile any outstanding receipts. Keep the queue database with its original agent configuration. Do not run two instances for the same identity.
