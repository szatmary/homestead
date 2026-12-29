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
- To change a container, edit its file and add it again. **Download** on the
  container's page gives the file as stored.
- `add` replaces what is stored, also a change made since you downloaded the
  file.
- Set each secret the file names first: `homestead secret set NAME` reads the
  value from standard input. A file that names a secret, network folder or
  shared device that doesn't exist is refused.
- A secret that the new file leaves out is deleted, if nothing else names it.
- `homestead workload remove app1` keeps its folders and secrets for a
  container of the same name. **Remove** on its page can delete them too.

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
