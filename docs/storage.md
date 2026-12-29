# Storage

A container keeps its files in folders. Each folder is a path in the
container, and a place to keep it:

- **Local:** each node has its own. The folder is on the node that runs the
  container.
- **Network:** one folder, on a node you pick. Containers on any node use it
  over the network.
- **Cluster:** one folder, kept by the cluster: a copy on each store node, a
  node with **Store CA** on, kept the same. A container on any node uses it
  over the network.

Write folders in the `[Homestead]` section of the container file, or choose
them under **Folders** on the editor's Form tab.

Containers run only on Linux nodes for now, so Local folders are on Linux
nodes. A network folder can be on any node, a Mac included, and so can a
Cluster copy.

## An example

A media server that runs on either of two nodes, whose settings it finds on
either, whose cache stays on the node it runs on, and which reads a network
folder of films:

```ini
[Homestead]
# hub1 and nuc-office
Nodes=6f0a3c1e-2b4d-4e8f-9a1b-3c5d7e9f1a2b 0c2e4a6b-8d1f-4a3c-9e5b-7d9f1b3d5e7a
ClusterFolder=/config
LocalFolder=/cache
NetworkFolder=2b8f4d6a-9c1e-4a3b-8d5f-7e9a1c3b5d70:/media:ro

[Container]
Image=docker.io/example/mediaserver:latest
```

- `Nodes=` names nodes by ID.
- `NetworkFolder=` names a network folder by its ID: here, `/srv/media` on
  hub1. The editor shows its name.

| Kind    | Where the files are       | When the container moves                         |
| ------- | ------------------------- | ------------------------------------------------ |
| Local   | the node it runs on       | it gets the new node's folder; the old one stays |
| Network | the network folder's node | nothing changes                                  |
| Cluster | every store node          | nothing changes                                  |

## Paths in the container

A folder's path:
- is absolute and clean: `/config`, not `config` or `/data/../config`;
- is not `/`;
- has no colon, white space, quote, backslash, `%` or `$`;
- is at most 127 bytes, or fewer if many of its characters need escaping;
- is used once: not by two folders, nor by a `Volume=`, `Mount=` or
  `Tmpfs=` line too.

Only a Network folder can be read-only.

## Who owns the files

In the container, every file in a folder shows as owned by the user and
group of the process that looks, so the container can use it whatever user
it runs as. `chown` succeeds and changes nothing. The permission bits are
real. On the node's disk, the files belong to the `homestead` account,
but for Cluster copies: they are in the services' volume, owned by one of
the account's sub-IDs, the services container's. On a Mac, they are inside
Podman's VM. Each container has the 65536 user and group IDs of a Linux
image, `nobody` and `nogroup` included.

## Local folders

`LocalFolder=/cache`

- The folder is in Homestead's data directory on the node:
  `/var/lib/homestead/local/<container>/<path>`, with the path escaped as
  `systemd-escape --path` does (`/data/config` is `data-config`). So a
  container `app1` with `LocalFolder=/var/cache/app1` keeps it in
  `/var/lib/homestead/local/app1/var-cache-app1`.
- The data directory and each container's folder in it are mode 0700 and
  belong to the `homestead` account: only that account and root can read
  them.
- The folder is on the disk that holds `/var/lib/homestead`, usually the
  system disk. To keep a container's data on another disk, use a network
  folder.
- Homestead keeps no other copy of a Local folder.
- Each node that runs a copy of the container has its own folder. With
  `Copies=2`, the two copies don't see each other's files.
- **When the container moves,** it gets the new node's folder, empty the
  first time. The old node keeps its folder, and the container finds it
  again if it comes back.
- **When the node goes away,** its Local folders go with it. With
  `Failover=move`, the default, the container starts on another node after
  5 minutes, with that node's folder.

## Network folders

### Adding a network folder

On the **Storage** tab, **Add a network folder** asks for:
- **Name**: unique, whatever the case;
- **Node**: the node the folder is on;
- **Folder on that node**: type it, or pick it with **Browse** while the
  node is online;
- **Read only**.

**Save** has that node check the folder first, following links. It refuses:
- a path with no folder: "no such folder on hub1";
- a folder Homestead can't read and list: "Homestead can't read there";
- Homestead's data directory, a folder in it, or one that holds it, such as
  `/`, or `/var` on Linux: "Homestead's own folder";
- `/dev`, or a folder in it: "a device folder".

