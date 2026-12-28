# End-to-end check of cps-agent as a real Windows service, against a virtual printer.
#
#   vprint (loopback only) <- temporary RAW queue <- cps-agent service <- CPS job
#
# Build cps-agent with -tags cps_smoke to bind only this loopback fixture.
# Needs an elevated prompt (GitHub's windows runners are). Expects cps.exe, vprint.exe and
# cps-agent.exe in $Bin. Run from the repo root:
#   pwsh examples/agent-windows-smoke.ps1 -Bin C:\tmp\bin
param([Parameter(Mandatory)] [string] $Bin)

$ErrorActionPreference = 'Stop'
$api = 'http://127.0.0.1:18080/api/v1'
$ops = @{ Authorization = 'Bearer dev-key-ops-0123456789abcdef' }
$wms = @{ Authorization = 'Bearer dev-key-wms-0123456789abcdef' }
$queue = 'cps-smoke-vprint'
$port = $queue + '-port'
$work = Join-Path $env:RUNNER_TEMP ($queue + '-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Force $work | Out-Null
if (Get-Service cps-agent -ErrorAction SilentlyContinue) { throw 'refusing to replace an existing cps-agent service' }
$cfg = Join-Path $work 'agent.json'
$driver = Get-PrinterDriver | Where-Object { $_.Name -in 'Generic / Text Only','Microsoft Print To PDF' } | Select-Object -First 1
if (!$driver) { throw 'Windows smoke requires Generic / Text Only or Microsoft Print To PDF installed' }
@{ windows_backend = 'spooler'; printers = @('smoke') } |
  ConvertTo-Json -Depth 4 | Set-Content $cfg -Encoding ascii

function Wait-Until([scriptblock] $cond, [string] $what, [int] $seconds = 60) {
  for ($i = 0; $i -lt $seconds; $i++) {
    try { if (& $cond) { return } } catch {}
    Start-Sleep 1
  }
  throw "timed out waiting for: $what"
}

$server = Get-Content server/config.example.json | ConvertFrom-Json
$server.addr = '127.0.0.1:18080'
$server.discovery.enabled = $false
$server.store_driver = 'memory'
$server.printers = @()
$server.status_poll_interval = '1s'
$server | ConvertTo-Json -Depth 10 | Set-Content "$work\cps.json"

try {
  $virtual = Start-Process "$Bin\vprint.exe" -ArgumentList '-id','usb1','-listen','127.0.0.1:9200','-admin','127.0.0.1:19290' `
    -RedirectStandardOutput "$work\vprint.log" -RedirectStandardError "$work\vprint.err" -NoNewWindow -PassThru
  $cps = Start-Process "$Bin\cps.exe" -ArgumentList '-config',("`"{0}\cps.json`"" -f $work) `
    -RedirectStandardOutput "$work\cps.log" -RedirectStandardError "$work\cps.err" -NoNewWindow -PassThru
  $labels = 'http://127.0.0.1:19290/control/labels'
  Wait-Until { (Invoke-RestMethod $labels).count -eq 0 } 'empty virtual printer'
  Wait-Until { (Invoke-WebRequest http://127.0.0.1:18080/healthz -UseBasicParsing).StatusCode -eq 200 } 'server up'
  if ($virtual.HasExited -or $cps.HasExited) { throw 'test listener already in use' }

  Add-PrinterPort -Name $port -PrinterHostAddress '127.0.0.1' -PortNumber 9200
  $createdPort = $true
  Add-Printer -Name $queue -DriverName $driver.Name -PortName $port
  $createdPrinter = $true
  $bindings = & "$Bin\cps-agent.exe" --internal-cps-discover | ConvertFrom-Json
  if ($LASTEXITCODE -ne 0 -or @($bindings).Count -ne 1 -or $bindings.Key -ne 'smoke' -or $bindings.Model -ne 'ZDesigner GK888t') {
    throw 'expected the isolated cps_smoke build and loopback fixture'
  }

  $enroll = Invoke-RestMethod -Method Post "$api/admin/agents/enroll" -Headers $ops `
    -ContentType 'application/json' -Body '{"agent_id":"ci-win","site":"wh1","ttl":"1h"}'
  $env:CPS_AGENT_SERVER = 'http://127.0.0.1:18080'
  $env:CPS_AGENT_HOST = '127.0.0.1'
  & "$Bin\cps-agent.exe" -version
  & "$Bin\cps-agent.exe" -enroll $enroll.token -id ci-win -site wh1 -config $cfg -install
  if ($LASTEXITCODE -ne 0) { throw "enroll/install failed: $LASTEXITCODE" }
  Write-Host 'config ACL:'; icacls $cfg

  Wait-Until { (Get-Service cps-agent).Status -eq 'Running' } 'service running'
  Wait-Until {
    $p = (Invoke-RestMethod "$api/agents" -Headers $ops).items | Where-Object id -eq 'ci-win'
    $p.local_queue -and $p.printers.Count -eq 1
  } 'agent registered one local queue'
  $agent = (Invoke-RestMethod "$api/agents" -Headers $ops).items | Where-Object id -eq 'ci-win'
  $printer = $agent.printers[0]
  if ($printer -ne 'ci-win-smoke') { throw "unexpected printer $printer" }

  $body = @{ printer_id = $printer; external_id = 'win-smoke-1'; zpl = '^XA^FO50,50^A0N,40,40^FDwindows^FS^XZ' } | ConvertTo-Json
  $job = Invoke-RestMethod -Method Post "$api/jobs" -Headers $wms -ContentType 'application/json' -Body $body
  Wait-Until { (Invoke-RestMethod "$api/jobs/$($job.job_id)" -Headers $wms).state -in 'spooled','printed','failed','sent_unknown' } 'job finished'
  $result = Invoke-RestMethod "$api/jobs/$($job.job_id)" -Headers $wms
  if ($result.state -ne 'spooled' -or !$result.spooler_job_id) { throw "missing spooler receipt for $($job.job_id)" }
  Wait-Until { (Invoke-RestMethod $labels).count -gt 0 } 'virtual label'
  Wait-Until {
    $observed = Invoke-RestMethod "$api/jobs/$($job.job_id)" -Headers $wms
    $observed.state -eq 'spooled' -and $observed.spooler_updated_at -and
      $observed.spooler_status -in 'completed','deleted','removed'
  } 'Windows queue observation with physical outcome still unconfirmed'
  if ((Invoke-RestMethod $labels).count -ne 1) { throw 'duplicate virtual label' }
  Write-Host "job $($job.job_id) spooled as $($result.spooler_job_id)"
}
finally {
  $log = Join-Path (Split-Path $cfg) 'agent.log'
  if (Test-Path $log) { Write-Host '--- agent.log'; Get-Content $log }
  if (Get-Service cps-agent -ErrorAction SilentlyContinue) { & "$Bin\cps-agent.exe" -uninstall }
  if ($createdPrinter) { Remove-Printer -Name $queue -ErrorAction Continue }
  if ($createdPort) { Remove-PrinterPort -Name $port -ErrorAction Continue }
  if ($virtual -and !$virtual.HasExited) { $virtual.Kill() }
  if ($cps -and !$cps.HasExited) { $cps.Kill() }
}
if (Get-Service cps-agent -ErrorAction SilentlyContinue) { throw 'service still present after -uninstall' }
Write-Host 'windows agent smoke: OK'
