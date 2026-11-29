# Fleet

Fleet gives the coding agent you already use (Claude Code, Codex, Cursor) hands on your other machines. The agent stays on your main machine with its one login; each remote machine runs only a small Fleet node, reachable over your Tailscale tailnet.

> **Status:** pre-alpha, tracking toward beta.1. Agents can operate paired machines over MCP, sync projects to them and use vault secrets; node install is still manual.

## Why

- **Cross-platform testing:** build on a Mac, then have the agent sync, build and test on Linux and Windows nodes until all are green.
- **Remote diagnosis:** point the agent at a broken VPS without installing an agent, API keys or permissions config on it.
- **Routine ops:** check services, read logs, restart things, move files between machines.

## How it fits together

- **Control plane:** one Go binary on your tailnet serving the web UI, an MCP endpoint, the node gateway, machine registry, secrets vault and audit log.
- **Node:** a single static binary on each machine. A minimal root/SYSTEM supervisor plus an unprivileged worker that does the actual work.
- **Agent:** talks to the plane over MCP. It never connects to nodes directly and never sees remote credentials or secret values.

## Try it

On the main machine, start the plane (it joins your tailnet as `fleet`) and connect your agent:

```sh
fleet-plane serve
claude mcp add fleet -- fleet-plane mcp     # Claude Code
codex mcp add fleet -- fleet-plane mcp      # Codex
```

On each other machine on the tailnet, as root (an elevated administrator on Windows):

```sh
fleet-plane token                           # on the main machine: prints the pair command
fleet-node pair --token <token>
fleet-node service install
```

Agents then get `fleet_machines`, `fleet_context`, `fleet_snapshot`, `fleet_exec`, `fleet_exec_many`, `fleet_job`, `fleet_output`, `fleet_shell`, `fleet_read`, `fleet_write`, `fleet_ls`, `fleet_sync`, `fleet_download` and `fleet_secrets_list`. Give a machine a note agents read before acting with `fleet-plane note <node> --file FLEET.md`, and review what agents did with `fleet-plane audit`. A remote agent on the tailnet can use `https://fleet.<tailnet>.ts.net/mcp` with a token from `fleet-plane mcp-token create <name>` (start the plane with `--https`).

Store a secret a node's commands may use without the agent ever seeing it; agents pass it as `env: {"PGPASSWORD": "secret://prod-db"}` and the value is redacted from output:

```sh
fleet-plane secret set prod-db --node vps1   # value read from stdin, never the command line
```

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Outside contributions require signing the [CLA](CLA.md).
