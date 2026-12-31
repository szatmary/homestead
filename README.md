# Homestead

Homestead turns the computers in a home into one small cluster you manage
from one place. Run it on the Raspberry Pis, Linux boxes and Macs in your
house. They find each other on the network, and you get one web page, API
and command-line tool for all of them. It runs containers across them and
keeps them running.

Think of it as a little like Kubernetes, but for a house: not mission
critical, and built to be easy to manage rather than highly available.
When a machine goes down, its containers start on another after five
minutes, or wait for it if you said so, and the web page says why.

## Status

**Early.** It works today:

- Machines find each other on the local network, and join once you approve
  them on the web page.
- A leader is chosen without voting, and a small replicated store keeps the
  cluster's settings, members and secrets.
- One web page, an [API](docs/api.md) and a command-line tool manage it all.
- **Containers** are Podman Quadlet files. Rules in the file say how many
  copies run, on which machines, and whether a copy moves when its machine
  goes away.
- **Storage:** a container's folders can stay on its machine, use a network
  folder on another machine, or be kept in sync on the machines that store
  the CA ([Storage](docs/storage.md)).
- **Devices,** such as GPUs, can be shared with containers.
- **Images:** have the cluster build your own images from git
  repositories, or push them to its
  registry, and run them like any other ([Recipes](docs/recipes.md),
  [Registry](docs/registry.md)).
- **Assistants,** such as Claude, can see and run the cluster through an MCP
  server ([Assistants](docs/mcp.md)).
- The **Doctor** checks what each machine needs to run containers, and lists
  only what to change, and old images to delete. A small
  root helper, `homestead-fix`, sets up what it can.
- The daemon runs as an account of its own, `homestead`, not as root.

Not yet:
- containers on Macs;
- plain programs outside containers;
- a shell on any node.

## Installing

