package runner

import (
	"context"
	"runtime"
	"slices"
	"time"

	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/tools"
)

// The snapshot is one script per OS, printing "== section ==" headers. Every
// probe tolerates missing tools and permissions, so the overview always
// comes back, and the agent can rerun it elevated for what the run identity
// cannot see (other users' processes, the system journal).

const linuxSnapshot = `exec 2>&1
have() { command -v "$1" >/dev/null 2>&1; }
echo "== host =="
echo "$(hostname) · $(. /etc/os-release 2>/dev/null && echo "$PRETTY_NAME") · kernel $(uname -r) · $(nproc 2>/dev/null) cpus"
echo; echo "== uptime and load =="
uptime
echo; echo "== memory =="
if have free; then free -h; else head -n 5 /proc/meminfo; fi
echo; echo "== disk =="
df -hP -x tmpfs -x devtmpfs -x squashfs -x overlay -x efivarfs 2>/dev/null || df -hP
echo "-- inodes --"
df -iP -x tmpfs -x devtmpfs -x squashfs -x overlay -x efivarfs 2>/dev/null | awk 'NR==1 || $5+0 >= 50'
echo; echo "== top processes (by cpu) =="
ps -eo pid,user,pcpu,pmem,rss,etime,args --sort=-pcpu 2>/dev/null | head -n 11 | cut -c1-160
echo; echo "== top processes (by memory) =="
ps -eo pid,user,pcpu,pmem,rss,etime,args --sort=-rss 2>/dev/null | head -n 6 | cut -c1-160
echo; echo "== failed units =="
if have systemctl; then
  out=$(systemctl --failed --no-legend --plain --no-pager 2>&1)
  if [ -n "$out" ]; then echo "$out"; else echo "none"; fi
else echo "systemd not available"; fi
echo; echo "== listening ports =="
if have ss; then ss -ltnupH 2>/dev/null | awk '{print $1, $5, $7}' | sort -u | head -n 40
elif have netstat; then netstat -ltnup 2>/dev/null | head -n 40
else echo "ss and netstat not available"; fi
echo; echo "== recent oom kills (24h) =="
if have journalctl; then
  out=$(journalctl -k --since=-24h --no-pager -q 2>/dev/null | grep -iE 'out of memory|oom-kill|killed process' | tail -n 10)
else
  out=$(dmesg 2>/dev/null | grep -iE 'out of memory|oom-kill|killed process' | tail -n 10)
fi
if [ -n "$out" ]; then echo "$out"; else echo "none found (reading the kernel log may need elevation)"; fi
echo; echo "== recent errors (24h, last 20) =="
if have journalctl; then
  out=$(journalctl -p err --since=-24h -n 20 --no-pager -q 2>&1)
  if [ -n "$out" ]; then echo "$out"; else echo "none"; fi
elif [ -r /var/log/syslog ]; then grep -iE 'error|fail' /var/log/syslog | tail -n 20
else echo "no readable system log (try elevate)"; fi
`

const darwinSnapshot = `exec 2>&1
echo "== host =="
echo "$(hostname) · macOS $(sw_vers -productVersion) · $(uname -m) · $(sysctl -n hw.ncpu) cpus"
echo; echo "== uptime and load =="
uptime
echo; echo "== memory =="
echo "physical: $(( $(sysctl -n hw.memsize) / 1073741824 )) GiB"
memory_pressure 2>/dev/null | tail -n 1
vm_stat | head -n 10
sysctl -n vm.swapusage | sed 's/^/swap: /'
echo; echo "== disk =="
df -h -l 2>/dev/null | grep -vE '^(devfs|map )'
echo; echo "== top processes (by cpu) =="
ps -Ao pid,user,pcpu,pmem,rss,etime,comm -r | head -n 11 | cut -c1-160
echo; echo "== top processes (by memory) =="
ps -Ao pid,user,pcpu,pmem,rss,etime,comm -m | head -n 6 | cut -c1-160
echo; echo "== services that last exited with an error =="
# -9 and -15 are services stopped by launchd itself (idle exit, memory pressure).
out=$(launchctl list 2>/dev/null | awk 'NR > 1 && $2 != "0" && $2 != "-" && $2 != "-9" && $2 != "-15" {print}' | head -n 20)
if [ -n "$out" ]; then echo "PID STATUS LABEL"; echo "$out"; else echo "none"; fi
echo; echo "== listening ports =="
lsof -nP -iTCP -sTCP:LISTEN 2>/dev/null | awk 'NR == 1 || !seen[$1 $9]++' | head -n 40
echo; echo "== recent memory kills (jetsam, 1h) =="
out=$(/usr/bin/log show --last 1h --style compact --predicate 'senderImagePath CONTAINS "kernel" AND eventMessage CONTAINS[c] "jetsam"' 2>/dev/null | grep -v '^Timestamp' | tail -n 10)
if [ -n "$out" ]; then echo "$out"; else echo "none"; fi
echo; echo "== recent faults (10m, last 20) =="
out=$(/usr/bin/log show --last 10m --style compact --predicate 'messageType == fault' 2>/dev/null | grep -v '^Timestamp' | tail -n 20)
if [ -n "$out" ]; then echo "$out"; else echo "none"; fi
`

