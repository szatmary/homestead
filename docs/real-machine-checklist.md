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
  0.8 s each) and a 208 MB `/tmp`. A machine joins with its Store CA box
  off unless its disk is encrypted, and a Mac that is a laptop joins with
  it off whatever its disk (keys-at-rest design §7.2): such a machine joins
  and shows usage, but never leads, unless you turn the box on. Steps 17
  to 21 need at least two machines that can lead: the first has Store CA
  on, so tick it for another when you approve it (step 12), or on the
  Nodes page. Choose the machine to unplug in step 18 from those.
- **Browser.** One that works with the page's post-quantum TLS (`homestead
  status` lists them). Safari, Chrome and Firefox show no certificate
  prompt (spec §10). The page's certificate is signed by the cluster's web
  CA, which a browser trusts only if you download it from Settings and add
  it; until then expect the browser's one-time warning.
- **Binaries.** From a clean checkout, `make cross` builds the page, then
  two static binaries (`CGO_ENABLED=0`), `homestead` and `homestead-fix`,
  for each system, in `bin/linux-arm64`, `bin/linux-amd64`,
  `bin/darwin-arm64` and `bin/darwin-amd64`. A Mac's folder holds
  `homestead-linux` too. Copy all of a machine's to the same folder on it.
- **Root.** `install`, `uninstall` and `fix` run as root: prefix them with
  `sudo`. The other local commands (`init`, `join`, `leave`, `status`,
  `reset-password`) reach the daemon through its local socket, which only
  the `homestead` account and root can open: prefix them with `sudo` too.
  The remote commands (`login`, `nodes`, `node ...`) run as you. The daemon
  itself never runs as root.
- **Ports.** The daemon listens on TCP 7443, and on 127.0.0.1:7445 for the
  machine's own pulls of the cluster's images. Nothing else may hold
  either.

## What `homestead install` changes, and what `uninstall` leaves

Read from `internal/service` and `internal/nodefiles`.

`sudo homestead install [--data-dir DIR]` creates the `homestead` account
(`_homestead` on macOS), whose home is the data directory, or uses the one
it made before. It refuses an account of that name with another home, or
one that can log in. It refuses to run unless it is root, the binary and
`homestead-fix` beside it are regular files only their owner may write, and
no directory on their path lets group or others put another file in their
place (`/tmp` is sticky, so it passes). On every run it writes a fresh
copy of `homestead-fix`, owned by root, in the account's group, mode 4750
(setuid root), to a folder only root may change: Linux
`/usr/local/libexec/homestead-fix`, macOS
`/Library/PrivilegedHelperTools/homestead-fix`. It makes that folder,
mode 0755, if it is missing, and refuses to run if group or others may
add to it or to a folder above it, naming the folder. The new copy replaces
the old one by a rename. The old one then loses its setuid bit. The copy
beside the binary stays a plain binary. Two installs at once take turns to
write that copy and the service file, by a lock in root's own folder, Linux
`/var/lib/homestead-fix`, macOS `/var/db/homestead-fix`, mode 0700, which
install makes. One that finds another release's programs in place of its own
by then stops, and leaves the service to the other. Run again, it restarts
the service:
that is how a node takes a new binary. The service runs the binary at the
path it was run from, symlinks resolved, so put the binary where it will
stay, for example `/usr/local/bin/homestead`.

| | Linux | macOS |
|---|---|---|
| Service file | `/etc/systemd/system/homestead.service`, mode 0644 | `/Library/LaunchDaemons/org.homestead.daemon.plist`, mode 0644 |
| What it runs | `<binary> daemon --data-dir <DIR>` | `<binary> daemon --data-dir <DIR> --log-file /Library/Logs/Homestead/homestead.log` |
| Runs as | the `homestead` account (`User=homestead`) | the `_homestead` account (`UserName` `_homestead`) |
| Starts | at boot (`WantedBy=multi-user.target`, after `network-online.target`), and now (`systemctl enable`, then `systemctl restart`) | at boot and now (`RunAtLoad`; loaded with `launchctl bootstrap system`) |
| Restarts | always, 5 s after it stops | always (`KeepAlive`) |
| Data directory | `/var/lib/homestead`, made mode 0700 if missing | `/Library/Application Support/Homestead`, made mode 0700 if missing |
| Logs | the journal: `journalctl -u homestead.service` | in `/Library/Logs/Homestead`, made mode 0700 if missing: `homestead.log`, which the daemon rotates at 10 MiB, and `homestead.crash.log` (launchd's capture of stderr), which nothing rotates |

`--data-dir DIR` replaces the default data directory in both. On Linux,
install also turns on the account's linger (`loginctl enable-linger
homestead`), and runs `systemctl daemon-reload`.

`sudo homestead uninstall` stops the service, keeps it from starting at
boot, removes the service file, and (Linux) has systemd read its units
again. It leaves behind:

- **The account**, `homestead` (`_homestead` on macOS), and on Linux its
  linger. Uninstall prints the commands that remove them and the data
  directory.
- **The data directory and everything in it**: the node's identity and
  private keys, its certificates, `peers.json`, the member list, and the
  store. A node that was a member is still a member of its cluster when the
  service is installed again with the same data directory.
- **The binaries**, where they were, and the installed `homestead-fix`
  (Linux `/usr/local/libexec`, macOS `/Library/PrivilegedHelperTools`),
  set to mode 0755, so no longer setuid root. Uninstall doesn't follow a
  symbolic link there: it fails, naming the path.
- **Root's own folder**: `/var/lib/homestead-fix`, or
  `/var/db/homestead-fix` on macOS.
- **macOS: both log files**, in `/Library/Logs/Homestead`.
- **Linux: the journal's entries**, which journald keeps and expires on its
  own.
- **Any login saved by `homestead login`**, in the user's config directory.

To remove a node for good, run `homestead leave` (step 23) before
`uninstall`, then the commands `uninstall` prints.

## The checklist

### Install

1. **Build.** `make cross`. Passed when it ends with no error and each of
   `bin/linux-arm64`, `bin/linux-amd64`, `bin/darwin-arm64` and
   `bin/darwin-amd64` holds `homestead` and `homestead-fix`, and the two
   `darwin` ones `homestead-linux`.
2. **Install on each machine.** Copy its binaries to a root-owned directory,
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
   Passed when it prints `700`, or `711` (Podman 4.9 opens the home to
   0711), and the account's name: `homestead` on Linux, `_homestead` on
   macOS.
5. **The logs.** Linux: `journalctl -u homestead.service -n 20 --no-pager`.
   macOS: `sudo tail -n 20 /Library/Logs/Homestead/homestead.log`. Passed
   when the daemon's start-up lines show and none is an error.
6. **A second install restarts the service.** Write down the daemon's
   process ID: Linux, `systemctl show -p MainPID homestead.service`; macOS,
   the `pid` of `sudo launchctl print system/org.homestead.daemon`. Then
   `sudo homestead install`. Passed when it exits 0, and the daemon runs
   with another process ID.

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
    `approved`. The dialog shows `Disk: encrypted`, `Disk: not encrypted`
    or `Disk: can't tell`, and a Store CA box: on for an encrypted disk,
    off for any other, and off for a machine with a battery whatever its
    disk. With the box on it shows the priority, `normal`, and, for a disk
    that isn't encrypted, `Its disk isn't encrypted: anyone who takes the
    disk can read them.`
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
    - it printed the commands that remove the account and the data
      directory, and both still exist, as the section above says, along
      with the binary (and on macOS the two logs);
    - `sudo homestead uninstall` again exits non-zero with `the service is
      not installed`.

## Results

Run on 2026-12-05 at commit 23a5669 on five Raspberry Pi Zero 2 W boards
(Linux, arm64, Wi-Fi on a 2.4 GHz network), called `<node-a>` to `<node-e>`
here. The browser was headless Chrome 158, driven by Playwright, with the
certificate warning accepted. The Mac half was not run (see "Not run"). Where
a step ran differently from its text, its row says how.

Before step 2, the service already installed on the boards was uninstalled
and its data directory deleted, so that the steps started from machines with
neither.

| Step | Machines | Observed | Result |
|---|---|---|---|
| 1 | a Mac, a fresh checkout | `npm ci`, `npm run check`, `vite build`, then the three `go build`s; `ls bin/` listed `homestead-darwin-arm64`, `homestead-linux-amd64` and `homestead-linux-arm64` | pass |
| 2 | all five | `sudo homestead install` printed nothing and exited 0; `active`, `enabled` | pass |
| 3 | all five | `This node is UNINITIALIZED: it is in no cluster. homestead init makes a new cluster, and homestead join joins one.` and `Browsers known to work with the web page's post-quantum TLS: Chrome 158, Chromium 150 and Safari 26 (WebKit).` | pass |
| 4 | all five | `700 root` | pass |
| 5 | all five | the journal held only systemd's `Started homestead.service - Homestead cluster node.`: no error, but no line from the daemon, which logs nothing at start while it is in no cluster (finding 3) | fail as written |
| 6 | all five | exit 1, `homestead: service: the service is installed already, at /etc/systemd/system/homestead.service: run homestead uninstall first` | pass |
| 7 | `<node-a>`, 14:08:58 | both lines as written, exit 0; `status`: `This node: <node-a> (<id>), a MEMBER`, `Role: leader`, `Leader: <node-a> (<id>)`, and the `Cluster CA fingerprint` | pass |
| 8 | `<node-a>`'s page, 14:09 | the banner with its exact text and `Set password`; the `Set password` dialog; after submitting it, neither the banner nor the dialog, and `Log in to Homestead`; logged in, the Overview listed `<node-a>` as `leader`; Settings showed step 7's fingerprint; no page errors | pass |
| 9 | `<node-a>`, 14:09:20 | `Setup code: <8 characters>` and `Enter the setup code at the web page's setup form to set a new admin password. It replaces any earlier code.`; a fresh browser showed `Reset the password`; after the reset the new password logged in, and the old one got `Wrong password.` | pass |
| 10 | `<node-e>` (Linux); the Mac, with the command line only | Linux, by name: `homestead: no answer from the cluster at https://<node-a>.local:7443: unavailable: dial tcp: lookup <node-a>.local on <the board's DNS server>: no such host` (finding 1). Linux, by IP address: a wrong `--ca-fingerprint` was refused before any password was sent (`... so login sends no password`) and nothing was saved; the right one printed `Logged in to the cluster at https://<address>:7443.`, and `homestead nodes` listed `<node-a>`, `approved`, `leader`. Mac, by name, with `HOME` set to a scratch directory: `Logged in to the cluster at https://<node-a>.local:7443.` and the same list | fail on Linux by name; pass by IP, and on the Mac |
| 11 | `<node-b>`, 14:10:21 | `Join code: 038221` and `... Waiting for the approval...`; the page's banner read `Waiting for approval: <node-b>, code 038221` | pass |
| 12 | `<node-b>`, `<node-a>`'s page | the dialog showed `038221` and priority `normal`; `Approve` made the join print `Approved: this node is a member of the cluster.`, and `homestead nodes` listed `<node-b>` as `approved` | pass |
| 13 | `<node-c>`, 14:10:40 | `sudo homestead join <node-a>.local:7443` printed nothing for 2 minutes, while the daemon logged `join: a problem ... lookup <node-a>.local on <the board's DNS server>: no such host` at Info every 2 s (findings 1 and 2); Ctrl-C ended it and left `<node-c>` uninitialized. By IP address: `Join code: 554938`, a pending row with `join code 554938, suggested priority normal`; `homestead node approve <id> --priority normal` printed `Approved node <id>, "<node-c>", at priority normal.`, and the join `Approved: ...` | fail by name; pass by IP |
| — | `<node-d>` by discovery, `<node-e>` by IP address | joined, the codes matched, and were approved with the command line. At each join of a leader-eligible node the leader stopped leading for a while (finding 4) | not a step |
| 14 | all five; the page and the command line | every node showed `CPU <n>%`, `MEM <used>/435M`, `DISK 13%`, `GPU —` and a CPU trend graph; `homestead nodes` showed CPU, `0.2/0.4 GiB` and GPU `n/a`; `<node-c>`'s page showed Usage (CPU, memory, both disks, GPU `—`) and the graphs `CPU, last hour` and `Memory, last hour` | pass |
| 15 | `<node-c>` | no `power_supply` entry; the default route on `wlan0`, which has a `wireless` entry; its page: `Battery no`, `Network not wired`. The Mac half was not run | pass, Linux |
| 16 | `<node-c>`, with `avahi-daemon` and `libnss-mdns`; the Mac's browser | `<node-d>` began to lead at 14:14:32 and claimed the name at 14:15:05. At 14:15:30 `ping -c 3 homestead.local` (3 replies) and `getent hosts homestead.local` answered with `<node-d>`'s address, as did `getent hosts <node-d>.local`; `https://homestead.local:7443` showed the page, with `<node-d>` the leader | pass |
| 17 | all five, 14:16:16 | one `leader` (`<node-d>`) and four `eligible`, 2.5 minutes after the last join | pass |
| 18 | `<node-d>` stopped | stand-in: `sudo systemctl stop homestead.service` at 14:16:19, not a real unplug; a clean stop is gentler than a power cut. 9.2 s later `<node-a>` was `leader` and `<node-d>` `offline since 2026-12-05 14:16:18`, with the same five names and IDs; the page listed the same five, `<node-d>` `offline since 14:16` | pass, with a stand-in |
| 19 | `<node-b>`, `<node-c>`, `<node-e>`; each running node's page | `<node-a>` claimed the name at 14:17:01, 34 s after it began to lead. `<node-c>`'s first `getent`, in that same second, still gave `<node-d>`'s address; by 14:17:50 all three gave `<node-a>`'s. The pages of `<node-a>`, `<node-b>`, `<node-c>` and `<node-e>` loaded throughout | pass |
| 20 | `<node-d>` started | stand-in: `sudo systemctl start homestead.service` at 14:18:09.6. It was connected at once, `probation` for 60 s, and `leader` again at +60.1 s; the same five nodes | pass, with a stand-in |
| 21 | all five rebooted | stand-in: `systemctl reboot` on all five at once, not a power cut. The daemons started from 14:20:08 to 14:20:19; `homestead nodes` named a leader, with all five connected, at 14:21:23: 64 s after the last start, 75 s after the first. `<node-d>`, the best ranked, then took over, and claimed the name at 14:21:57 | pass, slower than "about 50 s" (finding 6) |
| 22 | `<node-c>` removed, 14:25:27 | `Removed node <id>.`; no longer listed; `<node-c>` reported `UNINITIALIZED` 0.8 s later; its data directory then held only the socket, and the service ran on | pass |
| 23 | `<node-b>`, then the rest | `This node left its cluster, and is uninitialized.`, `UNINITIALIZED`, and no longer listed. At the end `<node-a>`, `<node-b>` and `<node-e>` left. `leave` on `<node-d>`, the last leader-eligible node, was refused with exit 1: `homestead: this is the cluster's last leader-eligible node, so leaving would end the cluster. homestead leave --destroy-cluster deletes the cluster for good: its store, its CA, and every secret in it`. `--destroy-cluster` printed `The cluster is destroyed: this node was its last leader-eligible node. The node is uninitialized.` | pass |
| 24 | `<node-b>`, `<node-a>`'s page | by IP address: a new code, `351026`; the page's pending node with a new ID; `Approve`, then `Approved: ...`; the old record not listed | pass |
| 25 | all five | exit 0; `inactive`; the unit file gone; the data directory kept (empty, as every node had left) and the binary kept; a second `uninstall` exited 1 with `the service is not installed: /etc/systemd/system/homestead.service does not exist` | pass |

