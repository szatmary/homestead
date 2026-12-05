# Real-machine checklist for the cluster core

This is the cluster core's "done when" (spec §1, §17 "On real machines"):
three machines find each other, the user approves them from the web page,
each shows its CPU, memory, disk and GPU usage, and unplugging the leader
makes another node take over with the same state.

Run it by hand on at least three machines, at least one Linux and one Mac.
Every step gives a command, or an action, and the observation that means it
passed. Record what you saw in "Results" at the end, and for any step you did
not run, "not run" and why.

Placeholders: `<node-a>`, `<node-b>` and `<node-c>` are three machines, and
`<name>.local` is a machine's own hostname with `.local`. Nothing here names
a real machine, network or user.

## Before you start

- **Machines.** Three or more, on one LAN, which passes multicast. The
  Raspberry Pi Zero 2 W joins a 2.4 GHz Wi-Fi network only; it has about
  415 MiB of usable memory (the daemon hashes one password at a time, about
  0.8 s each) and a 208 MB `/tmp`. A Mac that is a laptop has a battery, so
  its default priority is `never` (spec §11): it joins and shows usage, but
  never leads, unless you set its priority. Choose the machine to unplug in
  step 18 from the ones that can lead.
- **Browser.** One that works with the page's post-quantum TLS (`homestead
  status` lists them). Safari, Chrome and Firefox show no certificate
  prompt (spec §10). The page's certificate is signed by the cluster's web
  CA, which a browser trusts only if you download it from Settings and add
  it; until then expect the browser's one-time warning.
- **Binaries.** From a clean checkout, `make cross` builds the page, then
  three static binaries (`CGO_ENABLED=0`):
  `bin/homestead-linux-arm64`, `bin/homestead-linux-amd64`,
  `bin/homestead-darwin-arm64`. Copy the one for each machine to it, and
  name it `homestead`.
- **Root.** Every local command (`install`, `uninstall`, `init`, `join`,
  `leave`, `status`, `reset-password`) runs as root: prefix it with `sudo`.
  The remote commands (`login`, `nodes`, `node ...`) run as you.
- **Port.** The daemon listens on TCP 7443. Nothing else may hold it.

## What `homestead install` changes, and what `uninstall` leaves

Read from `internal/service` and `internal/nodefiles`.

`sudo homestead install [--data-dir DIR]` refuses to run unless it is root,
the binary is a regular file only its owner may write, and no directory on
its path lets group or others put another file in its place (`/tmp` is
sticky, so it passes). It refuses if the service is installed already. The
service runs the binary at the path it was run from, symlinks resolved, so
put the binary where it will stay, for example `/usr/local/bin/homestead`.

| | Linux | macOS |
|---|---|---|
| Service file | `/etc/systemd/system/homestead.service`, mode 0644 | `/Library/LaunchDaemons/org.homestead.daemon.plist`, mode 0644 |
| What it runs | `<binary> daemon --data-dir <DIR>` | `<binary> daemon --data-dir <DIR> --log-file /Library/Logs/homestead.log` |
| Runs as | root (`User=root`) | root (`UserName` root) |
| Starts | at boot (`WantedBy=multi-user.target`, after `network-online.target`), and now (`systemctl enable --now`) | at boot and now (`RunAtLoad`; loaded with `launchctl bootstrap system`) |
| Restarts | always, 5 s after it stops | always (`KeepAlive`) |
| Data directory | `/var/lib/homestead`, made mode 0700 | `/Library/Application Support/Homestead`, made mode 0700 |
| Logs | the journal: `journalctl -u homestead.service` | `/Library/Logs/homestead.log`, which the daemon rotates at 10 MiB; `/Library/Logs/homestead.crash.log` (launchd's capture of stderr), which nothing rotates |

`--data-dir DIR` replaces the default data directory in both. Install also
runs `systemctl daemon-reload` on Linux.

`sudo homestead uninstall` stops the service, keeps it from starting at
boot, removes the service file, and (Linux) has systemd read its units
again. It leaves behind:

- **The data directory and everything in it**: the node's identity and
  private keys, its certificates, `peers.json`, the member list, and the
  store. A node that was a member is still a member of its cluster when the
  service is installed again with the same data directory.
- **The binary**, where it was.
- **macOS: both log files** in `/Library/Logs`.
- **Linux: the journal's entries**, which journald keeps and expires on its
  own.
- **Any login saved by `homestead login`**, in the user's config directory.

To remove a node for good, run `homestead leave` (step 23) before
`uninstall`, and delete the data directory by hand if you want it gone.

## The checklist

### Install

1. **Build.** `make cross`. Passed when it ends with no error and `ls
   bin/` lists the three `homestead-*` binaries.
2. **Install on each machine.** Copy the binary to a root-owned directory,
   for example `/usr/local/bin`, then `sudo homestead install`. Passed when
   it prints nothing and exits 0, and:
   - Linux: `systemctl is-active homestead.service` prints `active`, and
     `systemctl is-enabled homestead.service` prints `enabled`.
   - macOS: `sudo launchctl print system/org.homestead.daemon` prints the
     service with `state = running`.
3. **The state after install.** `sudo homestead status`. Passed when it
   prints `This node is UNINITIALIZED: it is in no cluster.` and the line
   `Browsers known to work with the web page's post-quantum TLS: ...`.
