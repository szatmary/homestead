# Homestead without root: design

Status: draft for the owner's approval, 2026-12-10.
Parent: `2026-12-02-homestead-architecture-design.md` (section 3,
"Privileges", and section 11, Workloads). Changes the first-workload
design (`2026-12-06-first-workload-and-doctor-design.md`, §6.4, §6.5 and
§6.13), and puts a constraint on the storage design
(`2026-12-10-placement-and-storage-design.md`, branch
`placement-and-storage`). It also changes how the assistant design
(`2026-12-09-assistant-design.md`, branch `assistant`) reads container
logs, in its §6.2 and its plan's Task 1 (6.3 here).

## 1. Intent

Homestead is for other people's machines. Today `homestead install` makes
the daemon a root service, and the daemon listens on the network. Anyone
who finds a bug in it gets root on every node.

On 2026-12-10 the owner asked what it would take to run Homestead outside
root, because of "not wanting root on other peoples machines". Three
approaches were laid out (section 5). The owner chose by "security". Of the
three, only A leaves no Homestead process with root while it runs.

The design holds to one rule: **no Homestead process runs as root, except
one that a person started with `sudo`, at that machine.**

## 2. Goals

- **The daemon runs as its own account.** On Linux this is a system user,
  `homestead`; on macOS, `_homestead`. Neither may use sudo, and neither has
  a password.
- **Containers run under rootless Podman, as that account.** They are user
  quadlets, run by that account's own systemd manager, which runs from boot
  ("linger"). A container can do no more than the `homestead` account can.
- **Root is used only by a person typing `sudo` at the machine.** That
  happens in two commands:
  - `sudo homestead install`, which the installer runs. It sets the
    machine up, and moves a node over from running as root.
  - `sudo homestead fix`, a new command. It runs the fixes for this node's
    Doctor problems that need root, once the person has seen and confirmed
    each one.
- **Nothing gives the daemon root later.** There is no sudoers rule, no
  helper running as root, and no setuid program of Homestead's own.
- **The owner's cluster moves over with an update.** Running the installer
  on a node that runs as root moves it to the new account. Its containers
  move to rootless Podman.

## 3. Non-goals

- **A root mode for nodes that want one.** That was approach C, which was
  not chosen.
- **Containers and applications on macOS.** Neither is built yet. This
  design sets up the Mac's account and service only.
- **The storage design itself.** Section 6.9 says what this design asks of
  it.
- **GPU containers.** Rootless Podman reaches a GPU through CDI. That comes
  with GPU support.

## 4. Anti-goals

- **A way for the daemon to reach root without a person at the machine.**
  That would be root by another name, and the reason for this design is
  gone.
- **Falling back to root.** If a node cannot run rootless containers, the
  Doctor says why, and its containers wait. Nothing runs as root instead.
- **Root commands that the daemon chooses.** `sudo homestead fix` runs
  commands from the binary's own code, never commands the daemon sends
  (section 6.5).

## 5. Approaches

- **A. No root, except at the machine (chosen by the owner, 2026-12-10).**
  - The daemon and its containers run as `homestead`. Root is used only by
    a person typing `sudo` at the machine.
  - Cost: rootless Podman can't mount NFS or open ports below 1024, and
    some images behave differently.
- **B. A small root helper (not chosen).**
  - The network-facing daemon runs unprivileged, and a root process does a
    fixed list of jobs for it.
  - Containers still run as root, so the helper's checks are the whole
    security boundary, and root code stays on every machine.
- **C. Root or rootless, chosen for each machine (not chosen).**
  - Every feature would work two ways, and storage would work only on the
    machines that run as root.

## 6. Design

### 6.1 The account

**Linux.** `homestead install` creates a system user and group, both named
`homestead`:

- home: the data directory, `/var/lib/homestead`;
- shell: `nologin`;
- no password;
- a range of 65,536 sub-user and sub-group IDs, which rootless Podman maps
  a container's users to. It is made with `useradd
  --add-subids-for-system`, which both Debian 13 and Ubuntu 24.04 have.

It then:

- turns on linger (`loginctl enable-linger homestead`), so that the
  account's systemd manager, `user@<uid>.service`, starts at boot;
- gives the data directory to the account, mode 0700.

An account of that name that exists already is used, if it is a system
account with no login shell. Otherwise install refuses, naming the
account.

**macOS.** Install creates `_homestead`, a hidden system account with a UID
below 500 (the macOS convention for daemons), using `dscl`. Its home is the
data directory. The launchd plist names it in `UserName`. A Mac has run no
node yet, so this part is built but not run (section 7).

### 6.2 The service

The Linux service stays a system unit, `homestead.service`, so that
`systemctl status homestead` and `journalctl -u homestead` still work. It
changes as follows:

```
[Unit]
Description=Homestead cluster node
Wants=network-online.target
After=network-online.target user@<uid>.service
Requires=user@<uid>.service