### Findings

1. **On Linux, neither the command line nor the daemon resolves `.local`
   names.** The binaries are built with `CGO_ENABLED=0`, so on Linux Go's own
   resolver runs. It ignores `mdns4_minimal` in `/etc/nsswitch.conf` and asks
   the DNS server, which knows no `.local` name. So `homestead login
   https://<node>.local:7443` and `homestead join <node>.local:7443` fail on
   Linux, while `getent hosts` on the same board answers. macOS resolves
   them. Steps 10 and 13 work by IP address.
2. **A join whose address does not resolve waits silently, for ever.** The
   daemon tries again every 2 s and logs the error at Info only; `homestead
   join` prints nothing until it is interrupted.
3. **A daemon in no cluster logs nothing at start.** A member logs `this node
   is a member of its cluster`; a fresh install's journal holds only
   systemd's line (step 5).
4. **Each join of a leader-eligible node unseats the leader for a while.**
   - When `<node-b>`'s join was approved, `<node-a>` stopped leading within
     a second and gave up `homestead.local`. It led again, and claimed the
     name again 35 s later.
   - At `<node-c>`'s join it stopped again. For about 20 s it followed
     `<node-b>`, which answered that it was not the leader: no node led.
   - A returning node (step 20) put another eligible node back into
     `probation` for about 3 s.

   This looks like spec "Eligibility and probation"'s condition, "completed
   a store merge with every leader-eligible peer it is connected to",
   applied to the leader itself when a new peer connects.
