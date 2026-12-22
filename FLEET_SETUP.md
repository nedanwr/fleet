# FLEET_SETUP.md

Instructions for a coding agent (Claude Code, Codex, Cursor, …) setting up Fleet for its user. Follow the steps in order. Each one says how to check it worked; do not move on until it has. Steps marked **(user)** need the person at the keyboard: ask them, and wait.

Fleet gives you, the agent, tools on the user's other machines over their Tailscale tailnet. You stay on this machine (the *main machine*); each other machine runs a small node. You never get remote credentials, and secret values are filled in on the node and redacted from what you see.

## 0. Before you start

Check what is already there, so you do not redo work:

```sh
fleet version                # prints a version line for each installed part, e.g. "fleet-plane v…, ui embedded"
fleet plane nodes            # works only while the plane is running
tailscale status             # the main machine should already be on a tailnet
```

Fleet is one command, `fleet`, with two parts that ship as separate binaries: `fleet plane …` (the control plane, binary `fleet-plane`) and `fleet node …` (a node, binary `fleet-node`). `fleet` is a link to whichever is installed and runs either part if its binary is beside it or on `PATH`. Older setups may only have `fleet-plane` on `PATH`; it accepts the same commands (`fleet-plane nodes`), so substitute it for `fleet plane` if `fleet` is missing.

If `fleet plane nodes` lists machines, Fleet is already set up: skip to step 4.

You need:

- A Tailscale account and tailnet. The main machine does not have to run Tailscale itself (the plane joins as its own device), but every other machine does; the node installer sets it up there.
- Admin rights (sudo, or an elevated PowerShell) on each machine you add. Fleet never asks for them again after install.

## 1. Install the plane

Run the install script. It installs the newest full release that has a `fleet-plane` for this machine (a pre-release only while no full release exists, or with `FLEET_PRERELEASE=1`; a given one with `FLEET_VERSION=vX.Y.Z`), checks it against the release's `SHA256SUMS`, and puts `fleet-plane` and the `fleet` link in `~/.local/bin` on Linux and macOS, or `%LOCALAPPDATA%\Programs\Fleet` on Windows (or `$FLEET_INSTALL_DIR`):

```sh
curl -fsSL https://fleet.nedanwr.dev/install | sh     # Linux, macOS
irm https://fleet.nedanwr.dev/install.ps1 | iex       # Windows PowerShell
```

It then starts the plane as a background service, which is step 2; set `FLEET_NO_SERVICE=1` to skip that. If it prints a Tailscale login URL, handle it as step 2 says.

To build from source instead (Go and pnpm needed): `make web build`, then use `bin/fleet` (linked to `bin/fleet-plane`), and `make build-all` so the plane has node binaries to hand out.

**Check:** `fleet plane version` prints a version and `ui embedded`.

## 2. Start the plane **(user, once)**

The plane must keep running, so install it as a background service. It runs as the current user, starts at login (or boot), restarts if it exits, and joins the tailnet as `fleet`:

```sh
fleet plane service install
```

On Windows, run it from an elevated PowerShell. It takes the same flags as `fleet plane serve` (for example `--node-binaries <dir>` or `--https`). Running it again restarts the service on the current binary, keeping its flags unless you pass new ones. If the user installed with the install script, the service may already be running: check `fleet plane service status` first.

On first start the plane needs a Tailscale login. Run without a terminal (as you do), `service install` prints the login URL (`https://login.tailscale.com/…`) and returns. **Ask the user to open it** and approve the device, then run `fleet plane service status` until it says the plane is answering; it shows the URL again while the login is pending. Alternatively the user can create an auth key in the Tailscale admin console and run `TS_AUTHKEY=tskey-… fleet plane serve` once in the foreground to log in, stop it, then install the service.

- On Linux, if `service install` prints a note about `loginctl enable-linger`, relay it: without it the plane stops when the user logs out.
- On macOS over SSH only (no desktop login), a per-user service cannot be loaded; use `fleet plane serve` in `tmux` instead.
- If you cannot install a service at all, run `fleet plane serve` somewhere it survives your session (a terminal tab the user keeps open, or `tmux`).

**Check:** `fleet plane service status` says `running` and `answering` (or, in the foreground, the log reaches `plane ready` and `dashboard ready`); `fleet plane nodes` lists this machine (the plane adds it as a node automatically). The dashboard is at <http://localhost:7700>.

## 3. Connect yourself

Register Fleet as an MCP server in your own harness, then restart or reload so the tools appear:

```sh
claude mcp add --scope user fleet -- fleet plane mcp  # Claude Code
codex mcp add fleet -- fleet plane mcp      # Codex
```

Cursor: add `{"mcpServers": {"fleet": {"command": "fleet", "args": ["plane", "mcp"]}}}` to `~/.cursor/mcp.json`.

