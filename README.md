# Fleet

Fleet gives the coding agent you already use (Claude Code, Codex, Cursor) hands on your other machines. The agent stays on your main machine with its one login; each remote machine runs only a small Fleet node, reachable over your Tailscale tailnet.

> **Status:** pre-alpha. Nothing here is usable yet. Work is tracking toward beta.1.

## Why

- **Cross-platform testing:** build on a Mac, then have the agent sync, build and test on Linux and Windows nodes until all are green.
- **Remote diagnosis:** point the agent at a broken VPS without installing an agent, API keys or permissions config on it.
- **Routine ops:** check services, read logs, restart things, move files between machines.

## How it fits together

- **Control plane:** one Go binary on your tailnet serving the web UI, an MCP endpoint, the node gateway, machine registry, secrets vault and audit log.
- **Node:** a single static binary on each machine. A minimal root/SYSTEM supervisor plus an unprivileged worker that does the actual work.
- **Agent:** talks to the plane over MCP. It never connects to nodes directly and never sees remote credentials or secret values.

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Outside contributions require signing the [CLA](CLA.md).
