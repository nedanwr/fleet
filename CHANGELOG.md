# Changelog

Notable changes in each release. Versions follow [semantic versioning](https://semver.org); before 1.0, minor releases may change commands and behaviour. Release binaries are on the [releases page](https://github.com/nedanwr/fleet/releases).

## Unreleased

### Upgrading from beta.2

- Run `fleet plane update` (or use the dashboard's Plane page), then `fleet node update --all`.

### Fixed

- `fleet_sync` refuses a node's request for a path that is not in the source manifest. Before, a compromised node could ask for any file the plane's user can read.

### Changed

- FLEET_SETUP.md installs the plane with the install script, and says what secret redaction does and doesn't guard against.
- Release notes on GitHub include the release's section of this file.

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
