# Runbook

Day-two operations for Cloud Print Service. Assume the service is running, config is in
version control, and you have an admin credential (`cpsctl`) or access to the panel.

---

## First actions when something is wrong

1. `cpsctl status` — is the service ready, and how many printers are registered?
2. `cpsctl printers` — which printers are not usable, and why?
3. `cpsctl agent list` — any packing PCs that stopped heart-beating?
4. `cpsctl discover list` — anything new on the network that should not be there?

The panel at `/ui/` shows all of this live with fleet cards, Needs attention,
Devices → Edge agents, and Devices → Network discovery, plus a live event stream.
It is the fastest way to watch a site recover.

## Common symptoms and what to do

### Labels are not printing, but the API accepts jobs

- The printer is probably `not usable`. `cpsctl printers` and look at the state column.
- `media_out` / `ribbon_out` / `head_error` → restock, or call the site.
- `offline` → the network path is down, or the printer is off. Check the site first.
- `disabled` → someone disabled it in config, in the panel (**Devices → Printers → Disable**), or via `cpsctl disable <printer-id>`. That is on purpose; find out why before running `cpsctl enable <printer-id>`.

### A label printed twice

That is the failure this service is built to prevent, so investigate before continuing:

- Did the *same* document go out twice? Check `GET /api/v1/jobs?external_id=…`. If two
  jobs share one `external_id`, the client's retry logic is broken (it must not re-issue
  with a different id). If one job has `replayed: true`, the retry was handled safely and
  the duplicate came from elsewhere.
- Is `sent_unknown` involved? That state means the bytes may have reached the printer but
  we could not prove it. A human must decide whether to reprint; the service will not.

### Jobs sit at `queued` forever

- Check the printer's queue: `cpsctl printers` shows `QUEUE`. If it is at
  `queue_size_per_printer`, the service is backpressured — callers get `503 queue_full`
  and the queue will drain when the printer recovers.
- The queue TTL is 5 minutes by default; jobs that wait longer fail with
  `queued_too_long`. That is deliberate: a stale label is worse than none.
- If the printer's state is fine but nothing moves, the worker may be stuck on a bad
  payload. Look at the job's attempts: `GET /api/v1/jobs/{id}/attempts`.

### Windows jobs sit at `queued`, `agent_queued`, `cancel_pending` or `dispatching`

- Every Windows printer uses a persistent local queue first, then dispatches through the
  configured `windows_backend`: `spooler` or `direct_usb`. A job stays `queued` until the
  agent stores it. `agent_queued` means the document is safely in the agent's SQLite
  queue; `dispatching` means a dispatch grant was issued and must not be issued again.
  See [AGENT-QUEUE.md](AGENT-QUEUE.md).
- If jobs stay `queued`, the agent has not pulled them: check the agent heartbeat, the
  server URL and outbound connectivity. If they stay `agent_queued`, the backend may be
  busy, paused, or have no available printer (for example an unplugged USB device in
  `direct_usb` mode). Check the agent log and printer state.
- Check whether the agent queue is paused and resume it:
  `GET /api/v1/admin/agents/{agent_id}/queue`, then `POST .../queue/resume`.
- `cancel_pending` waits for the agent to remove the payload; if the agent is offline it
  clears when the agent reconnects. Cancel a queued job with
  `POST /api/v1/admin/agents/{agent_id}/queue/{job_id}/cancel` or the panel's **Devices → Edge agents →
  Agent queue**.
- A copy of the queue lives in `<config dir>/queue/` on the Windows PC. Keep `agent.json`
  and that directory together and never run two agents for one identity against it.

### A Windows USB printer is missing

- Check the selected backend and saved physical printers in `-setup`. Restart the service
  after saving. Both backends rescan every 30 seconds.
- With `spooler`, check that Windows has one installed local printer for the connected
  USB device.
  Run `powershell -NoProfile -File usbmonitor.ps1 -IncludePorts` from the extracted
  Windows package to compare the active monitor, present interface and cached binding.
  For `Dynamic Print Monitor`, exactly one present USBPRINT interface must report the
  installed printer's port number (for example, `1` for `USB001`). A missing
  `USB Monitor\Ports` key is fine. If a cached device path or ID exists, it must
  match that interface. Conflicting or ambiguous mappings prevent registration.
  If setup asks for a RAW language, verify it against the printer manual.
- For `067B:2305` USB-to-parallel adapters, keep `spooler` selected. Avoid USB ID
  probes, including `usb1284.ps1`, which have stalled printing on this adapter.
  `direct_usb` deliberately excludes it.

### Windows spooler jobs show `spooled` or `failed`