A single command installs Homestead, and another updates it everywhere. You can
also [build it from source](#from-source).

Read [SECURITY.md](SECURITY.md) first. It says what Homestead protects
today, and what it doesn't yet.

1. **Start the cluster.** On the first machine:

   ```sh
   curl -fsSL https://github.com/szatmary/homestead/releases/latest/download/install.sh | sh
   ```

   The installer says what it will do, and waits for RETURN. It checks its
   download, puts Homestead in `/usr/local/bin`, runs it as a system service,
   installs Podman if it is missing, and starts a cluster.
2. **Set the admin password at once.** Open
   `https://<machine>.local:7443`, and set it there. Until you do, anyone
   on your network can manage the cluster.
   - The browser warns about the certificate the first time: the cluster
     signs its own.
   - The browser must make a post-quantum key exchange: Chrome 158,
     Chromium 150 or Safari 26.
   - `https://homestead.local:7443` reaches whichever machine leads.
3. **Add the other machines.** On each:

   ```sh
   curl -fsSL https://github.com/szatmary/homestead/releases/latest/download/install.sh | sh -s -- --join
   ```

   It prints a six-digit code. Approve the machine on the web page when it
   shows the same code. A machine on another network needs a member's
   address: `--join HOST:7443`.
4. **Say what to run:** the web page shows the cluster, and starts, stops
   and removes things. To define them, log in with `homestead login`, then
   use the command line, or an assistant ([Assistants](docs/mcp.md)):
   - containers: `homestead workload add <name>.container`
     ([Containers](docs/containers.md)); set each secret it names first, with
     `homestead secret set NAME`;
   - network folders: `homestead folder add NAME --node NODE --path PATH`;
   - devices: `homestead device list`, then
     `homestead device share NODE PATH NAME`;
   - a node's name or priority: `homestead node set ID`, with the ID
     `homestead nodes` lists.

**To update,** run `homestead update`. The web page's Nodes tab has an
**Update** button too, once a check has found a newer release: a
[daily job](docs/updating.md#checking-every-day) can look for one. It updates
one machine at a time, and stops if one fails. Your containers keep running
([Updating](docs/updating.md)).

v0.1.0 and v0.1.1 can't do that yet: go from them to the next release by
running the installer again on every machine, once. A machine in a cluster stays
in it, and its containers keep running. Machines on different releases work
together, but what a new release adds waits until every machine is updated,
those switched off included.

**To remove a machine,** run `sudo homestead leave`, then
`sudo homestead uninstall`, which says what it left and how to remove that.

Containers run on Linux machines with systemd and Podman 4.9 or later. The
Doctor tab says what a machine lacks. `sudo homestead fix` installs Podman
on Debian 13, Raspberry Pi OS 13, Ubuntu 24.04 and Fedora 40. On another
system, install it yourself, in `/usr`, not `/usr/local`.

A machine with **Store CA** on needs Podman too, a Mac included: it runs
the cluster's services, which keep the Cluster folders, in a Podman
container. On a Mac, `sudo homestead fix` installs Podman 5, and Homestead
makes Podman's Linux VM, which takes 2 GB of memory while it runs.

### From source

You need Go 1.27 or later and npm. `make cross` builds every program for each
system, in `bin/linux-arm64`, `bin/linux-amd64`, `bin/darwin-arm64` (Apple
silicon) and `bin/darwin-amd64` (Intel). Copy all the files of a machine's
folder to it, and there, in the folder that holds them:

```sh
sudo install -m 0755 homestead* /usr/local/bin/
sudo homestead install    # the system service; run it again to update
sudo homestead fix        # Podman, if it is missing
```

Then run `sudo homestead init` on the first machine, and
`sudo homestead join` on each other one, and go on from step 2 above.

## How it works

- **One daemon per machine, two ports.** Each machine runs the `homestead`
  daemon. Node-to-node traffic, the API, the web page and the cluster's
  image registry all share port 7443, and so does MCP, for assistants. Port
  7422 takes git over SSH, for the image recipes: add your key with
  `homestead ssh-key add`, which needs OpenSSH 9.9 or newer to use
  ([Recipes](docs/recipes.md)). The machine itself also pulls the
  registry's images from 127.0.0.1:7445, which nothing off the machine
  reaches. `homestead setting set` changes that port, git's, and the
  services' (7444).
- **A leader without voting.** Each node ranks itself by a priority you set,
  how capable the machine is, and its ID. The best-ranked live node that is
  allowed to lead becomes leader. No majority is needed, so a two-machine
  cluster works.
- **A store that merges.** Settings, the member list, containers and
  secrets live in a small replicated store. Every record carries a version
  stamp. When two halves of a split network meet again, they merge record
  by record, and removing a machine is permanent.
- **Joining needs your approval.** A new machine shows a six-digit code.
  You check that the web page shows the same code, then approve it.
- **Every node checks every peer.** A node accepts another only if its
  certificate comes from the cluster's CA and its key matches the member
  list.
- **Secrets are encrypted.** Each value is encrypted with a data key, and
  that key is wrapped separately for each machine that may read it.
- **Post-quantum cryptography is required.**
  - Every connection uses TLS 1.3 with a hybrid ML-KEM key exchange.
  - Node identity uses ML-DSA certificates.
  - Browsers are shown an ECDSA certificate from a separate web-only CA,
    because they cannot verify ML-DSA yet.

Homestead runs on Linux on arm64 and amd64 (Raspberry Pi included), and on
macOS. Windows is not a goal for now.

## Documentation

- [Containers](docs/containers.md): the file that defines a container.
- [Storage](docs/storage.md): the folders a container keeps its files in,
  network folders, and Cluster folders.
- [Recipes](docs/recipes.md): git repositories the cluster builds your images from.
- [Registry](docs/registry.md): pushing your own images, and running them.
- [Jobs](docs/jobs.md): calls the cluster makes at set times, as a daily check
  for newer images.
- [Updating](docs/updating.md): new releases of Homestead, on every machine.
- [API](docs/api.md): calling the API from scripts.
- [Assistants](docs/mcp.md): connecting an assistant, such as Claude, over MCP.
- [Security](SECURITY.md): what Homestead protects, what it doesn't yet, and
  how to report a problem.
- [Compatibility](docs/compatibility.md): for contributors, how releases stay
  able to share a cluster.

## Building and testing

Generated protobuf code is committed, so `make gen` is needed only after
changing a `.proto` file. To release, tag a commit of `main`, push the tag, and,
once GitHub's checks pass, run `scripts/publish-release.sh TAG` on the Mac that
holds the signing key: it builds, signs and publishes.

```sh
make build                # both binaries, with the web page, in bin/
make cross                # every program for each system, in bin/<os>-<arch>/
make release RELEASE_URL=URL  # a release's files, in bin/release/, to download from URL
make test                 # the Go tests
make e2e                  # the web page end to end, against real daemons
make gen                  # regenerate gen/ and web/src/gen/ from proto/
make remote-test HOST=pi  # cross-compile the tests and run them on a Linux machine over SSH
```

- `make remote-test` builds for arm64 by default; add `ARCH=amd64` for an
  Intel or AMD machine. The test binaries run in a temporary directory,
  which is removed afterwards.
- The web page's own tests run with `npm test` in `web/`.
- The first `make e2e` needs Playwright's browsers:
  `cd web && npx playwright install chromium webkit`.

## Layout

| Path | What it holds |
|---|---|
| `cmd/homestead` | The daemon and command-line tool |
| `cmd/homestead-fix` | The root helper the daemon runs |
| `internal/` | The packages: store, CA, secrets, transport, membership, placement, storage, and more |
| `proto/homestead/v1` | The protobuf schema: records, node-to-node calls, and the public API |
| `gen/`, `web/src/gen/` | Code generated from the schema (Go and TypeScript) |
| `web/` | The web page (Svelte), built into the binary |
| `docs/` | The user documentation |

## License

Homestead is under the [Apache License 2.0](LICENSE). A release's archives
also hold the licenses of the code by others built into it, in
`THIRD_PARTY_LICENSES`.