4. **The data directory.** Linux: `sudo stat -c '%a %U' /var/lib/homestead`.
   macOS: `sudo stat -f '%Lp %Su' "/Library/Application Support/Homestead"`.
   Passed when it prints `700` and `root`.
5. **The logs.** Linux: `journalctl -u homestead.service -n 20 --no-pager`.
   macOS: `sudo tail -n 20 /Library/Logs/homestead.log`. Passed when the
   daemon's start-up lines show and none is an error.
6. **A second install is refused.** `sudo homestead install`. Passed when it
   exits non-zero with `the service is installed already` and the service
   file's path.

### Make the cluster

7. **Init.** On `<node-a>`: `sudo homestead init`. Passed when it prints
   `This node is the first member of a new cluster, and leads it.` and
   `Its web page, at this node's port, needs no password until you set one
   there.` It prints no setup code. Then `sudo homestead status` prints
   `This node: <name> (<id>), a MEMBER`, `Role: leader`, and a `Leader:`
   line naming this node. Write down `Cluster CA fingerprint`.
8. **Set the password in the browser.** Open `https://<node-a>.local:7443`
   (accept the warning once). Passed when:
   - the Overview shows a red banner `No password is set: anyone who can
     reach this page can manage the cluster.` with a `Set password`
     button;
   - the button opens a `Set password` dialog; submitting a password
     closes it, the banner goes, and the page then asks for the password
     (`Log in to Homestead`);
   - logging in shows the Overview with `<node-a>` listed.
   Settings lists the same `Cluster CA fingerprint` as step 7.
9. **The reset-password flow.** `sudo homestead reset-password` on
   `<node-a>`. Passed when it prints `Setup code: <code>` and `Enter the
   setup code at the web page's setup form to set a new admin password.`
   Open the page in a private window: it shows `Reset the password`. Enter
   the code and a new password. Passed when the page then lets you log in
   with the new password, and not with the old one.
10. **Log in from the command line.** On any machine, as yourself:
    `homestead login https://<node-a>.local:7443 --ca-fingerprint
    <fingerprint of step 7>`, then the password at `Admin password:`.
    Passed when it prints `Logged in to the cluster at
    https://<node-a>.local:7443.` and `homestead nodes` lists `<node-a>`
    with STATE `approved` and ROLE `leader`. A wrong `--ca-fingerprint`
    must fail, and nothing is saved.

### Join

11. **Join by discovery.** On `<node-b>`, on the same LAN, with the cluster
    the only one on it: `sudo homestead join`. Passed when it prints `Join
    code: <six digits>` and `Waiting for the approval...`, and the page
    shows a banner `Waiting for approval: <node-b>, code <the same six
    digits>`. If the LAN holds no cluster it prints `no cluster answered on
    the local network`, and if it holds several it lists their addresses:
    that is a failure of this step on a LAN with one cluster, and not one
    when you started a second on purpose.