- `spooled` means Windows returned a job ID and accepted the full document. Physical
  output is still unknown. In **Jobs → Job details**, check the last Windows
  [queue observation](AGENT-QUEUE.md#track-a-windows-job) and its timestamp.
  Check the paper tray and confirm the document cannot still print before marking
  it failed. Resolving a job in CPS does not remove it from Windows.
- `failed` before submission is safe to investigate; `sent_unknown` or
  `submission_uncertain: true` may still produce output. Check the physical printer and
  output before resubmitting.

### Windows direct USB jobs show `sent_unknown`, `failed` or never dispatch

- `printed` requires a complete write followed by a fresh `printing -> idle` transition.
  ESC/POS and ESC/P-R printers have no suitable status channel, so a complete write ends
  `sent_unknown`. Check physical output before resubmitting.
- `failed` means the device could not be opened before any bytes were written. A partial
  write or status timeout ends `sent_unknown`.
- If a printer is missing after unplugging or replugging, check the agent log; the
  `direct_usb` backend rescans USB devices while running. Its queued jobs wait until the
  printer is discovered again.
- If the agent refuses to start or enroll with a `windows_backend` error, set
  `windows_backend` to `spooler` or `direct_usb`. Both modes discover printers automatically.

### The printer shows `sent_unknown`

Do not automatically reprint. The printer may have the label. Check the printer physically
(or the render preview if it is a virtual printer), then reprint only after confirming it
did not print. This state exists because blindly retrying a half-written label produces
two.

### A packing PC's printers vanished

- Check the agent: `cpsctl agent list`. If it is `stale` (last_seen old), the PC is down or
  the agent died. The printers go `unusable` as their status goes stale — they are not
  deleted, so they reappear when the PC comes back.
- If the agent was revoked (`cpsctl agent revoke` shows in the audit log), its printers are
  removed from the fleet and its queued jobs fail with "agent … was deregistered".

### A printer shows as a candidate but should not be

- Dismiss it: `cpsctl discover dismiss <device-key>`. It will not be offered again until
  it is seen again after the candidate TTL.
- Adoption is deliberate: nothing becomes a printer from being found on the network.

### The token for a business system leaked

- `cpsctl token list` shows issued credentials. Find the prefix and revoke it:
  `cpsctl token revoke <id>`. It stops working immediately.
- Rotate instead if the integration must keep working: `cpsctl token rotate <id>`.
- Any caller can inspect its own token expiry via `GET /api/v1/auth/me`. Enrolled `cps-agent` instances automatically refresh their own credential when under 30 days remain.

### Upgrading

- The panel and the service ship together. After upgrading, hard-refresh the panel once
  (`Cache-Control: no-store` means a restart is enough, but a stale tab can hold an old
  app.js until it reloads).
- Pause submissions and drain queues before upgrading the server and all agents.
  The authenticated printer protocol is incompatible with older peers. Check agent
  versions in the panel before resuming submissions. Protect agent HTTP requests
  with HTTPS.
- **Windows service agents** — follow [Upgrade the Windows service](INSTALL.md#upgrade-the-windows-service).
  In an elevated Command Prompt, use `sc.exe qc cps-agent` to find the current
  `-config` path. Run the new executable with `-install` and that path from a
  permanent folder. Preserve `agent.json` and its adjacent `queue` directory.
  Verify the new path, service state, agent version and heartbeat before resuming.
- **Windows desktop GUI agents:** Quit from the tray icon, replace `cps-agent-gui.exe`, and
  start it again.
- Switching a Windows agent between `spooler` and `direct_usb`, or changing physical-printer selections or
  IDs, changes the registered printers. Drain pending jobs first, then update applications
  to use the new printer IDs.

## Operator checklist for a new site

1. One machine on the warehouse LAN, any OS.
2. `cp server/config.example.json config.json`; set `addr`, the admin `api_keys`, and the site's
   printers (or leave the fleet empty and use discovery).
3. `cpsctl token issue --client-id erp --ttl 90d` and hand the secret to the ERP team.
4. `docker compose up` (or run the binary). Confirm `/readyz`.
5. Dispatch one label with the ERP's test ZPL. Watch the panel.

## When to escalate

- Two labels for one document, **and** the job log shows no `replayed` → there is a bug in
  the dispatch path. Stop, keep the evidence (`GET /api/v1/jobs/{id}` and
  `/api/v1/jobs/{id}/attempts`), and open an issue.
- Expect `sent_unknown` on devices without completion status, including ESC/POS and
  ESC/P-R. Check physical output before resolving. If a Zebra stops confirming,
  check its Link-OS host status setting and the status socket.
- An agent that cannot enroll → the bootstrap token is single-use. Issue a fresh one.
