# Changelog

Notable changes in each release. Versions follow [semantic versioning](https://semver.org); before 1.0, minor releases may change commands and behaviour. Release binaries are on the [releases page](https://github.com/nedanwr/fleet/releases).

## v0.1.0-beta.6 (2026-12-23)

### Upgrading from beta.5

- Run `fleet plane update` (or use the dashboard's Plane page), then `fleet node update --all`.
- The plane's database moves to schema version 5 on its first start. An older plane then refuses to start on it ("database schema v5 is newer than this build"), so you can't go back to beta.5 with the same state folder.
- Nodes send metrics, and can measure storage, only once they run this release. A beta.6 node connected to an older plane sends one sample per connection, which that plane refuses as unsupported, and then stops.
- Before switching HTTPS off, update every node with `fleet node update --all` while HTTPS is still on. A node paired while the plane served HTTPS saved its `https://` address; this release's nodes fall back to HTTP on the same name when that fails, but older nodes keep dialling HTTPS and stay offline once it is off, until updated by hand or paired again. Remote agents set up with the `https://` MCP address lose it too, and so do install commands copied while it was on.
- If the plane's service was installed with `--https`, run `fleet plane service install` once. It moves the setting from the service's arguments into the state folder; until then, a start by the service manager (at boot, say) turns HTTPS back on after the dashboard switched it off.

### Added

- Nodes send their load to the plane every 30 seconds: CPU usage, load average, memory, swap, used space per local disk (on Linux, each filesystem on a device under `/dev/`, and ZFS, once), network traffic (of the network adapters, such as Ethernet, Wi-Fi or a virtual machine's network card; not loopback, bridges or tunnels such as Tailscale, so traffic isn't counted twice) and uptime. Windows nodes have no load average. The plane keeps the samples for a day, then 5-minute averages for 30 days, and deletes them with the node. `fleet_metrics` shows a node's latest sample and its history over a window (1 hour unless asked, up to 30 days), also for a node that is offline. The admin API serves the same at `GET /admin/nodes/{id}/metrics?window=24h&points=60`; there each history point also lists the disks (path, used and total) as of its last sample, to show how fast they fill.
- The dashboard shows these metrics: each machine's latest CPU, memory, system disk and network in the Machines list, and charts of CPU, load, memory and network over 1 hour to 30 days on the machine's own page.
- `fleet_storage` shows every node's disks from its latest sample (used, free, total, percent and the sample's age), fullest first, with nodes that sent none or none lately marked as such; a remote MCP token does not see the plane's own machine. Given a node, it also measures on demand the 20 largest entries of a directory (by default the root of the node's fullest disk; on macOS, `/` means the data volume), each with everything beneath it, plus their total and how many files or folders could not be read. The directory itself may be a link or Windows junction and is resolved; inside it, the scan does not follow links and stays on one filesystem. The node measures it itself, as its user, or elevated through its supervisor and elevation setting when asked; it stops after 35 seconds with what it has. The admin API serves the same at `GET /admin/storage` and `POST /admin/nodes/{id}/storage` with `{"path": "...", "elevate": true}`.
- A Storage page in the dashboard: each machine's total, used and free space, a filter for machines with a disk at least 90% full, and for each disk its growth over 7 days and a folder scan.
- Automatic storage scans, switched on and off on the Storage page and off by default: while on, the plane scans every disk of every online node every 30 minutes, 1 hour (the default), 6 hours or 24 hours, one disk at a time per node and never elevated, and keeps each disk's latest result in memory until it restarts. Such a scan may take 5 minutes per disk, and gives way to one asked for on the same node. The admin API switches them at `PUT /admin/storage/auto` with `{"enabled": true, "every_minutes": 60}` or just one of the two, without a restart, and serves the results at `GET /admin/nodes/{id}/storage`; `GET /admin/plane` reports the setting, which survives a restart. The audit log records changes of the setting, not the scans.
- The dashboard's Plane page can switch the tailnet dashboard (HTTPS) on and off, which restarts the plane, and allow or revoke the devices that may open it, including those that tried and were refused since the plane started. Switching on is refused while the tailnet has MagicDNS or HTTPS certificates off. The admin API serves the same at `PUT /admin/plane/https`, `GET /admin/dashboard/devices`, `GET /admin/dashboard/pending` and `POST`/`DELETE /admin/dashboard/devices/{id}`; `GET /admin/plane` reports whether HTTPS is on, served, and if not served, why. Allowing, revoking and switching are recorded in the audit log, also from the CLI.
- `fleet_sync` takes a single file as its source and continues large transfers that were cut off, so a big file no longer needs `rsync` over SSH. A file goes into the destination directory (by default the node's workspace) under its own name, whatever the ignore rules say, and nothing else there is deleted; a link to a file is refused. If a transfer is cut off, the node tries to keep what arrived, in `.fleet-parts` in the destination, and the next sync of the same content sends only the rest (one file per sync; others start over). The node also checks each file's hash before it replaces the old one, and reports a failed write at once instead of first receiving the rest. Continuing and the hash check need the plane and the node both on this release; with either on beta.5, files are sent whole and unchecked as before. `fleet_sync`, and recursive `fleet_download` and `fleet_copy`, now leave out anything named `.fleet-parts`; a beta.5 plane still sends it, and a node on this release skips it and says so.
- The plane's own machine (its local node) has the built-in tag `plane`, so `tag:plane` selects it in tools; remote MCP tokens are still refused that machine. The tag is not stored: saving tags drops `plane`, and a `plane` tag stored on another node by an earlier release is ignored, except by secret scopes, which match stored tags only. `fleet plane tag` prints the tags the node has after saving.

### Changed

- The dashboard is redesigned: a navigation bar at the top instead of the sidebar, and a dark theme only. Adding a machine and connecting an agent are guided, and "Connect an agent" is now reached from the Plane page. When the plane stops answering, the pages keep the last data, say how old it is and no longer show machines as online.
- `fleet_sync`, `fleet_download` and `fleet_copy` send files of 16 MiB and more much faster over a distant or uneven connection: in parts of 1 MiB over up to 16 connections at a time, which a node opens to the plane's usual address. A connection that breaks or hangs costs only its part, which is fetched again. Big files go last, and copies still pass through the plane, which normally holds at most 32 parts in memory. The nodes (for a copy, both) and the plane need this release for it; with an older one, big files go through the single connection as before.
- A plane that cannot serve HTTPS (certificates off in the tailnet, say) keeps serving everything else over HTTP and says why on the dashboard and in its log. Before, `serve` exited and the service manager restarted it forever.
- Nodes are given, and save, the plane's `http://` address even while it serves HTTPS, so switching HTTPS off does not strand them. Install commands use `http://` too. A node that saved an `https://` address still dials it, and only if that fails tries `http://` on the same name and the default port; it does so only for a tailnet name (`*.ts.net`) or Tailscale address, whose traffic the tailnet encrypts. Nodes check the plane's key as before. The dashboard's Plane page and remote MCP addresses still use `https://` while it is served.
- Whether the plane serves HTTPS is stored in its state folder. `--https` and `--https=false` change it, and later starts without the flag keep it; a plain `fleet plane serve` uses the stored setting (off unless set). `fleet plane service install --https` stores it instead of passing it to the service, and the plane's own restarts (update, dashboard) leave the flag out, so neither undoes the dashboard's switch.
- `fleet plane mcp` answers the handshake and the tool list itself, without waiting for the plane, so an agent with a short startup limit (Codex: 10 seconds) gets its Fleet tools while the plane is still starting. With no plane running, the agent sees the tools, and each call fails after up to 30 seconds with how to start the plane.
- `fleet_copy` of a directory onto a file, and `fleet_write` with `mkdirs` below one, now say that a file is in the way and which. On Windows the error said the path could not be found.
- Windows: PowerShell commands now return objects shown as a table, such as `Get-PSDrive C | Select-Object Free, Used`. Before, the table was often missing, along with any text or errors after it, and the exit code gave no hint. A command that ends with its own `exit` can still lose them, as in plain PowerShell; add `| Out-String` there.
- Windows: the node's folder (`%ProgramFiles%\Fleet`) is now on the machine's PATH, so `fleet node …` and `fleet-node` work in new terminals and in agents' commands. Existing nodes add it on their first start after the update; there, sign in to Windows again if a new terminal doesn't find it. `fleet node service uninstall` removes it.
- Windows: a failing `Write-Error` in an elevated PowerShell command no longer prints Fleet's own code before the message.
- Windows: most errors in PowerShell commands now give their place in the command (`At command:2 char:1`) instead of in a temporary script of Fleet's. Two limits of elevated commands now apply to all: `#Requires` lines are ignored, and commands fail where AppLocker or WDAC restricts PowerShell to constrained language mode.
- A node the plane refuses now logs as which Tailscale device it arrived. The plane logs a device mismatch at info level when the connection comes from its own machine, as can happen while a virtual machine's Tailscale is starting.

### Security

- The tailnet device of the plane's own machine (the machine's Tailscale app) can no longer open the dashboard over the tailnet, even if allowed before, and cannot be allowed: virtual machines and containers there can reach the plane as that device. Open `http://localhost:7700` there instead. Like remote MCP tokens, this misses that device when its Tailscale has no network interface (userspace networking).
- A device on the tailnet dashboard can see the allowed and waiting devices, but not allow or revoke one or switch HTTPS.
- Agent (MCP) tokens can now be created only on the plane's machine, no longer by a device on the tailnet dashboard: such a token kept working after the device's access was revoked. Existing tokens keep working, so check the list on the Plane page once and revoke any you don't recognise. The audit log now records who created or revoked an agent token, created a join token or started an install over SSH.
- Allowing and revoking tailnet devices, and switching HTTPS, are now also open to the dashboard at localhost, which has no sign-in. So any user or program on the plane's machine that can reach `http://localhost:7700` can do them; before, they needed the plane's own user, through its admin socket.

