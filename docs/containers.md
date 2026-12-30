# Containers

A container is defined by one file: a Podman Quadlet `.container` file, with
a `[Homestead]` section that says where it runs.

## Adding and changing one

`app1.container`:

```ini
[Homestead]
Copies=1

[Container]
Image=docker.io/traefik/whoami:v1.10
PublishPort=8080:80
```

```sh
homestead workload add app1.container
homestead workload list
```

- The file's name is the container's name: lowercase letters, digits and
  `-`. A browser's second download, `app1 (1).container`, is refused: rename
  it first.
- To change a container, print its file, edit it and add it again:
  `homestead workload file app1 > app1.container`. Its first line,
  `# homestead: version ...`, isn't stored: with it, `add` replaces the
  container only if nothing changed it since. Leave it in.
- A file without that line, as **Download** on the container's page gives
  it, replaces a container only with `--replace`, also a change made since
  you downloaded it.
- Set each secret the file names first: `homestead secret set NAME` reads the
  value from standard input. A file that names a secret, network folder or
  shared device that doesn't exist is refused.
- A secret that the new file leaves out is deleted, if nothing else names it.
- `homestead workload remove app1` keeps its folders and secrets for a
  container of the same name. **Remove** on its page can delete them too.

## Updating an image

A node downloads an image once. When its tag, such as `latest`, names a newer
one, your container runs the old one until you update it. Nothing updates by
itself.

```sh
homestead image check
homestead workload update app1
homestead workload back app1
```

On the web page, the Images tab checks as it opens, and has an Update for each
container with a newer image. A container's page has Update, once a check found
one, and Go back.

- `image check` asks each registry, and each connected node, and lists every
  container as `current`, `update available`, `fixed` (its file names a
  digest, which never changes) or `unknown`, with the reason. It gives the
  versions where the image's makers labelled them.
- `workload update` has every connected node of the container download the
  image while the old one runs, and restarts the copies once all have it. A
  node that is away gets it when it is back. If a download fails, nothing
  changes, and the command says why.
- From then on every node runs that same image, until the next update.
  Without an update, a node runs what the tag named as it downloaded it, and
  two nodes may differ.
- `workload back` returns to the image from before the last update; called
  again, to the newer one. One previous image is kept. **It doesn't undo what
  the new version did to the app's data**: an app that changed its database
  may not start on the old image. Copy its folders first.
- A container that was stopped at its first update has no image to go back to.
- The file doesn't change. To run another tag, edit `Image=`: that drops the
  updated image, and the one before it.
- If the leader changes, or restarts, during the download, the update ends as
  `interrupted`. Run it again. The command follows it through such a change.

What an update costs, and to know before you run one:

- Every container that shares the updated one's network restarts with it.
- `Updated container X.`, and a success exit, come when the pin is written,
  before any node restarts the container. A new image that crashes on start
  still reports success. Check `homestead workload list` after.
- Ctrl-C stops the command waiting, not the update: it goes on in the cluster.
  Run `homestead workload list` to see where it got to.
- Each update leaves one more image on each node's disk: the one it runs and
  the one to go back to. A large image is gigabytes. The **Doctor** lists the
  images no container keeps, to delete ([Registry](registry.md)).
- A tag that names one image, such as `:1.2`, never shows an update. A moving
  tag, such as `latest`, is what gets one.
- A registry may delete an image an hour after its tag moves off it. A node
  that doesn't have that image then can't go back to it, and can't take the
  container over from a node that is gone while it is pinned, so `Failover=stay`
  can't move it. The cluster's own registry keeps pinned images
  ([Registry](registry.md)); another registry makes no such promise.

## `[Homestead]` keys

| Key              | Does                                                                    | Example                                                      | Default                  |
| ---------------- | ----------------------------------------------------------------------- | ------------------------------------------------------------ | ------------------------ |
| `Copies=`        | How many copies run, each on its own node; `all` is one on every node.  | `Copies=all`                                                 | 1                        |
| `Nodes=`         | The nodes that may run it, by ID (`homestead nodes`), space-separated.  | `Nodes=6f0a3c1e-2b4d-4e8f-9a1b-3c5d7e9f1a2b`                 | any node                 |
| `Failover=`      | When a copy's node is gone: `move` it after 5 minutes, or `stay`, to wait for the node. Not with `Copies=all`. | `Failover=stay`                 | `move`                   |
| `Group=`         | The containers of a group run on one node and share a private network, where they reach each other by name. One copy. | `Group=media`      | no group                 |
| `Device=`        | A shared device, by the name it is shared as (`homestead device list`). One line each. One copy. | `Device=zigbee`                            | none                     |
| `LocalFolder=`   | A folder each node keeps for itself ([Storage](storage.md)).            | `LocalFolder=/cache`                                         | none                     |
| `NetworkFolder=` | A network folder, by ID (`homestead folder list`); `:ro` to only read it. | `NetworkFolder=2b8f4d6a-9c1e-4a3b-8d5f-7e9a1c3b5d70:/media:ro` | none                   |
| `ClusterFolder=` | A folder the cluster keeps ([Storage](storage.md)). One copy.           | `ClusterFolder=/config`                                      | none                     |
| `KeepLogs=`      | `yes` keeps its logs on the nodes with **Store CA** on.                 | `KeepLogs=yes`                                               | not kept                 |
| `Web=`           | A web page to link to, as `port[/path]`. One line each.                 | `Web=8080/admin`                                             | `/` of each TCP port published, up to 16 |

## `[Container]` lines Homestead treats specially

| Line             | Does                                                                    | Example                                                      | Default                  |
| ---------------- | ----------------------------------------------------------------------- | ------------------------------------------------------------ | ------------------------ |
| `Image=`         | The image, with its registry. Required.                                 | `Image=docker.io/library/busybox:1.37`                       | none                     |
| `PublishPort=`   | A port on the node, as `[[ip:]host:]container[/udp]`. A node runs one container on each. | `PublishPort=8080:80`                       | none published           |
| `Secret=`        | A secret as an environment variable.                                    | `Secret=app1/TOKEN,type=env,target=TOKEN`                    | none                     |
| `Secret=`        | A secret as a read-only file, `mode=` 0400 unless given.                | `Secret=app1/key,type=mount,target=/etc/app/key,mode=0440`   | none                     |
| `Network=`       | `<name>.container` uses that container's network. Both are in one `Group=`; publish ports on the other. Or `host`, `none`, `private`, `pasta`, `slirp4netns`. | `Network=host` | Podman's, or the group's |
| `AddCapability=` | Only `NET_ADMIN`, for a VPN. Not with `Network=host`.                   | `AddCapability=NET_ADMIN`                                    | none                     |
| `AddDevice=`     | Only `/dev/net/tun`, for a VPN. Any other device is a `Device=`.        | `AddDevice=/dev/net/tun`                                     | none                     |

A container that uses another's network:

```ini
[Homestead]
Group=media

[Container]
Image=docker.io/library/busybox:1.37
Network=vpn.container
```

Other Quadlet lines work as Podman says, but those that reach further than an
account without root may: adding the file names each one refused, and why.
`[Install]`, `After=`, `Before=` and `Wants=` are ignored.

## Devices with linuxserver.io images

A container with a `Device=` reaches it through group 1023. linuxserver.io
images run as the user and group in `PUID` and `PGID`, so set `PGID=1023`:

```ini
[Homestead]
Device=zigbee

[Container]
Image=lscr.io/linuxserver/app1:latest
Environment=PGID=1023
```
