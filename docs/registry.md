# Registry

The cluster has an image registry of its own. Have the cluster build an
image, or push one from your computer to any node, and run it from a
container file like any other image.

## Building an image

With the `homestead` command, once `homestead login` has logged it in:

```sh
homestead build ./app -t team/app:1.0
```

It sends the folder to the cluster, prints the build's output, and puts the
image in the registry. A cluster with no admin password needs none at login.
An image that had the tag is replaced. A build that
fails says why, and puts nothing in the registry.

- The folder needs a `Containerfile` or a `Dockerfile`. All of the folder is
  sent, but for sockets; a `.containerignore` or `.dockerignore` keeps files
  out of the image.
- `--platform linux/arm64` or `linux/amd64` picks the CPU type. Without it,
  the image is for the leader's. The build runs on a build machine of that
  CPU type, a Mac too: with none connected, it is refused.
- The build machines are the leader-eligible nodes, unless you say
  otherwise: `homestead node set ID --builds yes` or `no` makes any node,
  a worker too, a build machine or not.
- A node runs one build at a time, and another waits. Stopping the command
  stops the build.
- Buildah builds it, in a container of its own, deleted after, with none of
  the cluster's secrets or folders. The build can reach the internet, and
  what else the node's network lets a container reach.
- `FROM` can't name an image in the cluster's own registry.
- Building needs a login or a token that can write
  ([API](api.md#imagesservice-the-clusters-images)).

## Pushing an image

Push to any node at its name under `.local` and port 7443, as
`node-a.local:7443`. The **Images** tab shows these steps with the address
of the node that answers: on a worker, the leader.

1. **Trust the web CA for that one address.** Download it under
   **Settings**: **Download the web CA certificate**. Save it as `ca.crt`
   in the address's folder:
   - Podman on Linux: `~/.config/containers/certs.d/node-a.local:7443/ca.crt`;
   - Podman on a Mac: the same path inside Podman's Linux VM, which
     `podman machine ssh` opens. The VM sees your home folder at the same
     path, so copy the file from there;
   - Docker on Linux: `/etc/docker/certs.d/node-a.local:7443/ca.crt`, or
     for rootless Docker,
     `~/.config/docker/certs.d/node-a.local:7443/ca.crt`;
   - Docker Desktop: `~/.docker/certs.d/node-a.local:7443/ca.crt`.

   Nothing else on your computer trusts the CA: not your browser, nor
   another address.
2. **Log in, once an admin password is set:**
   `podman login node-a.local:7443`, or `docker login node-a.local:7443`,
   with any user name and the admin password. While the cluster is open, anyone can push.
3. **Push:** `podman push <image> node-a.local:7443/<repo>:<tag>`. With
   Docker, `docker tag <image> node-a.local:7443/<repo>:<tag>`, then
   `docker push node-a.local:7443/<repo>:<tag>`.

- A repository's name is lowercase letters and digits, in parts joined by
  `/`, as `team/app`. Within a part, they may be joined by one `.`, one
  `_`, `__`, or any number of `-`.
- A tag is 1 to 128 letters, digits, `_`, `.` and `-`, and doesn't start
  with `.` or `-`.
- **The client must be built with Go 1.24 or later.** Port 7443 accepts
  only TLS 1.3 with a hybrid post-quantum key exchange
  ([API](api.md#tls)), which Go offers from 1.24. Podman and Docker
  built with an older Go are refused at the handshake.
- A push is done when it says so: each layer and manifest it finished is
  synced as a Synced folder's sync is, on another store node too while one
  is connected. The **Images** tab marks the size in all **not synced**
  while a store node's copy isn't in sync, as while no other is connected.
- A push that fills the disk of the node in charge fails, saying "no space
  on the node in charge", and what it uploaded is deleted at once.

## Running it

Name the image under the cluster's own host, `registry.homestead.internal`:

```ini
[Container]
Image=registry.homestead.internal/team/app:1.0
```

- No DNS knows that name. Each node pulls from its own loopback port,
  127.0.0.1:7445, over plain HTTP that never leaves the machine. Homestead
  writes a file in the `homestead` account's Podman settings that sends the
  name there:
  `~/.config/containers/registries.conf.d/homestead-registry.conf`.
- Homestead reads the image there too: the leader, the platforms it is
  built for, to place the container on a node that can run it; and the
  editor, the folders it names.
- A container named `registry` is refused: the registry's folder has that
  name.

## Listing and deleting

- The **Images** tab lists each tag with the size of its image: its
  configuration and layers, compressed, as pushed. An image built for
  several platforms counts each platform's. The size in all counts a layer
  that two images share once.
- `homestead image list` prints the same.
- **Remove** on the tab, or `homestead image rm team/app:1.0`, deletes a
  tag. The command takes the name a container file uses too,
  `registry.homestead.internal/team/app:1.0`.
- **Deleting a tag frees its space an hour after the last push.** The tag
  goes at once. Every 10 minutes the registry looks for the layers and
  manifests that no tag names, and deletes them once nothing has been
  pushed to it for an hour: a push under way uploads its layers, the
  first of them perhaps hours before the last, then the manifest that
  names them. A registry pushed to at least hourly frees nothing until a
  quiet hour comes. An upload left unfinished is deleted after 24 hours.
- A node that pulled the image keeps it.
- Scripts list and delete images through the API's `ImagesService`
  ([API](api.md)).

## Where the images are

- The registry keeps its files in a Synced folder of its own, `registry`.
  Like every Synced folder, it has a copy on every store node, and one copy
  in charge ([Storage](storage.md#synced-folders)).
- The services whose copy is in charge serve the registry. Every node's
  port sends pushes and pulls on to them, and its loopback port, pulls.

## Costs

- **A build is slow and can be large.** Each starts from nothing, and
  downloads all it needs again. It copies the image's whole file system for
  each step, and has no limit of CPU, memory or disk: a node whose disk
  fills also stops taking pushes. The first build on a node downloads the
  builder, 671 MB, which stays there.
- **Every store node holds every image:** on its disk, or on a Mac, in
  Podman's VM disk.
- **Pushes and pulls stop while the registry's copy in charge is away:**
  for the length of a restart, or up to 5 minutes after a crash. Each
  upgrade of Homestead restarts the services, so a node that pulls an image
  it doesn't have fails for that moment, and tries again. Containers that
  run, and those that restart on a node that has their image, don't need
  the registry.
- **A push crosses the network twice:** to the node in charge, then on to
  every other store node.
- **Any account on a node can pull the cluster's images,** with no
  password, through its loopback port ([SECURITY.md](../SECURITY.md)).
- **Older clients can't push:** Podman or Docker built with Go older than
  1.24.