const windowsSnapshot = `$os = Get-CimInstance Win32_OperatingSystem
"== host =="
"{0} · {1} {2} · build {3} · {4} cpus" -f $env:COMPUTERNAME, $os.Caption, $os.OSArchitecture, $os.BuildNumber, [Environment]::ProcessorCount
""
"== uptime and load =="
$up = (Get-Date) - $os.LastBootUpTime
"up {0}d {1}h {2}m · cpu load {3}%" -f $up.Days, $up.Hours, $up.Minutes, ((Get-CimInstance Win32_Processor | Measure-Object -Property LoadPercentage -Average).Average)
""
"== memory =="
"total {0:N1} GiB · free {1:N1} GiB · commit {2:N1}/{3:N1} GiB" -f ($os.TotalVisibleMemorySize/1MB), ($os.FreePhysicalMemory/1MB), (($os.TotalVirtualMemorySize - $os.FreeVirtualMemory)/1MB), ($os.TotalVirtualMemorySize/1MB)
""
"== disk =="
Get-CimInstance Win32_LogicalDisk -Filter "DriveType=3" | ForEach-Object {
  "{0} {1,8:N1} GiB free of {2,8:N1} GiB ({3:N0}% used)" -f $_.DeviceID, ($_.FreeSpace/1GB), ($_.Size/1GB), (100 - 100*$_.FreeSpace/[math]::Max($_.Size,1))
}
""
"== top processes (by cpu time) =="
Get-Process | Sort-Object CPU -Descending | Select-Object -First 10 Id, ProcessName, @{n='CPU(s)';e={[math]::Round($_.CPU,1)}}, @{n='WS(MB)';e={[math]::Round($_.WorkingSet64/1MB)}} | Format-Table -AutoSize | Out-String -Width 200
"== top processes (by memory) =="
Get-Process | Sort-Object WorkingSet64 -Descending | Select-Object -First 5 Id, ProcessName, @{n='WS(MB)';e={[math]::Round($_.WorkingSet64/1MB)}} | Format-Table -AutoSize | Out-String -Width 200
"== automatic services not running =="
$svc = Get-CimInstance Win32_Service -Filter "StartMode='Auto' AND State<>'Running'" | Where-Object { $_.ExitCode -ne 0 -or $_.Name -notmatch '^(sppsvc|gupdate|edgeupdate|MapsBroker|RemoteRegistry|WbioSrvc|TrustedInstaller)' }
if ($svc) { $svc | Select-Object Name, State, ExitCode, DisplayName | Format-Table -AutoSize | Out-String -Width 200 } else { "none"; "" }
"== listening ports =="
try { Get-NetTCPConnection -State Listen -ErrorAction Stop | Sort-Object LocalPort -Unique | Select-Object -First 40 LocalAddress, LocalPort, OwningProcess, @{n='Process';e={(Get-Process -Id $_.OwningProcess -ErrorAction SilentlyContinue).ProcessName}} | Format-Table -AutoSize | Out-String -Width 200 } catch { netstat -ano -p tcp | Select-String LISTENING | Select-Object -First 40 }
"== recent low-memory events (24h) =="
$oom = Get-WinEvent -FilterHashtable @{LogName='System'; ProviderName='Microsoft-Windows-Resource-Exhaustion-Detector'; StartTime=(Get-Date).AddHours(-24)} -MaxEvents 10 -ErrorAction SilentlyContinue
if ($oom) { $oom | Select-Object TimeCreated, Message | Format-List | Out-String -Width 200 } else { "none"; "" }
"== recent errors (24h, last 20) =="
$err = Get-WinEvent -FilterHashtable @{LogName='System','Application'; Level=1,2; StartTime=(Get-Date).AddHours(-24)} -MaxEvents 20 -ErrorAction SilentlyContinue
if ($err) { $err | Select-Object TimeCreated, ProviderName, Id, @{n='Message';e={($_.Message -split "` + "`" + `n")[0]}} | Format-Table -AutoSize -Wrap | Out-String -Width 220 } else { "none" }
`

func snapshotScript() (string, string) {
	switch runtime.GOOS {
	case "windows":
		return "powershell", windowsSnapshot
	case "darwin":
		return "sh", darwinSnapshot
	default:
		return "sh", linuxSnapshot
	}
}

// snapshotTimeout bounds the whole overview.
const snapshotTimeout = 45 * time.Second

func (r *Runner) snapshot(ctx context.Context, call *node.Call, req tools.SnapshotRequest) (*tools.ExecResult, error) {
	shName, script := snapshotScript()
	sh, err := findShell(shName)
	if err != nil {
		return nil, err
	}
	if sh.powershell() {
		if pw, err := findShell(""); err == nil {
			sh = pw // prefer pwsh when present
		}
	}
	cwd := r.workspace
	if r.home != "" {
		cwd = r.home
	}
	st := &state{cwd: cwd, env: slices.Clone(r.env(sh))}
	s := r.newStep(script, "fleet snapshot", req.Elevate)
	rctx, cancel := context.WithTimeout(ctx, snapshotTimeout)
	defer cancel()
	j := &job{sh: sh, started: time.Now(), cancel: cancel, done: make(chan struct{}),
		steps: []*step{s}, state: tools.JobRunning}
	defer r.track(j)()
	reason := req.Reason
	if reason == "" {
		reason = "health snapshot requested by an agent through Fleet"
	}
	r.runJob(rctx, j, st, true, nil, reason)
	res, err := r.result(ctx, call, j, 0)
	if res != nil {
		res.Job = ""
	}
	return res, err
}