5. **The page and `homestead nodes` name an offline node's role
   differently:** `eligible` on the page, `ranked` on the command line
   (step 18).
6. **Step 21's figure.** A leader is chosen once the first node's 60 s
   probation is over and it has merged with its peers. With daemons that
   started over 11 s, a leader came 75 s after the first start, which was
   64 s after the last. "About 50 s" holds only when they all start together.

### Run again after the fixes

On 2026-12-05 at commit a2a95ea, which fixes findings 1 to 4, the same five
boards ran the steps those findings failed. They ran in the open cluster the
boards were left in, with no password set.

- **Step 5 (finding 3): pass.** A node left its cluster, and its service was
  restarted. The daemon's first line was `this node is in no cluster: it
  serves only its local socket, for homestead init or homestead join`.
- **Finding 2: fixed.** `sudo homestead join nosuchnode.local:7443`:
  - printed `Problem: ... no host on the local network answered for
    nosuchnode.local: 3 questions for its address ... went unanswered ...`
    once in 12 s;
  - then printed `The join keeps trying, as a member may be restarting.
    Ctrl-C stops it, and abandons the join.`;
  - the daemon logged the problem once;
  - Ctrl-C left the node uninitialized.
- **Steps 10 and 13 by name, on Linux (finding 1): pass.**
  - `homestead login https://homestead.local:7443` reached the cluster. A
    wrong `--ca-fingerprint` was given on purpose, so it was refused, and
    nothing was saved.
  - `sudo homestead join <node-d>.local:7443` joined, and was approved on
    the page at `https://homestead.local:7443`.
  - `sudo homestead join homestead.local:7443`, on another node, did the
    same.
- **Finding 4: fixed.**
  - Through a join, and a second join while the first joiner was still in
    probation, every node named the same leader at every look. No node
    logged `no longer leads` or `not the leader`.
  - When a stopped node's service was started again 15 s later, only that
    node showed `in probation` on the page. The other eligible nodes stayed
    `eligible`, and the leader kept leading.

### Not run

- **The Mac as a node:** steps 2 to 6 on macOS, the Mac half of step 15, and
  a Mac among the nodes in steps 14 and 17 to 21. Making the Mac a node is
  its owner's decision, which is still to be made. Step 10 ran on the Mac
  with the command line only.
- **The real unplug of step 18, and a power cut in steps 20 and 21:** the
  stand-ins in their rows were used.