### Fixed

- A `fleet_copy` of a large file from the plane's machine to a slower node no longer holds the whole file in the plane's memory.

### Known limits

- Windows machines with more than 64 logical processors report CPU usage for one processor group only.
- Windows volumes mounted only in a folder, without a drive letter, are not listed among the disks.
- Windows disk figures are what the node's user may use: on a volume with a disk quota, the quota is shown as the disk.
- In a container, the overlay root filesystem is not listed among the disks.
- A node reports at most its 64 largest disks, fewer if their paths are very long.
- A storage scan that reaches its limit (35 seconds, or 5 minutes for an automatic one) lists the entry it was measuring with what it had measured by then, and leaves out the entries after it. A whole 1 TB home folder on a Mac takes well over 35 seconds, so scan a folder further down.
- On Windows, a storage scan counts each file's size rather than the space it takes on disk, so compressed and sparse files count in full, and a file with several hard links counts once per link; links, junctions and other reparse points, including files kept only in the cloud (OneDrive), count as nothing.
- A storage scan counts a bind mount of a folder on the same device twice, and skips btrfs subvolumes as other filesystems.
- On a node set to approve elevation, an elevated storage scan awaiting approval blocks other storage scans on that node until it is answered or expires (after 5 minutes by default).
- Past 100,000 hard-linked files, a storage scan counts each further link in full, so its total can be too high.
- A storage scan stuck uninterruptibly on a hard network mount cannot be killed, and storage scans on that node stay refused until the mount recovers or the node restarts.
- A storage scan running when a node stops or restarts can outlive it for up to 35 seconds (5 minutes for an automatic one), and the restarted node may start another alongside it.
- On the plane's own Mac, macOS may ask for access to protected folders (such as Desktop and Documents) when a storage scan covers the whole disk; without it, those folders count as unreadable.
- Not tested on a real tailnet: the plane's own Tailscale connection and HTTPS with this release, the dashboard's HTTPS switch and device list, and beta.5 and beta.6 together. The dashboard's metrics and Storage page have run only on mock data, and automatic storage scans only in automated tests. The speed of big files was measured with the plane on a Mac and both nodes on one distant Linux server, without the plane's own Tailscale connection; continuing a cut-off file was tested only with the plane and a node in one process, on macOS and Windows 11 (arm64). Also not tried: the Windows PATH entry with a real install, update or uninstall, and `fleet plane mcp` with Codex after a reboot.

