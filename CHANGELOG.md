# Changelog

Notable changes in each release. Versions follow [semantic versioning](https://semver.org); before 1.0, minor releases may change commands and behaviour. Release binaries are on the [releases page](https://github.com/nedanwr/fleet/releases).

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