[Service]
User=homestead
Group=homestead
Environment=XDG_RUNTIME_DIR=/run/user/<uid>
Environment=DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/<uid>/bus
ExecStart=/usr/local/bin/homestead daemon --data-dir /var/lib/homestead
Restart=always
RestartSec=5s
NoNewPrivileges=yes
ProtectSystem=strict
ReadWritePaths=/var/lib/homestead
PrivateTmp=yes
```

- **The hardening lines are my call.** Rootless Podman runs under
  `user@<uid>.service`, not under the daemon's unit, so they don't
  restrict containers. The spike (section 7) checks that the daemon's own
  reads still work, such as its usage numbers and the journal.
- **The local socket.** It stays in the data directory, mode 0600, now
  owned by `homestead`. Root can reach it, so the local commands are still
  run with `sudo`, and nothing about them changes for the user.

### 6.3 Containers under rootless Podman

The Podman engine of the first-workload design changes in these places:

| | Today (root) | Rootless |
|---|---|---|
| Quadlet files | `/etc/containers/systemd/homestead-<name>.container` | `~homestead/.config/containers/systemd/homestead-<name>.container`, in the data directory |
| systemd | the system manager, over the system bus | the account's manager, over its own bus (`DBUS_SESSION_BUS_ADDRESS`) |
| Generator for "why no unit" (§6.12) | `podman-system-generator --dryrun` | `podman-user-generator --user --dryrun` |
| Logs | the journal | Podman's `k8s-file` log files, in the account's storage (below) |
| Images | `/var/lib/containers` | `~homestead/.local/share/containers` |

- **Unit names don't change:** `homestead-<name>.service`, now in the
  account's manager.
- **Ports below 1024.**
  - **Published ports** (`PublishPort=`) are how a container declares the
    ports it needs. The Doctor reports a node whose limit
    (`net.ipv4.ip_unprivileged_port_start`) is above a port that a
    container there publishes. The fix lowers the limit to that port, with
    `sudo homestead fix`.
  - **The change applies to every account on the machine.** That is my
    call: the alternative is no web or DNS server on port 80 or 53 at all.
    It is made only when a container asks for such a port, and only as far
    as that port.
  - **Host networking (`Network=host`) stays allowed,** because some home
    software needs it, for example for device discovery. Such a container
    declares no ports, so the Doctor can't see them. It can use a port
    below 1024 only where the limit is lower already. The getting-started
    guide says so, and says to publish the port instead.
- **The hello world publishes its port** (`PublishPort=8088:8088`) in
  place of using host networking. Its page then gets an Open link.
- **Logs.**
  - journald files the logs of a system account's units in the system
    journal. The account could read them only from a group that reads
    every log on the machine.
  - So the account's Podman uses the `k8s-file` log driver, capped in size,
    through a `containers.conf` in the account's home that install writes.
  - The account reads its containers' logs with `podman logs`, and gets no
    journal access. The spike checks this on Podman 4.9.3.
  - The assistant design reads logs with `journalctl --unit=...` (its §6.2,
    and its plan's Task 1). Under this design it reads them with `podman
    logs --tail N --timestamps homestead-<name>` instead, as the account.
    `Engine.Logs` keeps its signature.

### 6.3.1 What a container may reach

Under rootless Podman, root in a container is by default the account
itself. The account owns the data directory: the node's private key, the
store, and the local socket. Without the rules below, a definition such as
`Volume=/var/lib/homestead:/x`, or a `[Service]` line such as
`ExecStartPre=`, would hand all of that to whoever can write a container.
So:

- **Every container runs in a user namespace of its own,** made from the
  account's sub-IDs (Podman's `UserNS=auto`, which the engine adds). Root
  in the container is a sub-ID, not the account, so the account's 0700
  files are closed to it.
  - A second account for containers would do the same, but the daemon
    could not drive that account's systemd manager. Each account's bus is
    open to that account alone. That is why I chose namespaces.
- **The quadlet checker becomes an allowlist.**
  - **Today** it refuses only problems in `[Homestead]`, and a second
    `Image=` or `Exec=`; everything else passes through. That stays true
    for parsing.
  - **Running** needs every key to be on the list, which holds only keys
    that keep a container inside its own namespace.
  - **Always refused: settings that undo the namespace, or that reach the
    host.**
    - `UserNS=`, `PodmanArgs=`, and `UIDMap=`, `GIDMap=`, `SubUIDMap=` and
      `SubGIDMap=`. The last four would override or conflict with
      `UserNS=auto`, so they are refused with a message saying so, not left
      to Podman.
    - every `[Service]` key except `Restart=`, `RestartSec=` and
      `TimeoutStartSec=`;
    - `AddDevice=`, `AddCapability=` and `SecurityLabelDisable=`.
  - **Always refused: settings Podman carries out itself, on the host, as
    the account, outside the container's namespace.** `UserNS=auto` does
    not cover these:
    - `EnvironmentFile=`: Podman reads the host file. Environment comes
      from `Environment=`, and later from secrets.
    - `GlobalArgs=` and `ContainersConfModule=`: they can name hook
      directories, whose hooks run on the host, or other storage roots.
    - `LogDriver=` and `LogOpt=`: a log path writes a host file. The
      account's `containers.conf` sets logging (6.3).
    - `Rootfs=`, and an `Image=` that names a local transport (`dir:`,
      `oci-archive:`, `docker-archive:` and the like): Podman reads the
      host path. An image comes only from a registry.
    - `Secret=`: it would read any secret in the account's Podman store,
      another container's included. It comes back with secrets for
      workloads.
    - `Network=container:` and `Pod=`: they join another container's
      network. That is not root, but it crosses from one container into
      another. This is my call, for this slice.
  - **Host paths in `Volume=` and `Mount=`.**
    - Refused: the data directory, any folder above it (`/`, `/var`,
      `/var/lib`), and anything inside it, compared after
      `filepath.Clean`. Also refused: asking Podman to change the owner
      (`:U`).
    - Symlinks can't be resolved where definitions are written. So the
      real guarantee is `UserNS=auto` together with the data directory's
      0700 mode, and the path check is a second layer.
    - Other host paths stay allowed, such as a media folder. A container
      in its own namespace reads them only as any other account could.
      Writing to them is for the storage design to settle.
  - **The builder sets the rest of the list from the spike.** The rule is
    that a key is allowed only if it cannot reach past the container's own
    namespace. The architecture's rule for the Mac backend applies: a
    refused key is named in the error, and never dropped silently.
- **Where the allowlist applies.**
  - **Where a definition is written:** the API's Create, Update and
    `FieldsFromFile`.
  - **Where it would run:** the engine writes no file for a definition the
    allowlist refuses, and reports the container's state on that node as
    refused, with the key.
  - **Not where records are checked** (`records.Check`). A definition
    already in a cluster's store still merges, so a stricter list never
    splits a cluster.

### 6.4 The Doctor

The two checks stay: Podman 4.4 or later, and systemd. Their meaning
changes from the system manager to the account's manager. New checks, all
on Linux:

| Check | Passes when | Fix |
|---|---|---|
| Account | the daemon runs as a system account with a sub-ID range in `/etc/subuid` and `/etc/subgid` | `sudo homestead install` |
| Linger | the account's manager runs, and linger is on | `sudo homestead install` |
| User namespaces | `podman unshare true`, run as the account, succeeds | `uidmap` missing: install it, with `sudo homestead fix`. The other causes: text only (below) |
| Low ports | no container on the node asks for a port below the node's limit | `sudo homestead fix` |

- **User namespaces.** The causes the check names:
  - kernel user namespaces turned off (`user.max_user_namespaces` is 0);
  - on Ubuntu, AppArmor's restriction with no Podman profile;
  - `newuidmap` missing (Debian's `uidmap` package).

  Only the missing package gets a fix command. The other two would weaken
  the whole machine, so the Doctor says what they are and what turning
  them on trades, and the person decides by hand. That is my call. The
  test nodes pass: Ubuntu 24.04 and 26.04 ship AppArmor profiles for
  `podman`, `crun` and `runc`.
- **A node whose daemon runs as root** shows one problem: "Homestead runs
  as root here: run the installer again, or sudo homestead install". This
  is a new binary started by an old service file. Its engine runs nothing
  as root. Containers that the old daemon started stay up, because systemd
  keeps them running, but nothing manages them until the node is moved
  over.

### 6.5 `sudo homestead fix`

This is a new local command, run as root at the machine.

1. It works out this node's fixes itself, from the binary's own code: it
   runs the Doctor's checks in its own process, as root.
2. The daemon may give it data only: the ports that containers on this
   node ask for. Each is checked to be a whole number from 1 to 1023
   before it is used.
3. It prints each fix: the check, what was found, and the exact commands.
   Then it asks `Run these? [y/N]`. With no terminal it runs nothing, and
   says so.
4. It runs each command in turn, as root, and prints its output. It stops
   at the first that fails.

**Why the CLI and not the daemon.** The daemon is the part that listens on
the network. If it chose the commands that root runs, a daemon an attacker
had taken over could choose them too. The binary in `/usr/local/bin` is
root's, so the account cannot change it.

**What this replaces.** The first-workload design's §6.13 runs a fix from
the page's **Run on `<node>`** button. A daemon running as root runs it
directly. Otherwise it runs it with sudo and the account's password, typed
on the page. Under this design:

- the daemon has no root to run it with;
- the account has no password, and no sudo;
- so the button can't run a fix that needs root.

The page shows such a fix as the command to type, `sudo homestead fix`, on
that node, and copies it. The Doctor's root fixes all need root, so the
button and the daemon's fix runner (`internal/fixrun`) go. That reverses
the owner's 2026-12-09 request (section 9).

### 6.6 Install, update, and moving a node over

`homestead install` becomes the one command that sets a machine up for
this binary, and running it again is safe:

1. It creates or checks the account (6.1), and the account's
   `containers.conf` (6.3).
2. It writes the service file if it differs from what this binary writes,
   then reloads systemd.
3. **Moving a root-run node over.** It does this when the service file ran
   the daemon as root, or when `/etc/containers/systemd/homestead-*.container`
   files exist. It:
   - stops the old service;
   - gives the data directory to the account;
   - stops each `homestead-<name>.service` in the system manager, and
     removes its file from `/etc/containers/systemd`, then reloads systemd.
     These are only files Homestead wrote, as the `homestead-` prefix
     shows;
   - leaves the root-owned images in `/var/lib/containers`, and says so,
     with the command that removes them (`sudo podman image prune -a`).
     Homestead never ran that storage alone, so it does not empty it.

   The account's engine then writes the containers again from the store,
   and Podman downloads their images again, as the account.
   - Only `homestead-` files are touched. A machine may run containers of
     its own from `/etc/containers/systemd`; the test cluster's amd64 node
     does. Those are left alone.
   - No Homestead container on the test cluster holds data today: the
     nodes have no `homestead-*` files. So moving it over carries no
     container data. Copying volumes across comes with storage.
4. It starts the service, or restarts it if the binary or the service file
   changed. When nothing changed, it says so and touches nothing.

**The installer** (`install.sh`) always runs `sudo homestead install`, in
place of restarting the service itself, including when the binary is up to
date: it skips only the download. That way, running the installer again
also moves over a node whose earlier install stopped halfway.

**`homestead uninstall`** stops and removes the service, as today. It
leaves the account, its linger, and the data directory, and says how to
remove them. A node that comes back keeps its place in the cluster.

### 6.7 What an attacker who takes over the daemon gets

| | Today | Under this design |
|---|---|---|
| The machine | root: everything | the `homestead` account: its files and its containers |
| Other accounts' files | yes | only what they let anyone read |
| Installing software, system files | yes | no |
| The cluster's data and secrets (on leader-eligible nodes) | yes | yes: the daemon holds them in either case |
| **With no bug at all:** what a container gets, from anyone who can write one (a write token, or anyone on the network while no password is set) | root on every node, through `[Service]` lines, `PodmanArgs=` or a volume of `/` | a namespace of its own: neither the account's files nor root (6.3.1) |
| A way up to root | not needed | a kernel bug in user namespaces, which every rootless container system shares; or the owner later running `sudo homestead fix` on that machine, whose commands the binary chooses |

### 6.8 macOS

- `_homestead` and the launchd `UserName` (6.1).
- **The owner's example of a Mac workload is a GitHub Actions runner**
  (2026-12-10). That discussion led to this design. What it found:
  - A runner in a Linux container on a Mac is just a Linux runner. Jobs
    that need macOS (Xcode, signing, Apple-only tests) need an application
    (a native process) or a macOS VM.
  - Without root, the daemon starts an application as `_homestead`. It
    can't start one as another account. The runner refuses to run as root,
    so that suits it.
  - It also needs:
    - placement on Macs only, and on one Mac without copies, because the
      runner keeps state;
    - its registration token, from secrets for workloads.
  - GitHub advises against self-hosted runners for public repositories,
    because a pull request from a fork can run code on the machine.
  - The owner has not said yet what the runner would build.
- Apple's container runtime and applications come with the Mac backend.
  That design has to find how each runs under a non-root account. The
  architecture's macOS VMs already run without root, under Apple's
  Virtualization framework.

### 6.9 What this asks of the storage design

The storage design, waiting for the owner's approval, uses root in three
places, none of which rootless Podman can do:

- the kernel NFS server, with `exportfs`;
- NFS volumes that Podman mounts when a container starts;
- `tlshd`, for NFS with TLS.

Under this design, storage needs a way that runs as the account. My
recommendation is that **the daemon serves a volume's files itself, over
its own post-quantum TLS connections between nodes, and a node that uses a
volume mounts it with FUSE.**

- FUSE mounts are open to unprivileged users through the system's
  `fusermount3`, which all three test systems have.
- Pure-Go FUSE libraries exist, so the binary stays `CGO_ENABLED=0`.
- It needs `user_allow_other` in `/etc/fuse.conf`, set once by
  `homestead install`. Without it, a container's mapped users cannot see
  the mount.

It reopens two of the owner's storage choices: Podman mounting NFS
(choice A), and NFS with TLS (section 9).

## 7. Testing

**A spike comes first.** It is the plan's first task, on a Pi, and then on
the Ubuntu amd64 node, with care, because that node is in use. It checks:

- the account, its sub-IDs, and linger;
- the daemon's unit, with its hardening;
- a user quadlet started over the account's bus;
- `UserNS=auto` with the account's sub-IDs, alone and with
  `Network=host`;
- the `k8s-file` log driver from the account's `containers.conf`, read
  with `podman logs`, on Podman 4.9.3 and 5.x;
- the hello world reached on its published port 8088;
- `podman unshare true`;
- the keys for the allowlist (6.3.1);
- that a container with `Volume=/var/lib:/x` cannot read
  `/x/homestead`, which tests the guarantee and not the path check;
- what the Pis' kernel, which has no memory cgroup controller, does with
  memory limits; this is so with or without root;
- whether a published port answers from the network on the arm64
  workstation. There, Docker's firewall rule drops the forwarding that
  rootful Podman's port mapping needs (first-workload §6.10). Rootless
  Podman forwards ports in its own process, with `pasta` or `slirp4netns`,
  which should avoid that rule.

**Tests**, in Go, with the engine's fake:

- the service file's text, on both platforms;
- install's steps for a fresh machine, a machine running as root, and a
  second run that changes nothing;
- the engine's paths and bus in rootless mode;
- the Doctor's new checks;
- the allowlist:
  - each always-refused key, and each local image transport;
  - a volume of the data directory, of each folder above it, and of a path
    inside it, each written with `..` or a doubled `/`;
  - `:U`;
  - a stored record the allowlist refuses still passing `records.Check`;
- `homestead fix` turning port numbers from the daemon into commands, and
  refusing a number outside 1 to 1023, or anything that is not a number.

**On the test cluster:**

- every Pi moved over by the installer;
- `ps -o user= -C homestead` shows `homestead`, and no Homestead process
  runs as root;
- the hello world runs again on every node;
- `sudo homestead fix` installs Podman on a Pi without it, after asking.

**Not run:** the macOS account and service, because no Mac is a node yet.

## 8. Left to the builder

- Choosing a pure-Go FUSE library, and the volume protocol: these belong to
  the storage design.
- The `dscl` steps for `_homestead`.
- The wording of every new message, in the house style.

## 9. Decisions

| Decision | By |
|---|---|
| No root on other people's machines | owner, 2026-12-10 |
| Approach A, chosen by security | owner, 2026-12-10 |
| The account's names: `homestead` on Linux, `_homestead` on macOS | my call |
| The account's home is the data directory | my call |
| A system unit with `User=`, not a unit in the account's own manager | my call |
| The unit's hardening lines | my call |
| `sudo homestead fix` takes commands from the binary, and only numbers from the daemon | my call |
| The page's Run button and `internal/fixrun` go, reversing the owner's 2026-12-09 request | **owner to confirm** |
| Lowering the port limit only when a container asks, and only as far as its port | my call |
| Old root images are left, with the command to remove them | my call |
| Every container in a user namespace of its own (`UserNS=auto`) | my call |
| The quadlet checker becomes an allowlist where definitions are written and run, but not in `records.Check`; this narrows first-workload §6.1's "everything else passes through" | my call |
| Ports are declared with `PublishPort=`; host networking allowed, without low ports; the hello world publishes its port | my call |
| Container logs in Podman's `k8s-file` files, with no journal access for the account | my call |
| Only the missing `uidmap` gets a root fix for user namespaces | my call |
| `homestead install` safe to run again, and the installer always runs it | my call |
| Storage: the daemon serves volumes over its own TLS, mounted with FUSE, reopening storage choices A and NFS with TLS | **owner to confirm** |