12. **Approve it, comparing codes.** Click `Review` in the banner. The
    dialog shows the code. Passed when the code is the one `<node-b>`
    printed, and `Approve` makes the join command print `Approved: this node
    is a member of the cluster.` and `homestead nodes` list `<node-b>` as
    `approved`. The dialog's priority is `normal` for a machine with no
    battery, and `never` for one with a battery.
13. **Join by address.** On `<node-c>`: `sudo homestead join
    <node-a-or-b>.local:7443`. Passed as steps 11 and 12: the same code on
    both sides, the page's `Approve`, then `Approved: this node is a
    member of the cluster.` You may approve this one with `homestead node
    approve <id> --priority normal` instead; it prints `Approved node <id>,
    "<name>", at priority normal.`

### Usage

14. **Usage for all three.** The page's Overview, and `homestead nodes`.
    Passed when each approved node, within a few heartbeats, shows:
    - the page: `CPU <n>%`, `MEM <used>/<total>`, `DISK <n>%`, `GPU
      <n>%` or `GPU —`, and a CPU trend graph;
    - `homestead nodes`: CPU `<n>%`, MEMORY `<used>/<total> GiB`, and GPU
      `<n>%`, or `n/a` for a machine whose GPU it cannot read.
    A Pi Zero 2 W has no GPU the daemon reads, so shows `—` (page) and
    `n/a` (command). A Mac shows a percent. Open a node's page (`#/nodes/<id>`):
    its Usage section shows CPU, memory, and GPU, and the last hour's
    graphs.
