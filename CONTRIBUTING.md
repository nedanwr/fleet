# Contributing to Fleet

Fleet is pre-alpha. Please open an issue before starting anything large.

## Contributor License Agreement

Outside contributions require signing the [CLA](CLA.md). The first time you
open a pull request, a bot asks you to comment:

> I have read the CLA Document and I hereby sign the CLA

You only need to do this once. Comment `recheck` to re-run the check.

## Layout

| Path | What |
| --- | --- |
| `cmd/fleet-plane` | Control plane binary (`fleet plane`) |
| `cmd/fleet-node` | Node binary, supervisor and worker (`fleet node`) |
| `internal/proto` | Plane–node wire protocol: frame envelope, streaming, version negotiation |
| `internal/gateway` | Pairing and handshake messages, signed payloads, replay checks |
| `internal/transport` | Proto frames over a WebSocket |
| `internal/keys` | Ed25519 key files and fingerprints |
| `internal/store` | Plane SQLite store: join tokens, nodes, keys, profiles |
| `internal/plane` | Node gateway, sessions, revocation, admin socket, tsnet wiring |
| `internal/node` | Node pairing, authenticated connection, reconnect, key rotation |
| `internal/tools` | Catalog of agent-facing tools |
| `internal/fleetcmd` | The `fleet` command: routes `fleet node` and `fleet plane` to their binaries |
| `internal/version` | Build information |
| `web/` | Effect UI dashboard, embedded into `fleet-plane` |

## Building

Requirements: Go (version in `go.mod`), and for the dashboard Node 22+ and pnpm.

```sh
make check      # gofmt, go vet, go test -race
make build      # bin/fleet-plane, bin/fleet-node and bin/fleet for this machine
make build-all  # all 6 release targets into dist/
make web        # compile the dashboard into web/dist before building the plane
```

Binaries are built with `CGO_ENABLED=0` and must stay that way: every
dependency has to be pure Go so one static binary runs on any target.

CI runs the tests on Linux, macOS and Windows, and builds both binaries for
darwin, linux and windows on amd64 and arm64 on every push and pull request.

## Effect UI

Effect UI is in public preview and not on npm. `web/package.json` pins
`@effect/ui` and `@effect/ui-kit` to one commit SHA of
[Effect-TS/ui](https://github.com/Effect-TS/ui) via pkg.pr.new snapshot URLs.
To upgrade, change the SHA in both URLs together and run `pnpm install`. The
framework's own guide ships in `web/node_modules/@effect/ui/AGENTS.md`.
