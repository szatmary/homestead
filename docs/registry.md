# Registry

The cluster has an image registry of its own. Have the cluster build an
image from a recipe, or push one from your computer to any node, and run it
from a container file like any other image.

## Building an image

The cluster builds images from recipes, git repositories
([Recipes](recipes.md)).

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
  synced as a Cluster folder's sync is, on another store node too while one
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
  built for, to place the container on a node that can run it; and
  `WorkloadsService/ImageFolders`, the folders it names.
- A container named `registry` is refused: the registry's folder has that
  name.

## Listing and deleting

- The **Images** tab lists the latest tag of each image, by when it was
  pushed. Click one for its history: every tag, with the containers that
  use it. Then come the images your containers use from other registries,
  which have no size or history here. A size is that of the image's
  configuration and layers, compressed, as pushed. An image built for several
  platforms counts each platform's. The size in all counts a layer that two
  images share once.
- `homestead image list` prints every tag.
- **Remove** on the image's page, or `homestead image rm team/app:1.0`, deletes a
  tag. The command takes the name a container file uses too,
  `registry.homestead.internal/team/app:1.0`.
- **Deleting a tag frees its space an hour after the last push.** The tag
  goes at once. Every 10 minutes the registry looks for the layers and
  manifests that no tag names, and that no container runs by digest, as an
  updated one does, or can go back to. It deletes them once nothing has been
  pushed to it for an hour: a push under way uploads its layers, the
  first of them perhaps hours before the last, then the manifest that
  names them. A registry pushed to at least hourly frees nothing until a
  quiet hour comes. An upload left unfinished is deleted after 24 hours.
- **The first `workload back` of a container may fail** if its tag was pushed
  again since: before the first update the registry doesn't know that a
  container runs the old image, and may have deleted it. Going back then works
  only on nodes that still have the image.
- A node that pulled the image keeps it. The **Doctor** lists the old images
  on each connected node: those no container there was made from, running or
  not, and that no container runs or can go back to. It lists the registry's
  too: the tags before the latest that no container's definition names, and
  that no container runs or can go back to. Delete them there. Nothing deletes
  them by itself. Images share layers, so deleting several can free less than
  their sizes add up to.
- **An old image may be your own.** On a node, one you pulled or built by
  hand as the `homestead` account, and run no container from, is listed too.
- Scripts list and delete images through the API's `ImagesService`
  ([API](api.md)).

## Where the images are

- The registry keeps its files in a Cluster folder of its own, `registry`.
  Like every Cluster folder, it has a copy on every store node, and one copy
  in charge ([Storage](storage.md#cluster-folders)).
- The services whose copy is in charge serve the registry. Every node's
  port sends pushes and pulls on to them, and its loopback port, pulls.

## Costs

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
