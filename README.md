# Fleet

Fleet gives the coding agent you already use (Claude Code, Codex, Cursor) hands on your other machines. The agent stays on your main machine with its one login; each remote machine runs only a small Fleet node, reachable over your Tailscale tailnet.

> **Status:** pre-alpha, tracking toward beta.1. Agents can operate paired machines over MCP, sync projects to them and use vault secrets; machines join in one step from the dashboard.

## Why

- **Cross-platform testing:** build on a Mac, then have the agent sync, build and test on Linux and Windows nodes until all are green.
- **Remote diagnosis:** point the agent at a broken VPS without installing an agent, API keys or permissions config on it.
- **Routine ops:** check services, read logs, restart things, move files between machines.

## How it fits together

- **Control plane:** one Go binary on your tailnet serving the web UI, an MCP endpoint, the node gateway, machine registry, secrets vault and audit log.
- **Node:** a single static binary on each machine. A minimal root/SYSTEM supervisor plus an unprivileged worker that does the actual work.
- **Agent:** talks to the plane over MCP. It never connects to nodes directly and never sees remote credentials or secret values.

## Try it

On the main machine, start the plane. It joins your tailnet as `fleet`, opens the dashboard at http://localhost:7700, and adds the main machine itself as a node:

```sh
fleet-plane serve
```

Add other machines on the tailnet from the dashboard's **Add machine** page, either with a one-line install command it generates:

```sh
curl -fsSL http://fleet.<tailnet>.ts.net/install | sh -s -- --token <token>                        # Linux, macOS
& ([scriptblock]::Create((irm http://fleet.<tailnet>.ts.net/install.ps1))) -Token <token>            # Windows, elevated PowerShell
```

or by letting the plane install over SSH with your own ssh config and agent (also `fleet-plane install <ssh-host>`). The installer checks Tailscale (setting it up if needed), asks which user agent commands run as (a new `fleet` user by default), pairs the machine and registers the service. The plane serves node binaries from `--node-binaries <dir>` (the output of `make build-all`).

Connect your agent (the dashboard's **Connect agent** page has snippets for Claude Code, Codex and Cursor, and creates tokens for remote agents):

```sh
claude mcp add fleet -- fleet-plane mcp     # Claude Code
codex mcp add fleet -- fleet-plane mcp      # Codex
```

Agents then get `fleet_machines`, `fleet_context`, `fleet_snapshot`, `fleet_exec`, `fleet_exec_many`, `fleet_job`, `fleet_output`, `fleet_shell`, `fleet_read`, `fleet_write`, `fleet_ls`, `fleet_sync`, `fleet_download` and `fleet_secrets_list`. The dashboard shows each machine's status and profile, edits its `FLEET.md` (the note agents read before acting), sets its elevation setting, and shows the audit log of everything agents did. A remote agent on the tailnet can use `https://fleet.<tailnet>.ts.net/mcp` with a token (start the plane with `--https`).

Store a secret a node's commands may use without the agent ever seeing it; agents pass it as `env: {"PGPASSWORD": "secret://prod-db"}` and the value is redacted from output:

```sh
fleet-plane secret set prod-db --node vps1   # value read from stdin, never the command line
```

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Outside contributions require signing the [CLA](CLA.md).
