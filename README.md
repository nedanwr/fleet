# Fleet

Fleet gives the coding agent you already use (Claude Code, Codex, Cursor) hands on your other machines. The agent stays on your main machine with its one login; each remote machine runs only a small Fleet node, reachable over your Tailscale tailnet.

> **Status:** v0.1, pre-1.0: commands and behaviour can still change between releases. Agents can operate paired machines over MCP, sync projects to them and use vault secrets; machines join in one step from the dashboard, and the plane and nodes update from it. See [CHANGELOG.md](CHANGELOG.md) for what each release changed.

**Setting Fleet up with an agent?** Point it at [FLEET_SETUP.md](FLEET_SETUP.md); it walks through the whole install and checks each step.

## Why

- **Cross-platform testing:** build on a Mac, then have the agent sync, build and test on Linux and Windows nodes until all are green.
- **Remote diagnosis:** point the agent at a broken VPS without installing an agent, API keys or permissions config on it.
- **Routine ops:** check services, read logs, restart things, move files between machines.

## How it fits together

- **Control plane:** one Go binary on your tailnet serving the web UI, an MCP endpoint, the node gateway, machine registry, secrets vault and audit log.
- **Node:** a single static binary on each machine. A minimal root/SYSTEM supervisor plus an unprivileged worker that does the actual work.
- **Agent:** talks to the plane over MCP. It never connects to nodes directly and never holds remote credentials. Secret values are filled in on the node and redacted from output; that guards against accidental exposure, not against a command that prints a value in another form (encoded, say).

Both are typed as one command, `fleet`: `fleet plane …` for the control plane and `fleet node …` for the node. They ship as separate binaries (`fleet-plane` and `fleet-node`), so a node never carries the plane; install one or both, and `fleet` (a link the node installer makes, or you make for the plane) runs whichever role you name. A machine that only has the node answers `fleet plane …` with how to install the plane.

## Try it

On the main machine, start the plane. It joins your tailnet as `fleet`, opens the dashboard at http://localhost:7700, and adds the main machine itself as a node. The install scripts start it as a background service for you, and restart it on the new binary when they upgrade it; otherwise:

```sh
fleet plane service install   # in the background, at login or boot; prints the Tailscale login link on first start
fleet plane serve             # or in the foreground, in this terminal
```

The service runs as you (a launchd agent on macOS, a systemd user unit on Linux, a Scheduled Task on Windows, registered from an elevated PowerShell), so the main machine's local node runs agent commands as you, as `serve` would. `install` takes `serve`'s flags; run it again to restart the service, keeping its flags unless you give new ones. `fleet plane service status` shows whether it is running and where it logs, and `fleet plane service uninstall` removes it. The scripts leave the service alone when run as root, from an unelevated PowerShell, or with `FLEET_NO_SERVICE=1`. They install the newest full release that has a `fleet-plane` for the machine (pre-releases with `FLEET_PRERELEASE=1`, or while no full release exists; a given one with `FLEET_VERSION=vX.Y.Z`).

Add other machines on the tailnet from the dashboard's **Add machine** page, either with a one-line install command it generates:

```sh
curl -fsSL http://fleet.<tailnet>.ts.net/install | sh -s -- --token <token>                        # Linux, macOS
& ([scriptblock]::Create((irm http://fleet.<tailnet>.ts.net/install.ps1))) -Token <token>            # Windows, elevated PowerShell
```

or by letting the plane install over SSH with your own ssh config and agent (also `fleet plane install <ssh-host>`). The installer checks Tailscale (setting it up if needed), asks which user agent commands run as (a new `fleet` user by default), pairs the machine and registers the service. The plane serves node binaries from `--node-binaries <dir>` (the output of `make build-all`).

Connect your agent (the dashboard's **Connect an agent** page, linked from **Plane**, has snippets for Claude Code, Codex and Cursor, and, opened on the plane's machine, creates tokens for remote agents):

```sh
claude mcp add --scope user fleet -- fleet plane mcp  # Claude Code
codex mcp add fleet -- fleet plane mcp      # Codex
```

