# Recipes

A recipe is a git repository that the cluster builds an image from. Its name
is the image's repository name, as `team/app`, and the repository holds a
`Containerfile` or a `Dockerfile` at its root. The cluster hosts it, or
fetches it from a git server of yours.

## Hosting one

Add your SSH public key, then push to the name you want; the push makes the
recipe.

```sh
homestead ssh-key add ~/.ssh/id_ed25519.pub
git remote add homestead ssh://git@homestead.local:7422/team/app
git push homestead main
```

- `homestead.local` is the cluster's leader. Any node's own name, as
  `node-a.local`, works too, and is the one to use if another cluster on the
  network holds `homestead.local`. 7422 is the default port:
  `homestead setting set --git-port PORT` changes it.
- The key exchange is post-quantum, `mlkem768x25519-sha256`, so the SSH
  client must be OpenSSH 9.9 or newer: macOS 27 (tried), or Debian 13 (not
  tried). Older ones, as on Debian 12, Raspberry Pi OS based on it and
  Ubuntu 24.04, say "no matching key exchange method".
- The cluster has one SSH host key, the same on every node, which your
  client accepts on the first connection.
- While the cluster has no admin password, anyone can push and fetch.
- A node takes 16 git connections at once, one git command each, and closes
  one that is idle for 10 minutes.
- A push that moves `main` or a tag builds it, and says where to watch.
  Other branches build nothing.

## Using your own git server

```sh
homestead secret set git-key < deploy_key
homestead recipe source team/app git@git.example:team/app --secret git-key
homestead recipe build team/app
```

- The address is `ssh://…` or `user@host:path`, with an unencrypted private
  key in the secret, or `https://…`, with a token in the secret if the
  repository is private. An HTTPS server's certificate must be publicly
  trusted. A name that only your network's mDNS knows, under `.local`, may
  not be found.
- The secret can't be deleted while the recipe uses it.
- Nothing polls the server: the cluster fetches `main` and the tags when you
  build.
- An SSH server's host key is trusted at the first fetch, and one that
  changes fails the build. Setting the source again forgets it.
- Pushes to such a recipe are refused. `homestead recipe source team/app ""`
  has the cluster host it again, with its history.

## Building

| Command                                 | Does                                             |
| --------------------------------------- | ------------------------------------------------ |
| `homestead recipe list`                 | Lists the recipes and their last builds.         |
| `homestead recipe build NAME [--tag T]` | Builds `main`, or a git tag, and prints it.      |
| `homestead recipe log NAME`             | Follows the build that runs, or shows the last.  |
| `homestead recipe cancel NAME`          | Ends the build that runs, and those queued.      |
| `homestead recipe deploy NAME TAG`      | Has each container of the image run `TAG`.       |
| `homestead recipe rm NAME`              | Deletes the recipe and its history, not images.  |

- The image is tagged with the git tag's name, or the start of the commit's
  hash; a commit built again gets `-2`, `-3`, so there is always a new tag.
- Stopping the command doesn't stop the build. A build cut short by a change
  of leader reads as interrupted: build it again.
- A build that fails says why, and puts nothing in the registry.
- The image is built for each CPU type among the cluster's Linux machines,
  and the Macs that are build machines, one type after the other. A file
  `.homestead` with the line `Platforms=linux/arm64` (or `linux/amd64`, or
  both, with a comma) limits it. If one type fails, so does the build.
- A connected build machine of the same type builds it. If there is none, any
  other connected one does ([below](#building-for-another-cpu-type)). The log
  says which machine builds for which type. While a machine of the cluster is
  still on v0.1.0 or v0.1.1, each build machine builds for its own type only,
  and only the build machines' types are built.
- A machine that is switched off still counts, both for its CPU type and as
  one still on v0.1.0 or v0.1.1, until you remove it from the cluster.
- The build machines are the leader-eligible nodes, unless you say
  otherwise: `homestead node set ID --builds yes` or `no` makes any Linux
  node or Mac a build machine or not. `homestead nodes` shows which are.
- A node runs one build at a time, and another waits.
- Buildah builds it, in a container of its own, deleted after, with none of
  the cluster's secrets or folders. The build can reach the internet, and
  what else the node's network lets a container reach.
- `FROM` can't name an image in the cluster's own registry.

## Building for another CPU type

Most definitions build unchanged for a type that no build machine has, if
their base images exist for it. Their `RUN` steps are then emulated: Buildah's
image holds QEMU, which runs the other type's programs. An emulated step is
much slower than one of the machine's own.

A definition that cross-compiles avoids that. Its first stage runs on the
build machine's own CPU, and has the compiler write a program for the other:

```dockerfile
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /app .

FROM scratch
COPY --from=build /app /app
ENTRYPOINT ["/app"]
```

- `$BUILDPLATFORM` is the build machine's type, and `$TARGETARCH` the type to
  build for, `amd64` or `arm64`. A stage must name `TARGETOS` and `TARGETARCH`
  in an `ARG` line to use them.
- Don't write `--platform=$BUILDPLATFORM`, or a fixed type, in the last
  `FROM`: its files could be of the wrong type, though the image is marked with
  the right one.
- `COPY` runs nothing, and isn't emulated. A `RUN` in the last stage is.
- With cgo, or in a language whose compiler writes only for its own CPU, the
  first stage needs a cross-compiler.
- An emulated step needs Linux 6.7 or later on the build machine. On an older
  kernel it fails, and the build says "needs emulation: Linux 6.7 or later". A
  definition that only cross-compiles builds there too. Otherwise, leave the
  type out with `Platforms=`, or, if another build machine has a newer kernel,
  run `homestead node set ID --builds no` for the one that hasn't.

## Deploying

Nothing is deployed until you ask. A deploy writes
`registry.homestead.internal/NAME:TAG` into the `Image=` line of every
container that runs `NAME`, at any tag or digest, and changes nothing else in
its definition; the container restarts, and a stopped one stays stopped.
Deploy an older tag to roll back.

## The Images tab

An image's page shows its history, then its recipe, if it has one; a recipe
with no image yet has a page too. The recipe shows its address, the files and commits of `main`, and the last build with
its log. **Build and deploy** builds `main` and, if that works, deploys the
tag built. The page makes both calls: close it during a build, and the build
goes on but nothing is deployed. Nothing else there changes anything.

## Costs

- **A build is slow and can be large.** Each starts from nothing, and
  downloads all it needs again. It copies the image's whole file system for
  each step, and has no limit of CPU, memory or disk: a node whose disk
  fills also stops taking pushes. The first build on a node downloads the
  builder, 671 MB, which stays there.
- **Each CPU type is a build of its own.** One machine of a type makes every
  build take longer, though it isn't a build machine, and an image that a
  definition names must exist for that type too. `Platforms=` leaves the type
  out.
- **A recipe that builds today can fail after an update from v0.1.0 or
  v0.1.1.** Once the last machine is updated, its next build is also for the
  other Linux machines' types. It fails if a base image lacks one of them, or
  if a step needs emulation on a kernel older than 6.7. Then no type's image is
  put in the registry. `Platforms=` with the types you had puts it right.
- **Git can take much memory on a leader.** A large file is held in memory
  several times over when git sends or stores it as a change to another
  version (measured: two versions of a 200 MB file pushed together, 418 MB
  to take the push and 930 MB to clone). There is no limit on a push.
- **Every store node holds every repository, with its history.**