A writable network folder is saved even when Homestead can't write in its
folder ([Write access](#write-access-to-a-network-folder)).

The tab lists each network folder with its node, its folder, whether it is
read only, and the containers that use it. A row under a network folder says
why a node can't use it now. **Remove** is greyed while a container uses the
network folder.

### Using a network folder

`NetworkFolder=<network folder ID>:<path>`, or `NetworkFolder=<network
folder ID>:<path>:ro`

- The container gets the whole network folder at that path. There is no
  subfolder.
- The network folder must exist when the container is saved.
- Containers on any number of nodes can use one network folder at once.
- The node that runs the container mounts the network folder with FUSE, once
  for all its containers. Each file operation goes to the network folder's
  node over QUIC (HTTP/3), inside the cluster's TLS, or to the folder itself
  if the network folder is on the same node.
- The network folder's node answers only the nodes placed to run a container
  that uses the network folder.
- What another node changes in the network folder shows within a second.
- File locks hold among the containers of one node, not between nodes.

### Read-only

- **A Read only network folder:** its node refuses every change, and every node
  mounts it read only. In the editor, the **Read-only** box of its folders
  is ticked and greyed.
- **One container reading a writable network folder:** add `:ro`, or tick the
  folder's **Read-only** box. Only that container's mount is read only.

### When the network folder's node is away

- A container whose network folder can't be reached doesn't start. Its
  node's row on the container page says why, such as "hub1 is offline".
- If the network folder's node goes away while the container runs, each file
  operation waits for it for 2 minutes, and then fails. The container is
  stopped, and starts again once the network folder can be mounted.
- If only Homestead restarts on the network folder's node, the container
  runs on with its files open. File operations wait until it is ready again,
  for 10 minutes at most. These fail, and the rest go on:
  - operations on a file that was deleted, replaced, or made read-only
    while open, or on a filesystem that gives no file handles;
  - if Homestead crashed, or was killed, a change, such as a rename, that
    was sent and never answered: it may or may not have been made. A
    Homestead that stops, as for an upgrade, first says which changes were
    made. Then a change fails only if it still ran after 10 seconds, or if
    the container's node couldn't reach the network folder's node within 45
    seconds.
- If the network folder's node reboots, the container restarts.
- Changing a network folder's node, folder or Read only restarts the
  containers that use it.

### Write access to a network folder

Containers write a network folder's files as the `homestead` account
(`_homestead` on a Mac). A network folder usually belongs to another
account, so Homestead can often read it but not write it.

- A writable one shows "needs sudo homestead fix on
  hub1", and the containers that use it wait.
- The network folder's node then runs `homestead-fix`, a helper that runs as
  root (setuid), by itself. It gives the `homestead` account write access to
  the folder and everything in it, with ACLs:
  - Linux: POSIX ACL entries, with default entries so new files get them
    too. On ZFS, it first turns the dataset's ACLs on.
  - Mac: `chmod +a`.
  - A filesystem with no ACLs: it leaves the folder as it is.
  - It stops at another filesystem mounted inside the folder, and leaves a
    file with more than one hard link as it is.
  - It never opens up a system folder, a folder in one, or a folder that
    holds one: `/bin`, `/boot`, `/etc`, `/opt`, `/proc`, `/root`, `/run`,
    `/sbin`, `/sys`, `/usr`, `/var` and `/lib*`, and on a Mac also
    `/Applications`, `/Library`, `/System` and `/private`. A writable
    network folder there saves, but its containers wait: keep network
    folders in folders such as `/srv`, `/home` or `/mnt`.
- Once it has, the network folder clears by itself, and its containers start.
- Meanwhile, the Doctor's **Network folders** row for that node says
  "Homestead can't write /srv/media", with `sudo homestead fix` and
  **Copy**. If the helper fails, the row adds why. Then run
  `sudo homestead fix` on that node: it shows each command, and asks first.
- On a Mac, a folder macOS protects, such as Documents or an external
  volume, needs Full Disk Access for Homestead: "needs Full Disk Access on
  hub1". The Doctor says where to add it.
- When a network folder is deleted, made read only, or moved to another
  folder, the helper takes the access back.

[SECURITY.md](../SECURITY.md) says what the helper may do, and what a
network folder exposes.

## Cluster folders

`ClusterFolder=/config`

The container needs one copy: "Cluster needs one copy". It can run on any
node.

Every store node keeps a full copy of the folder, in its services: a
Podman container, `homestead-services`, that Homestead runs on each store
node. The copies are in the container's volume, also `homestead-services`.
On a Mac, that is inside Podman's Linux VM.

The cluster's [registry](registry.md) keeps its images in a Cluster folder
too, of its own.

### How the copies are kept

- One copy is in charge of the folder. The leader picks it.
- The node that runs the container mounts the folder with FUSE, as it mounts
  a network folder. Each file operation goes over the network to the copy in
  charge, through its node's port, even from that node.
- The copy in charge logs each change, and streams the log to each other
  copy, compressed with zstd, over QUIC inside the cluster's TLS. Each copy
  applies the changes in order.
- A container's sync (`fsync`) returns once the copy in charge has it on
  its disk, and one other copy has applied and synced every change up to
  it.
- While no other copy is connected and caught up, a sync waits for the
  copy in charge alone, and the page shows **not synced**.
- A copy too far behind for the log, or that differs, catches up by
  comparing its files with the copy in charge, and copying what differs.

### When the copy in charge is away

- **While its node restarts, or is away for less than 5 minutes,** it
  stays in charge, and the folder stalls. Each file operation waits for it
  for 2 minutes, and then fails. The containers that use the folder, on
  every node, are stopped, and start again once the folder can be mounted.
- **When its services restart,** as each upgrade of Homestead on that node
  makes them, the containers that use the folder run on, as when Homestead
  restarts on [a network folder's
  node](#when-the-network-folders-node-is-away).
- **After 5 minutes away,** or 5 minutes in which its services don't
  answer, the copy furthest along takes charge, of the connected store
  nodes whose services answer. A copy left partly copied, or empty while
  another holds data, isn't chosen.
- **Removing a connected store node** first moves the charge of its
  folders to other copies, within 2 minutes. If one doesn't move, the node
  isn't removed. **Remove anyway** removes it, and loses what no other copy
  took.

When the container moves, nothing changes: it uses the copy in charge from
any node.

### What can be lost

- The changes the new copy in charge hadn't got when the old one went away.
  A sync the container finished is on another copy already, unless the page
  showed **not synced** then.
- If the node with the furthest copy is down too, the furthest copy among
  the nodes that are up takes charge.
- When the old node comes back, its copy is made the same as the copy in
  charge. If it was only cut off, and its copy went on taking changes, what
  it took after the move is lost.
- Turning **Store CA** off for the node in charge moves the charge with no
  hand-off, so the same can be lost.

### Store nodes coming and going

- A node whose **Store CA** is turned on gets a copy of every Cluster
  folder, copied from the copy in charge.
- Turning **Store CA** off keeps the node's copies on its disk. They are no
  longer kept up to date, and catch up if it is turned on again.
- A node that leaves the cluster, or is removed from it, deletes its
  services' volume, and the copies in it.

### What the page shows

Under **Cluster folders** on the container page, each folder lists each store
node's copy:

| State       | Means                                                               |
| ----------- | ------------------------------------------------------------------- |
| in sync     | it holds every change the copy in charge holds                      |
| behind      | the node is connected, and its copy holds fewer changes             |
| catching up | it differs, or is partly copied: it catches up, or waits to         |
| down        | the node is not connected, or its services don't answer             |
| not synced  | the copy in charge, while no other copy is connected and caught up  |

When a node's services don't run, the Doctor shows a **Services** row for it.

## In the editor

The Form tab's **Folders** section has a row for each folder: its path in
the container, and where it is kept.
- Choose **Local**, **Network** or **Cluster**. **Network** adds a second
  list to pick the network folder; with no network folders it is greyed, and
  a link says **Add a network folder in Storage**.
- **Cluster** is greyed, saying why, until the container can have it.
- A Network row has a **Read-only** box.
- **Add a folder** adds a row, and **Remove** takes one out.

For a new container, the folders the image names as its volumes (a
Dockerfile's `VOLUME` lines) become Local folders once you enter the image.

Named volumes aren't supported: `Volume=data:/config` is refused with "use
LocalFolder=". When the editor reads a file that has one, it moves it to
Folders as `LocalFolder=/config`, and says so. A `Volume=` with a host path,
other than Homestead's own folders or `/dev`, binds that path on whichever
node runs the container.

### Removing a container

For a container with Local or Cluster folders, **Remove** offers **Also
delete its folders on every node**, unticked.
- Ticked: each node deletes the container's Local folders, and each store
  node its Cluster copies. A node that is off deletes them once it is back.
- Unticked: they stay, and a container made again with the same name finds
  them.
- A network folder is never touched.

## Costs

- **A network folder is on one node.** While that node is down, every container
  that uses the network folder, on any node, stops and waits.
- **A Local folder is on one node.** A container that moves leaves its data
  there, and starts empty on a node it never ran on.
- **A Cluster folder stalls while its copy in charge is away:** for the
  length of a restart, or up to 5 minutes after a crash. Every container
  that uses it, on any node, waits meanwhile.
- **Every Cluster file operation crosses the network** to the copy in
  charge, over Wi-Fi for a node on Wi-Fi.
- **A Cluster folder can lose recent changes** when the node in charge dies
  or is cut off ([What can be lost](#what-can-be-lost)).
- **Cluster costs disk and network.** Every store node keeps a full copy of
  every Cluster folder, and each change crosses the network to every one of
  them.
- **Turning Store CA off doesn't delete the node's copies.** Removing the
  node from the cluster does.
- **A sync in a Cluster folder waits for another copy** to apply and sync
  it.
- **File locks don't hold between nodes.** Two containers on different
  nodes can't lock a network folder's files against each other.