15. **Battery and wired facts, on Linux** (risk check 4). On a Linux node:
    `cat /sys/class/power_supply/*/type 2>/dev/null` and
    `awk '$2=="00000000" && $8=="00000000" {print $1}' /proc/net/route`
    (the default route's interface; call it `<if>`), then `test -e
    /sys/class/net/<if>/wireless && echo wireless || echo wired`. Passed
    when the node's detail page, under Machine, agrees: `Battery: yes` if
    and only if some line was `Battery`; `Network: wired` if and only if the
    interface has no `wireless` entry. A Pi on Wi-Fi shows `Battery: no` and
    `Network: not wired`. Do the same on a Mac, which `pmset -g batt` (an
    `InternalBattery` line) and `networksetup -listallhardwareports` (the
    default route's port, from `route -n get default`, is not `Wi-Fi`) tell.
16. **The name from a Linux machine** (risk check 1). While one node leads,
    and at least 32 s after it began to lead, on a Linux machine on the
    LAN, with `avahi-daemon` and `libnss-mdns` installed: `ping -c 3
    homestead.local` and `getent hosts homestead.local`. Passed when both
    answer with the leader's address, and so does `getent hosts
    <leader>.local`. Also open `https://homestead.local:7443` in a
    browser: it shows the page, from the leader. Without those two
    packages, record "not run: no mDNS resolver". The name is a unique
    record held by the leader alone; a phone check is not part of this
    list.

### Failover

17. **Before the unplug.** `homestead nodes`. Write down each row's NAME,
    ID, and ROLE, and the `Leader:` line. Passed when exactly one node has
    ROLE `leader` and the others `eligible` or `ranked` (a node under
    `never` shows `worker`). Wait for 60 s after the last join first, or a
    new node still shows `probation`.
18. **Unplug the leader.** Pull the leader's power, or its network, for
    real. A stand-in, such as `sudo systemctl stop homestead.service`
    (Linux) or `sudo launchctl bootout system/org.homestead.daemon`
    (macOS), is not the same thing: write down which one you used. From
    another node, as soon as you unplug, `watch -n 2 homestead nodes`.
    Passed when, within about 15 s (10 s to declare the peer down, and the
    hand-off), another node's ROLE is `leader`, the unplugged node shows
    `offline since <time>` in NOTES, and the `Leader:` line names the new
    leader. The nodes listed, by NAME and ID, are those of step 17; no node
    disappeared, and no node was added. Open the page: the same nodes, and
    nothing reported as lost.
19. **The name moves.** Repeat step 16's `getent hosts homestead.local` on
    the Linux machine, which needs the same `avahi-daemon` and `libnss-mdns`
    as step 16 (without them, record "not run: no mDNS resolver"), from about 32 s after the new leader began to lead.
    Passed when it answers with the new leader's address. Before then it may
    answer with the old address, or nothing: that is expected (spec §10).
    Throughout, `https://<name>.local:7443` of every node that is up keeps
    working.
20. **Plug it back in.** Restore power or network, or `sudo systemctl start
    homestead.service` (macOS: `sudo launchctl bootstrap system
    /Library/LaunchDaemons/org.homestead.daemon.plist`). Passed when:
    - within a minute `homestead nodes` shows it again, connected: no
      `offline` note;
    - it is not the leader at once: if it ranks better than the new leader,
      its ROLE reads `probation` for 60 s from the moment its daemon
      started, and then `eligible`, and then it leads again; if it ranks
      worse, it stays `eligible` and the new leader keeps leading;
    - the nodes listed are still those of step 17.
    A Pi's start, after a power cut, takes the minute or more the board
    needs to boot and join Wi-Fi; count from when its daemon started.
21. **Everyone restarts.** Power every node off, then on (or `sudo systemctl
    restart homestead.service` on each). Passed when, about 50 s after the
    last daemon starts, `homestead nodes` names a leader and lists the same
    nodes.

### Leave and remove

22. **Remove a node from the cluster's side.** On a machine with a login:
    `homestead node remove <id of node-c>`. Passed when it prints `Removed
    node <id>.` (or, for a leader, `Node <id> led the cluster. ...`); then
    `homestead nodes` no longer lists it. On `<node-c>`, `sudo homestead status`
    (repeat it until it changes) prints `This node is UNINITIALIZED: it
    is in no cluster.` Its data directory then holds no certificate, store
    or identity; the service is still running. (The spec gives no figure
    for how soon a removed node hears of it: it learns when a peer refuses
    it. Passed when it reports UNINITIALIZED, however long that takes;
    write down how long it took.)
23. **Leave from the node's side.** On `<node-b>`: `sudo homestead leave`.
    Passed when it prints `This node left its cluster, and is
    uninitialized.`; `sudo homestead status` prints `UNINITIALIZED`;
    `homestead nodes` no longer lists it. `leave` on the last
    leader-eligible node is refused unless it is given `--destroy-cluster`,
    which prints `The cluster is destroyed: this node was its last
    leader-eligible node. The node is uninitialized.`: run that on the
    last node to end the test cluster.
24. **Join again.** `sudo homestead join <address>` on the node that left.
    Passed when it prints a new code, the page shows a pending node with a
    new ID, and `Approve` makes it a member (spec §12; its old record stays
    removed).

### Undo

25. **Uninstall.** `sudo homestead uninstall` on each machine. Passed when
    it exits 0 and:
    - Linux: `systemctl is-active homestead.service` prints `inactive` (or
      `unknown`), `/etc/systemd/system/homestead.service` does not exist;
    - macOS: `sudo launchctl print system/org.homestead.daemon` fails, and
      `/Library/LaunchDaemons/org.homestead.daemon.plist` does not exist;
    - the data directory still exists, as the section above says, along
      with the binary (and on macOS the two logs);
    - `sudo homestead uninstall` again exits non-zero with `the service is
      not installed`.

## Results

Fill in as the checklist runs. For each step: the machines, the time, the
exact output, and `pass`, `fail`, or `not run` with the reason. For step 18,
which stand-in was used, if not the real unplug.

| Step | Machines | Observed | Result |
|---|---|---|---|
| 1 | | | |
| 2 | | | |
| 3 | | | |
| 4 | | | |
| 5 | | | |
| 6 | | | |
| 7 | | | |
| 8 | | | |
| 9 | | | |
| 10 | | | |
| 11 | | | |
| 12 | | | |
| 13 | | | |
| 14 | | | |
| 15 | | | |
| 16 | | | |
| 17 | | | |
| 18 | | | |
| 19 | | | |
| 20 | | | |
| 21 | | | |
| 22 | | | |
| 23 | | | |
| 24 | | | |
| 25 | | | |