Agents then get `fleet_machines`, `fleet_context`, `fleet_snapshot`, `fleet_metrics`, `fleet_storage`, `fleet_exec`, `fleet_exec_many`, `fleet_job`, `fleet_output`, `fleet_shell`, `fleet_read`, `fleet_write`, `fleet_ls`, `fleet_sync`, `fleet_download`, `fleet_copy` and `fleet_secrets_list`. The dashboard shows each machine's status and profile, edits its `FLEET.md` (the note agents read before acting), sets its elevation setting, and shows the audit log of everything agents did. A remote agent on the tailnet can use `https://fleet.<tailnet>.ts.net/mcp` with a token (turn HTTPS on in the dashboard's Plane page, or start the plane with `--https`); switching HTTPS off later cuts it off. The Plane page also lets other tailnet devices open the dashboard at that address, once allowed there, but never the plane's own machine. Allow only devices you trust fully: an allowed device controls every machine in the fleet, and so does anything whose traffic leaves through it, such as virtual machines and containers on it. The dashboard at localhost has no sign-in: any user or program on the plane's machine that can reach it, possibly from a container there, can do what it does, including allowing tailnet devices and switching HTTPS. A token cannot use the plane's own machine: its built-in node, or another node there that the plane recognises by tailnet address or hostname. It misses a node there with a different hostname whose Tailscale has no network interface (userspace networking).

Store a secret a node's commands may use without the agent ever seeing it; agents pass it as `env: {"PGPASSWORD": "secret://prod-db"}` and the value is redacted from output:

```sh
fleet plane secret set prod-db --node vps1   # value read from stdin, never the command line
```

## Updates and signed releases

Release binaries are signed: each GitHub release carries `manifest.json` (every binary's SHA-256 under the release version), its Ed25519 signature `manifest.json.sig`, and `SHA256SUMS`. Release builds embed the public key, and a node only installs an update the release key signed, for a version no older than its own. Verify a download by hand with `shasum -a 256 -c SHA256SUMS --ignore-missing`.

Update the plane from the dashboard's **Plane** page (it shows when a newer release is out), or:

```sh
fleet plane update               # the newest release; --version vX.Y.Z for another, --check to only look
```

It downloads the release's `fleet-plane` for this machine, checks it against the signed manifest the same way nodes check theirs (signature, hash, no downgrade without `--allow-downgrade`), makes sure it runs, swaps it in for the binary the plane runs, and restarts the plane in place: the background service keeps its flags, and a plane in a terminal restarts in that terminal. A `fleet-node` next to `fleet-plane` is updated to the same release, if that release has one. Releases without this platform's `fleet-plane` (node-only releases) are never offered as plane updates. For a development build, pass the file: `fleet plane update --binary ./bin/fleet-plane --allow-unsigned`.

Then update nodes from the **Machines** page (**Update all**, or a machine's own page), or where the plane runs:

```sh
fleet node update --all          # or name nodes: fleet node update web-1 db-1
```

The plane streams the node binary it hands out for each machine's platform with an order signed by the plane's key: from `--node-binaries` if set, else the newest node release that works with this plane (see below), downloaded once into its state directory's `bin/<version>/`. The node's supervisor checks that signature, the release signature and the hash, makes sure the binary runs, installs it and restarts. A development build without a release signature is accepted only where the node's elevation setting is `always`, since the plane can already run anything as root there; an admin on any node can install one with `fleet node update --binary <file> --allow-unsigned`. A signed release binary needs no flag: put its `manifest.json` and `manifest.json.sig` next to it, or point `--release` at their directory. `fleet node update` with node names talks to the plane, so it runs where `fleet-plane` is installed; with `--binary` it works on any node.

The plane's own machine is the exception: its node runs inside the plane, so it updates only with `fleet plane update`.

### Node releases and compatibility

Releases share one tag stream (`vX.Y.Z[-pre]`), but a release can carry only node binaries (a node fix without a plane update) or only the plane's. Each manifest has a signed `compat` statement: `min_plane`, the oldest plane that may hand out its node binaries (by default the release itself), and `proto`, the plane-node protocol range its binaries speak. A release plane hands nodes the newest release that has a node binary for their platform and whose compat accepts it (pre-releases only if the plane is one, or none other exists), checking GitHub every few hours; offline, it keeps the one it found last, or its own release's. Older manifests without `compat` go with their own plane only, and nodes of any version still verify the new manifests. A node is offered an update only to a newer version, so nodes may run newer than the plane.

Pin it with `fleet plane serve --node-release`: `latest` (default), `own` (the plane's own release, as before), or a version such as `v0.2.1`. `--node-binaries <dir>` overrides both.

### Cutting a release

Maintainers push a version tag; the release workflow builds, signs (`cmd/fleet-release`) and publishes it. An annotated tag can narrow it:

```sh
git tag -a v0.2.1 -m "Fix the node's file sync

component: node
min-plane: v0.2.0"
```

`component:` is `node`, `plane` or `all` (the default, and what a lightweight tag gets); `min-plane:` defaults to the release itself, so set it to ship a node fix to planes already out. Raise it (or change the protocol range) whenever new nodes need a newer plane. `make release COMPONENTS=node MIN_PLANE=v0.2.0` does the same locally.

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Outside contributions require signing the [CLA](CLA.md).