If you run on a *different* machine on the tailnet, use the HTTP endpoint instead: the plane must serve HTTPS (the dashboard's **Plane** page switches it, or start it with `--https`), and you need a token (`fleet plane mcp-token create <name>`, or the dashboard's **Connect agent** page, which also shows the exact snippet per agent; both only on the plane's machine):

```sh
claude mcp add --transport http --scope user fleet https://fleet.<tailnet>.ts.net/mcp --header "Authorization: Bearer <token>"
```

A token cannot use the plane's own machine: its built-in node, or another node there that the plane recognises by tailnet address or hostname. It misses a node there with a different hostname whose Tailscale has no network interface (userspace networking).

**Check:** you have tools named `fleet_machines`, `fleet_exec` and so on. Call `fleet_machines`: it lists at least the main machine.

## 4. Add the user's other machines

Ask the user which machines to add, and how each is reachable. Then pick one way per machine:

- **Over SSH (one step, preferred when the user can already `ssh` to it without a password):**

  ```sh
  fleet plane install <ssh-host>                   # a Host from ~/.ssh/config, or user@host
  ```

- **Pull, run on the machine itself (user, as root or in an elevated PowerShell):** run `fleet plane token` and give the user the command it prints, one of:

  ```sh
  curl -fsSL http://fleet.<tailnet>.ts.net/install | sh -s -- --token <token>                 # Linux, macOS
  & ([scriptblock]::Create((irm http://fleet.<tailnet>.ts.net/install.ps1))) -Token <token>     # Windows
  ```

  Tokens are single use and expire after 15 minutes.

The installer asks one question: which user agent commands run as. Recommend the default, a new dedicated `fleet` user. Running as root (`--run-as root --allow-root`) removes all privilege separation; do not choose it on the user's behalf.

**Check:** `fleet_machines` lists the new machine as online with its OS. Then run something harmless on it with `fleet_exec`, such as `uname -a` (or `$PSVersionTable` on Windows).

## 5. Tell the user about the settings that matter

You do not change these yourself; tell the user they exist and where:

- **FLEET.md**, per machine (dashboard, or `fleet plane note <machine> --set "…"`): a note you read before acting there, such as "build box; never touch /data". Offer to draft one from what you learn about each machine.
- **Elevation**, per machine (dashboard, or `fleet plane elevation <machine> always|approve|off`): whether commands you run with `elevate: true` (or `sudo …`) run as root. `always` is the default; `approve` makes each one wait for an admin on that machine (`fleet node approvals`); `off` refuses them.
- **Secrets** (`fleet plane secret set <name> --node <machine>`, value read from stdin): you pass them as `env: {"NAME": "secret://<name>"}`; the node fills in the value and it is redacted from the output you get. Redaction guards against accidents, not against a command that prints the value in another form (encoded, say), so do not run one. Ask the user to set them; never ask them to paste a secret to you.

## 6. Keep Fleet up to date

Update the plane first. The dashboard's **Plane** page says when a newer release is out and updates and restarts the plane with one button; or run:

```sh
fleet plane update
```

It checks the release's signature, replaces the plane's binary and restarts the plane in place (the background service keeps its flags). `fleet plane update --check` only reports whether a release is out.

Then nodes: when the dashboard shows **update available** on machines (or `fleet plane nodes` does), the user can press **Update all** on the Machines page, update one from its page, or run, where the plane runs:

```sh
fleet node update --all          # or name nodes
```

Nodes restart on the new binary and reconnect by themselves. A node only installs a binary signed by the Fleet release key, unless its elevation setting is `always` (the plane could already run anything as root there).

Node fixes can ship without a plane update, so nodes may be offered (and run) a newer version than the plane; the dashboard says **update to vX** and marks such nodes **newer than plane**, which is fine. The plane's own machine is the exception: its node runs inside the plane and updates only with `fleet plane update`.

## Using Fleet well

- Call `fleet_machines` first, and `fleet_context` before working on a machine: it returns the machine's profile and its FLEET.md. Follow FLEET.md.
- Batch: `fleet_exec` takes a list of commands or a script and returns per-step results in one call. Use `background: true` for builds and test suites, then `fleet_job` to wait.
- Use `fleet_exec_many` to run the same command on several machines at once, and `fleet_sync` to push a project to a machine before building it there.
- Long output is trimmed to head and tail with a handle; fetch more with `fleet_output` rather than re-running.
- Windows machines use PowerShell syntax; `fleet_machines` says each machine's shell.

## Troubleshooting

| Symptom | Check |
| --- | --- |
| `fleet: command not found`, or `fleet plane …` says the plane is not installed | `fleet` is a link beside the binary: `ln -s fleet-plane fleet` in the directory holding `fleet-plane`. A node machine has only `fleet node`; nodes installed before `fleet` existed get the link when they next update. |
| `fleet plane nodes`: "connection refused" or no socket | The plane is not running; check `fleet plane service status` and its log, or start it (step 2). |
| The plane never gets past `joining tailnet` | The Tailscale login URL in its log has not been approved, or `TS_AUTHKEY` is invalid. |
| Installer fails at "Checking Tailscale" | On that machine, run `tailscale up` (user), then rerun the installer. |
| Machine offline in `fleet_machines` | On it: `fleet node status`. If the service is stopped, `sudo fleet node service install`. |
| `fleet_exec` with `elevate: true` is refused | The machine's elevation setting is `off`, or `approve` and nobody approved it in time (`fleet node approvals` on that machine). |
| Update refused: "not from a signed release" | The plane serves a development build. Use release binaries, or set that machine's elevation to `always`. |
| `fleet plane update`: "development build without the release key" | This plane cannot check signatures. Reinstall it with the install script, or pass `--allow-unsigned` (or `--binary <file> --allow-unsigned` for a local build). |
| `fleet node update <node>` says fleet-plane is not installed | Node updates go through the plane: run it on the plane's machine, or use the dashboard. `--binary <file>` installs a binary on this node instead. |
