# Homestead

Homestead turns the computers in a home into one small cluster you manage
from one place. Run it on the Raspberry Pis, Linux boxes, and Macs in your
house. They find each other on the network, and you get a single web page,
API, and command-line tool for all of them. It will run containers and
programs across them and keep them running.

Think of it as a little like Kubernetes, but for a house: not mission
critical, and built to be easy to manage rather than highly available.
When a machine is down, its work waits, the web page says why, and you
decide what to do.

"Homestead" is a working name.

## Status

**Early, and not usable yet.** There is no daemon to run. Work is on the
first of five projects, the cluster core, on the
[`cluster-core`](https://github.com/szatmary/homestead/tree/cluster-core)
branch. The cluster core covers:

- machines finding each other;
- joining a new machine by approving it on the web page;
- choosing a leader;
- a replicated store;
- certificates and encrypted secrets;
- the API;
- a bare web page and a command-line tool.

It is done when three machines find each other, and unplugging the leader
makes another take over with the same state.

The other projects, in order: remote access (a shell on any node, and an MCP
server), workloads (Podman quadlets and plain programs), storage, and the
full web UI.

## How it works

- **One daemon per machine, one port.** Each machine runs the `homestead`
  daemon. Node-to-node traffic, the API, and the web page all share port
  7443. Scripts can call the API too: see [docs/api.md](docs/api.md).
- **A leader without voting.** Each node ranks itself by a priority you set,
  how capable the machine is, and its ID. The best-ranked live node that is
  allowed to lead becomes leader. No majority is needed, so a two-machine
  cluster works.
- **A store that merges.** Settings, the member list, and secrets live in a
  small replicated store. Every record carries a version stamp. When two
  halves of a split network meet again, they merge record by record, and
  removing a machine is permanent.
- **Joining needs your approval.** A new machine shows a six-digit code.
  You check that the web page shows the same code, then approve it.
- **Every node checks every peer.** A node accepts another only if its
  certificate comes from the cluster's CA and its key matches the member
  list.
- **Secrets are encrypted.** Each value is encrypted with a data key, and
  that key is wrapped separately for each machine that may read it.
- **Post-quantum cryptography is required.**
  - Every connection uses TLS 1.3 with hybrid ML-KEM key exchange.
  - Node identity uses ML-DSA certificates.
  - Browsers are shown an ECDSA certificate from a separate web-only CA,
    because they cannot verify ML-DSA yet.
  - The browsers known to make the hybrid ML-KEM key exchange are Chrome
    158, Chromium 150 and Safari 26 (WebKit). `homestead status` names them
    too.

Supported platforms: Linux on arm64 and amd64 (Raspberry Pi included), and
macOS on Apple silicon. Windows is not a goal for now.

## Documentation

- [Storage](docs/storage.md): the folders a container keeps its files in,
  shares, and Synced folders.
- [API](docs/api.md): calling the API from scripts.

## Design documents

- [Architecture](docs/superpowers/specs/2026-12-02-homestead-architecture-design.md):
  the whole system and the five-project build order.
- [Cluster core design](docs/superpowers/specs/2026-12-02-cluster-core-design.md):
  the detailed design of the first project.
- [Cluster core plan](docs/superpowers/plans/2026-12-03-cluster-core.md):
  the task-by-task implementation plan.

## Building and testing

You need Go 1.27 or later. Generated protobuf code is committed, so
`make gen` is needed only after changing a `.proto` file.

```sh
make test                 # run the test suite
make gen                  # regenerate gen/ and web/src/gen from proto/
make remote-test HOST=pi  # cross-compile the tests and run them on a Linux machine over SSH
```

`make remote-test` builds for arm64 by default; add `ARCH=amd64` for an
Intel or AMD machine. The test binaries run in a temporary directory, which
is removed afterwards.

The targets that build the daemon and web page (`make build`, `make cross`)
arrive with the daemon later in the cluster core.

## Layout

| Path | What it holds |
|---|---|
| `cmd/homestead` | The single binary: daemon and command-line tool |
| `internal/` | The packages: store, version stamps, CA, secrets, transport, membership, and more |
| `proto/homestead/v1` | The protobuf schema for records and node-to-node calls |
| `gen/`, `web/src/gen/` | Code generated from the schema (Go and TypeScript) |
| `docs/superpowers/` | Design documents and implementation plans |

## License

No license has been chosen yet.