## v0.1.0-beta.5 (2026-12-21)

### Upgrading from beta.4

- Run `fleet plane update` (or use the dashboard's Plane page), then `fleet node update --all`.
- The plane's database moves to schema version 4 on its first start. An older plane then refuses to start on it ("database schema v4 is newer than this build"), so you can't go back to beta.4 with the same state folder.
- `fleet_copy` needs this release on the node it copies to. An older node refuses the copy.

### Added

- The dashboard can also be opened from other devices on your tailnet, at the plane's `https://` MagicDNS name. It is off until the plane's service runs with `--https` (`fleet plane service install --https`). A device that opens it is refused at first, and the page shows its Tailscale ID; allow it on the plane's machine with `fleet plane dashboard allow <tailscale-id>`. `fleet plane dashboard list` shows the allowed devices and `fleet plane dashboard revoke` removes one. A device keeps access while it stays on the same Tailscale user or tags. Fleet nodes may not open it. `http://localhost:7700` works as before.
- `fleet_copy` copies a file or directory from one node to another. The data goes through the plane and is not stored there. Nothing at the destination is deleted, except an empty folder where a file goes; files with the same name are overwritten. A directory copy leaves out `.git` directories and empty subdirectories. Symlinks that may lead outside the destination, and on Windows symlinks the destination can't create, are left out and listed as skipped. A copy within one node is refused: use `cp` (`Copy-Item` on Windows) with `fleet_exec`.

### Security

- `fleet_download` and `fleet_copy` no longer create a symlink from the sending node whose target is absolute or may lead outside the destination (`..` past its top, `..` after another part of the target, or a link already in the destination that leads outside); they list it as skipped. The receiving side also stops a transfer whose files hold more than `max_mb`, whatever the sending node sent. Before, a node could put a link to anywhere on the plane's machine into the download folder. On Windows, `fleet_download` now also lists the symlinks the plane's machine can't create, which it left out without a word. `fleet_sync` still creates the source's links as they are.
- A remote MCP token can no longer use the plane's own machine: its built-in node, or another node there that the plane recognises by tailnet address or hostname. It misses a node there with a different hostname whose Tailscale runs without a network interface (userspace networking). A node that has not connected since the plane started is refused to tokens until it does.

### Fixed

- The Claude Code command in the README, the setup guide, the CLI help and the dashboard's Connect page now registers Fleet for all folders (`claude mcp add --scope user`). Without it, Fleet worked only in the folder where you ran the command. A registration made with the old command still applies to that folder only. Codex has no such option and is unchanged.
- `fleet plane mcp` waits up to 30 seconds for a plane that is still starting, so an agent started at login gets its Fleet tools.
- Windows: PowerShell errors arrive as plain text, not as `#< CLIXML`, and without colour codes in PowerShell 7.
- Windows: a PowerShell command whose last statement fails now exits 1 and stops a command list. Before, `Write-Error` or `Get-Item` on a missing path as the last statement exited 0. This includes a last statement with `-ErrorAction SilentlyContinue`. A program that writes to a redirected stderr (`2>&1`) and exits 0 still exits 0. In Windows PowerShell 5.1 a last statement that fails without recording an error (`-ErrorAction Ignore`) still exits 0 if such a program wrote to stderr in that statement's `if` condition or in an earlier pass of its loop. A command that leaves through a top-level `return` exits 0 unless a program it ran set a nonzero exit code, even if the returned expression or the statement before it failed (`return (Get-Item nope -ErrorAction Ignore)`). A command made only of named blocks (`begin { } end { }`) no longer parses.
- Windows: elevated PowerShell commands run the way other commands do and give the same exit codes. Before, a program that exited 3 came back as 1; in Windows PowerShell 5.1 a program that wrote to `2>&1` and exited 0 came back as 1; a command ending in `return` or `throw` got PowerShell's own exit code; and after an error that stops a statement (a .NET method that throws, say) the rest of the command still ran. `fleet node approvals` still shows only the command the agent asked to run. While a node and its supervisor run different releases during an update, it shows the whole command line, with the command encoded.
- `fleet_download` no longer deletes a file that stands where a folder goes, or an existing file when a symlink can't be created.
- `fleet_sync` stops with an error on a source folder or file it can't read, instead of deleting the node's copies. Directory copies with `fleet_copy` and `fleet_download` stop on a folder they can't list, instead of leaving it out.
- `fleet_sync` stops with an error when it can't read the destination's `.fleet-sync`, instead of syncing as if `fleet_sync` had not created that destination. This does not apply to the node's workspace itself, home directory or filesystem root, where `fleet_sync` never deletes.
- Ignore and `exclude` patterns with non-ASCII characters, such as `报告.txt`, now match; before, `fleet_sync` could delete such an ignored file on the node.
- Clearer texts for agents: `fleet_sync`'s `delete` says it only deletes at paths an earlier sync wrote, in a destination `fleet_sync` created or found empty; the elevation setting reads "on request, without approval" or "on request, with approval" instead of "always" or "approve"; a background `fleet_exec` says "started in the background" instead of "still running after 0ms".

### Changed

- `fleet node update` waits up to two minutes for each node to restart and reconnect, and reports the version it came back on. It fails if a node does not come back, or comes back on a release other than the one it was sent, and the audit log records that. A build without a release signature counts any reconnect as success. With `--all` the nodes update in parallel. The dashboard's update buttons wait the same way.
- A node given by a hostname that several nodes share must now be given by its ID.
- `fleet_sync` deletes a file on the node only if an earlier sync wrote a file at that path and the source no longer has it. Files at other paths, such as logs and reports made on the node, are kept even when the ignore rules don't cover them, and so is a file that was already there, even with the same content as the source's, unless a later sync writes it. The destination's `.fleet-sync` now lists the paths syncs wrote. In a destination an older node synced, the files already there are kept the same way. A `.fleet-sync` whose first line isn't `fleet_sync`'s note is left in place, and that destination counts as not created by `fleet_sync`. Files named `.fleet-sync`, in any letter case and at any depth, are no longer sent; directory copies with `fleet_copy` and `fleet_download` leave them out too. A file on the node in the way of a new folder from the source is no longer replaced, unless a sync wrote it and `delete` is on: the sync stops at that path, and files it wrote before that stay. Nodes need this release for it; an older node still deletes every file the source no longer has, except ignored ones, in a destination `fleet_sync` created or found empty, and none of those with `delete: false`. In any destination, also with `delete: false`, an older node still replaces a file in the way of a new folder from the source.

### Known issues

- `fleet_sync` lists the files it wrote by path: a file the node later makes at a path an earlier sync wrote, which the source no longer has, can be deleted by a later sync.
- Not tested outside automated tests: the tailnet dashboard on a real tailnet or in a browser, a real remote MCP client, `fleet_copy` between real machines, the new `fleet_sync` delete rule through a real node, a plane on Windows, and `fleet node update` waiting for a real node. Elevated PowerShell commands: the tests that run their command line are in the suite CI runs on Windows, and were run by hand on one Windows 11 ARM64 VM (Windows PowerShell 5.1 and PowerShell 7.7.1); a few more cases were checked only by hand on that VM. None went through a real supervisor or its approval prompt. On Linux nodes the new features were only compiled and vetted, not run.

## v0.1.0-beta.4 (2026-12-18)

### Security

- The plane refuses to run commands (`fleet_exec`, `fleet_exec_many`, `fleet_job`, `fleet_shell`, `fleet_snapshot`) on a node older than v0.1.0-beta.2, which could show part of a secret where it cuts output. Update it with `fleet node update <node>`; updating, the file tools and lists still work there, and a running job can still be cancelled.

### Fixed

- Windows: the `fleet` command no longer keeps running the old plane after an update, and `fleet plane service install` typed through it registers `fleet-plane.exe`. If you installed beta.2 or beta.3 from a PowerShell that was not elevated, delete `fleet.exe` from the install folder (`%LOCALAPPDATA%\Programs\Fleet` unless you set `FLEET_INSTALL_DIR`) and run the install script again once; updating alone does not repair it.
- Windows: Ctrl+C no longer ends `fleet` before the command it forwarded to has finished.
- Windows: a plane service that crashed or was killed is started again within about five minutes, and runs at normal priority instead of below normal. An installed service gets both when you run `fleet plane service install` again in an elevated PowerShell.
- Windows: after the plane updated itself, stopping its service (`fleet plane service install` or `uninstall`, the install script) left the plane running without a service, and the next start failed. The updated plane now ends with the service's process. A plane updated from beta.3 or older still runs the old way until its service is restarted: after that update, restart Windows or end `fleet-plane.exe` in Task Manager, then run `fleet plane service install` in an elevated PowerShell.
- Windows: `fleet plane service uninstall` can no longer leave a plane running that the task scheduler started at that moment.
- `fleet plane serve` refuses to start on a state folder another plane is already serving, before it opens the database. It waits up to five seconds for a plane that is stopping.
- Windows: the plane's install script no longer fails for an account that has no user `Path`, over a running plane with `FLEET_NO_SERVICE=1`, or in a folder with `[` or `]` in its name.
- Windows: `fleet node approvals` shows the PowerShell script the agent asked to run, not an encoded blob.
- The audit log records node updates and elevation changes made from the command line as `cli`, not `dashboard`.
- `fleet plane service status` no longer shows an old Tailscale login link when the plane service is not running.
- `FLEET_PRERELEASE=0` (or `false`, `no`) keeps the install scripts on full releases instead of turning pre-releases on.
- Windows: `fleet plane service status` and `uninstall` recognise a missing service when Windows uses a language other than English.
- Windows: where `fleet.exe` is a hard link, `fleet`, `fleet help`, `fleet version` and a mistyped command keep behaving as `fleet` after an update, not as `fleet plane` or `fleet node`, once `fleet.exe` itself is from this release or later. An older hard-linked `fleet.exe` keeps the old behaviour until you replace it as described above.

## v0.1.0-beta.3 (2026-12-14)

### Upgrading from beta.2

- Run `fleet plane update` (or use the dashboard's Plane page), then `fleet node update --all`.
- Windows nodes: the node now refuses a state folder (`C:\ProgramData\fleet-node`) that is a link, has an unexpected owner or is open to other users. A folder a beta.2 install created is accepted. If the service or `fleet-node install` refuses yours, run the install again as the administrator who installed it to keep the pairing, or delete the folder and install again.

### Security

- `fleet_sync` refuses a node's request for a path that is not in the source manifest. Before, a compromised node could ask for any file the plane's user can read.
- Windows: a standard user who created the node's state folder before the install could control the node's settings. The folder is now created owned by Administrators and locked to SYSTEM and Administrators, and an existing one is refused unless it already is.
- Windows: an elevated command that times out or is cancelled has its child processes killed too. Before, they kept running as SYSTEM.
- `fleet node approvals` shows the names of the environment variables a waiting command sets, and quotes its text so control characters can't hide part of it.

### Fixed

- Revoking a node no longer refuses another node that is registering at that moment.
- Windows on ARM64: the install scripts and the dashboard's push install pick the arm64 binary from an x64 PowerShell too.
- Windows: the install scripts no longer stop at the first progress line when PowerShell's error stream is redirected.
- An elevated command that timed out is reported as timed out, not as "did not run".
- A `fleet_snapshot` that times out returns an error with the output so far, instead of a result that looks complete.
- `fleet node status` as a non-admin points at the service's pairing instead of saying the node is not paired.
- `fleet node approvals deny` says "denied".
- The node logs elevated commands that were cancelled.
- `fleet plane update` from the CLI is recorded in the audit log, as updates from the dashboard are.
- A node refuses a result over 16 MiB before sending it. Before, the plane refused it but the node still streamed all of it. Nodes older than this release still do.

### Changed

- FLEET_SETUP.md installs the plane with the install script, and says what secret redaction does and doesn't guard against.
- Release notes on GitHub include the release's section of this file.

### Known issues

- If a `fleet-node` you placed beside the plane fails to update with it, the update prints a note and leaves the old one in place. Run `fleet plane update` again: it reports the plane as current and retries the node binary. The dashboard can't retry it. The install scripts don't put a `fleet-node` there.
- `fleet plane update` from the CLI is in the audit log only when a plane is running, and not for the update from beta.2 to this release.
- A node's elevation setting defaults to `always`: the plane can run commands as root or SYSTEM there, and install node builds without a release signature.
- The dashboard has no sign-in and is reachable on localhost only.
- Windows plane install and self-update are untested, and the Windows fixes above were checked in CI only, not yet on a Windows machine.

## v0.1.0-beta.2 (2026-12-13)

### Upgrading from beta.1

- beta.1 has no `fleet plane update`. Stop any `fleet plane serve` running in a terminal, then re-run the install script on the main machine; it installs the new plane and starts it as a background service.
- Then update the nodes: `fleet node update --all`, or **Update all** on the dashboard's Machines page. Update them right after the plane: older nodes can show a fragment of a secret where output is cut.

### Added

- **Plane as a background service:** `fleet plane service install|uninstall|status` (launchd on macOS, a systemd user unit on Linux, a Scheduled Task on Windows). The install scripts start it and restart it on upgrade.
- **`fleet plane update`:** updates the plane to the newest release or `--version`, from the CLI or the dashboard's new Plane page. It checks the signature and hash, refuses downgrades, test-runs the new binary and restarts in place.
- **`fleet node update <node>... | --all`:** node updates moved here from `fleet plane update`. The dashboard gains **Update all**.
- **Node releases without a plane release:** a release can carry node binaries, plane binaries or both. The signed manifest states which planes may hand out its node binaries, and the plane hands out the newest compatible one. `--node-release latest|own|vX.Y.Z` pins it.

### Changed

- The landing page is redesigned.
- Revoking a node disconnects it before deleting it, and refuses its reconnects until done.
- `fleet-node` rejects stray `approvals` arguments and unknown `service` actions with a usage error.
- Releases are signed in a CI job that runs no dependency code.

### Fixed

- Node sessions no longer stall: cancels and disconnects unblock reads, a stuck call is aborted, and reconnects back off until a session is stable.
- MCP calls over stdio and HTTP honour cancellation, and in-flight requests are capped.
- The shell session limit is enforced, and shell and snapshot commands are cancelled on shutdown.
- Output is withheld while the vault can't be read or a secret can't be decrypted, instead of being shown unredacted.
- Pieces of a secret are redacted where output is cut: dropped middles, job tails, stopped jobs, file ranges and truncated commands.
- `%` and `$` in paths are escaped in the node's systemd unit.

### Known issues

- While a node is being revoked, other nodes registering at that moment are refused and retry.
- If the `fleet-node` beside the plane fails to update, run `fleet plane update` again.
- A result over 16 MiB is refused, but the node finishes streaming it.
- `fleet plane update` from the CLI is not in the audit log; dashboard updates are.
- The dashboard has no sign-in and is reachable on localhost only.
- Windows plane install and self-update are untested.

## v0.1.0-beta.1 (2026-12-01)

First public beta.

- Agents operate paired machines over MCP: run commands, background jobs and shell sessions, read and write files, and sync projects.
- Machines join in one step from the dashboard, and nodes update from it.
- Secrets vault: agents pass `secret://name` references; values are filled in on the node and redacted from output.
- Signed releases: nodes install only updates signed with the release key.
- Audit log of every tool call.
