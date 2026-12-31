# API

The web page and the `homestead` command-line tool use one API, and your
scripts can use it too. Every node serves it on its port, 7443. Any node
answers, passing the call on to the leader when it must.

An assistant uses it through MCP, which every node serves at `/mcp` on the
same port, with the same tokens ([Assistants](mcp.md)).

## Calling it

The API is [Connect](https://connectrpc.com) over HTTPS. Each call is a POST
of a JSON message to `/homestead.v1.<Service>/<Method>`, and the answer is a
JSON message:

```sh
curl --cacert web-ca.crt \
  -H 'Authorization: Bearer <token>' \
  -H 'Content-Type: application/json' \
  -d '{}' \
  https://hub1.local:7443/homestead.v1.NodesService/List
```

- The messages are in
  [`proto/homestead/v1/public.proto`](../proto/homestead/v1/public.proto).
  It also says, for each method, what it needs and which errors it returns.
- JSON follows protobuf's mapping: field names are in lowerCamelCase, an enum
  is its name (`"NODE_STATE_APPROVED"`), and a 64-bit number is a string
  (`"memTotalBytes": "435253248"`).
- An error has an HTTP error status, and a body with Connect's code and a
  message:
  `{"code":"invalid_argument","message":"api: the node's id: \"nope\" is not a UUID: invalid UUID length: 4"}`.
- `NodesService/Watch`, `WorkloadsService/Watch`, `WorkloadsService/Logs`,
  `RecipesService/Log` and `RecipesService/Build` stream their answers, which curl
  can't do. Use a Connect client made from
  the proto files, such as `connectrpc.com/connect` for Go or
  `@connectrpc/connect` for TypeScript.

## TLS

- A node accepts only TLS 1.3 with a hybrid post-quantum key exchange:
  X25519MLKEM768, SecP256r1MLKEM768 or SecP384r1MLKEM1024. It refuses any
  other client during the handshake.
  - curl needs to be built with OpenSSL 3.5 or later. On a Mac, use
    Homebrew's curl: the curl that comes with macOS can't connect.
  - Go 1.24 and later offer X25519MLKEM768 by default.
- The certificate comes from the cluster's web CA. Get that CA from any node:
  - Linux: `sudo cat /var/lib/homestead/web-ca.crt`.
  - Mac: `sudo cat "/Library/Application Support/Homestead/web-ca.crt"`.
  - The web page's Settings also offers it: **Download the web CA
    certificate**.
- The certificate names the node, as `hub1` and `hub1.local`, and
  `homestead.local`. It names no IP address, so call a node by name.

## Tokens

- Make a token on the web page, under Settings, **API tokens**. The page
  shows the token once.
  - A **Read** token sees the cluster.
  - A **Write** token also changes it.
- Send the token as `Authorization: Bearer <token>`.
- Revoke a token in the same place. A call that sends a revoked token is
  refused as `unauthenticated`.
- `homestead login` makes a Write token for the computer it runs on, and
  saves it there. Once logged in,
  `homestead token create NAME --scope read|write` makes a token for a
  script, and prints it once.
- **Until an admin password is set, the cluster is open.** Every call works
  with no token, and no token can be made. Set the password first
  ([SECURITY.md](../SECURITY.md)).

## Methods

Access is what a call needs:

| Access    | Who may call                                     |
| --------- | ------------------------------------------------ |
| `none`    | anyone                                           |
| `read`    | the web page's session, or a Read or Write token |
| `write`   | the web page's session, or a Write token         |
| `session` | the web page's session only, never a token       |

A call without what it needs is refused:
- `unauthenticated` with no valid session or token;
- `permission_denied` when the token's scope doesn't allow it.

### SetupService: the admin password

| Method                   | Access | Does                                                                                         |
| ------------------------ | ------ | -------------------------------------------------------------------------------------------- |
| `SetupService/Status`    | none   | Says whether an admin password is set.                                                       |
| `SetupService/Complete`  | none   | Sets the admin password: the first one, or a new one with the code `homestead reset-password` prints. |

### AuthService: the web page's session

| Method                        | Access  | Does                                                              |
| ----------------------------- | ------- | ----------------------------------------------------------------- |
| `AuthService/Login`           | none    | Checks the admin password and starts a session of 30 days, in a cookie. |
| `AuthService/Logout`          | session | Ends the session.                                                 |
| `AuthService/ChangePassword`  | session | Sets a new admin password.                                        |

### TokenService: API tokens

| Method                 | Access | Does                                               |
| ---------------------- | ------ | -------------------------------------------------- |
| `TokenService/Create`  | write  | Makes a token, and returns it: the only time it is shown. |
| `TokenService/List`    | read   | Lists the tokens, without the tokens themselves.   |
| `TokenService/Revoke`  | write  | Deletes a token.                                   |

### SSHKeyService: keys for git over SSH

| Method                 | Access | Does                                               |
| ---------------------- | ------ | -------------------------------------------------- |
| `SSHKeyService/Add`    | write  | Lets a public key push and fetch the image recipes. Refused while no password is set. |
| `SSHKeyService/List`   | read   | Lists the keys.                                    |
| `SSHKeyService/Remove` | write  | Deletes a key.                                     |

### SettingsService: the cluster's settings

| Method                 | Access | Does                                               |
| ---------------------- | ------ | -------------------------------------------------- |
| `SettingsService/Get`  | read   | Returns the settings: the ports of git over SSH, of the services and of image pulls. |
| `SettingsService/Set`  | write  | Changes the settings named.                        |

The ports are `git_port` (7422), `services_port` (7444) and `registry_port`
(7445), each 1024 to 65535, none 7443, and no two alike. From the command
line: `homestead setting list` and `homestead setting set --git-port PORT
--services-port PORT --registry-port PORT`. Every node moves to a new port
with no reinstall:

- git over SSH and image pulls listen on the new port before they close the
  old one, so a port another program holds leaves the old one serving, and
  is tried again. Connections open stay; containers keep running. A pull
  under way as its port moves may fail, and is tried again.
- A change of `services_port` replaces the services container of every node
  that holds the store. Cluster folders, the cluster's registry, secrets,
  recipes and kept logs can't be reached until it runs again. If another
  program holds the new port, they stay down on that node until it is freed
  or the port is changed.

### ClusterService: which cluster this is

| Method                 | Access | Does                                                                         |
| ---------------------- | ------ | ---------------------------------------------------------------------------- |
| `ClusterService/Info`  | none   | Returns the cluster CA's fingerprint, the cluster CA and the web CA.         |

### NodesService: the machines

| Method                        | Access | Does                                                                |
| ----------------------------- | ------ | ------------------------------------------------------------------- |
| `NodesService/List`           | read   | Returns every node.                                                 |
| `NodesService/Get`            | read   | Returns one node.                                                   |
| `NodesService/Watch`          | read   | Streams the nodes and the cluster's health.                         |
| `NodesService/History`        | read   | Returns a node's usage over the last hour.                          |
| `NodesService/Approve`        | write  | Admits a node that asked to join.                                   |
| `NodesService/Reject`         | write  | Refuses a node that asked to join, for good.                        |
| `NodesService/Remove`         | write  | Takes a node out of the cluster, for good.                          |
| `NodesService/Update`         | write  | Renames a node, changes its priority or whether it builds images.   |
| `NodesService/ShareDevice`    | write  | Shares a device on a node with containers, under a name.            |
| `NodesService/UnshareDevice`  | write  | Ends a device's share.                                              |

From a terminal, `homestead node set` renames a node and changes its
priority, and `homestead device` lists, shares and unshares devices.

### SecretsService: secrets

No call returns a secret's value.

- A name is 1 to 128 bytes of a-z, A-Z, 0-9, `.`, `_`, `-` and `/`. It
  starts with neither `-` nor `/`, doesn't end with `/`, and holds no `//`.
- Names under `system/` are the cluster's own. No call sets or deletes
  one, and no container names one.
- A value is 1 to 65536 bytes (64 KiB).
- Set is `unavailable`, "the secret store can't be reached now", while the
  secret store can't be reached; so are Create and Update of a container
  with new values. It is `internal` if the secret store answers in a way
  it never should. Nothing is written then.

| Method                       | Access | Does                                                     |
| ---------------------------- | ------ | -------------------------------------------------------- |
| `SecretsService/Set`         | write  | Stores a secret under a name. Refuses an empty value.    |
| `SecretsService/Delete`      | write  | Deletes a secret that no container or recipe uses.       |
| `SecretsService/ListNames`   | read   | Lists the secrets' names.                                |

### NetworkFoldersService: folders shared with containers

| Method                         | Access | Does                                                                              |
| ------------------------------ | ------ | --------------------------------------------------------------------------------- |
| `NetworkFoldersService/Save`   | write  | Adds or changes a network folder: a folder on a node, for containers on any node. |
| `NetworkFoldersService/Update` | write  | Changes the fields given of a network folder, and leaves the others.              |
| `NetworkFoldersService/Remove` | write  | Removes a network folder that no container uses.                                  |
| `NetworkFoldersService/Browse` | write  | Lists the folders in a folder on a node, to pick a network folder.                |

From a terminal, `homestead folder` lists, adds, changes and removes
network folders.

### ImagesService: the cluster's images

The images in the cluster's own registry ([Registry](registry.md)), and the
old ones its nodes keep. List,
Remove and RemoveOldTags are `unavailable` while the registry can't be reached, as while
its copy in charge moves; their message says why.

| Method                   | Access | Does                                                                             |
| ------------------------ | ------ | -------------------------------------------------------------------------------- |
| `ImagesService/List`     | read   | Lists the registry's tags, size, copies and recipes, and other images in use.    |
| `ImagesService/Remove`   | write  | Deletes a tag; what its image alone used is freed an hour after the last push.   |
| `ImagesService/Check`    | read   | Asks the registries which containers have a newer image. Downloads none.         |
| `ImagesService/ListOld`  | read   | Lists the images nothing uses, on each connected node and in the registry.       |
| `ImagesService/RemoveOld` | write | Deletes images nothing uses from a node.                                         |
| `ImagesService/RemoveOldTags` | write | Deletes tags nothing uses from the registry, but never the latest.          |

### RecipesService: image recipes

The image recipes, git repositories the images are built from
([Recipes](recipes.md)). The calls are `unavailable` while the recipes
can't be reached; their message says why.

| Method                     | Access | Does                                                                          |
| -------------------------- | ------ | ----------------------------------------------------------------------------- |
| `RecipesService/List`      | read   | Lists each recipe: where its repository is, and how its last build stands.    |
| `RecipesService/Files`     | read   | Lists the files of a commit, or of `main`.                                    |
| `RecipesService/File`      | read   | Returns one file's text; not one that isn't UTF-8 text of 256 KiB or less.    |
| `RecipesService/Commits`   | read   | Lists the newest 100 commits of `main`.                                       |
| `RecipesService/Log`       | read   | Follows the build that runs, or gives the last one's output and how it ended. |
| `RecipesService/Build`     | write  | Builds `main` or a git tag, fetching a recipe from elsewhere first.           |
| `RecipesService/Cancel`    | write  | Ends the recipe's build that runs, and those queued.                          |
| `RecipesService/SetSource` | write  | Has a recipe fetched from a git server, or hosted by the cluster.             |
| `RecipesService/Delete`    | write  | Deletes a recipe and its history. Its images stay.                            |
| `RecipesService/Deploy`    | write  | Has every container of the recipe's image run the tag given.                  |

### WorkloadsService: containers

A container's file, and its `[Homestead]` keys: [Containers](containers.md).

| Method                            | Access | Does                                                                                     |
| --------------------------------- | ------ | ---------------------------------------------------------------------------------------- |
| `WorkloadsService/List`           | read   | Returns every container, and the network folders.                                        |
| `WorkloadsService/Watch`          | read   | Streams the containers and the network folders.                                          |
| `WorkloadsService/Logs`           | read   | Streams what a container prints, on one of its nodes or all of them, and its kept lines. |
| `WorkloadsService/Create`         | write  | Stores a new container and its secrets, for the leader to place. At most 1 MiB in all.   |
| `WorkloadsService/Update`         | write  | Replaces a container's definition, and the values of its secrets. At most 1 MiB in all.  |
| `WorkloadsService/Remove`         | write  | Removes a container, and its folders and secrets if asked.                               |
| `WorkloadsService/Stop`           | write  | Stops every copy of a container until Start, through reboots and edits.                  |
| `WorkloadsService/Start`          | write  | Starts a stopped container again.                                                        |
| `WorkloadsService/Restart`        | write  | Restarts each copy of a container once. Refused while it is stopped.                     |
| `WorkloadsService/UpdateImage`    | write  | Begins to run the image a container's tag names now, once its nodes have it.             |
| `WorkloadsService/GoBack`         | write  | Begins to run the image a container ran before its last UpdateImage or GoBack.           |
| `WorkloadsService/Move`           | write  | Moves a container's copy off a disconnected node.                                        |
| `WorkloadsService/FieldsFromFile` | read   | Reads a container file into fields.                                                      |
| `WorkloadsService/FileFromFields` | read   | Writes the container file for those fields.                                              |
| `WorkloadsService/ImageFolders`   | write  | Lists the folders an image names as its volumes.                                         |

A container's environment variable can take its value from a secret: the
file's line `Secret=mediaserver/CLAIM_TOKEN,type=env,target=CLAIM_TOKEN`.

- In the fields, that variable is a row with `secret` set to the secret's
  name, and `value` empty. No answer carries a secret's value.
- Create and Update take new values in `secretValues`, by the secret's
  name, each 1 to 65536 bytes (64 KiB). They are stored in the same write
  as the container. A secret the file names must exist, or come with a
  value.
- Saving a container that no longer names a secret deletes the secret, in
  the same write, when no other container names it and no recipe is fetched
  with it. So does removing a container with its data.
- When only the recipes can tell whether a secret is still used, and they
  can't be read, such a call is `unavailable`, and changes nothing. So is
  `SecretsService/Delete`.

A container can also get a secret as a read-only file: the file's line
`Secret=app1/etc/app/key,type=mount,target=/etc/app/key,mode=0400`.

- In the fields, each is a `WorkloadSecretFile` in `secretFiles`
  (`WorkloadFields.secret_files`): its `path` in the container, absolute;
  its `secret`, the secret's name; and its `mode`, 0 to 0777. No answer
  carries its value, which comes in `secretValues` as a variable's does.
- The file belongs to the user the container runs as; a line can't choose
  another (`uid=` and `gid=` are refused). A line without `mode=` means
  0400.
- A path can't be a folder's, a mount's or another secret file's, above
  any of them, or inside a Network folder. Inside a Local or Cluster folder,
  or inside a mount, is fine.

### JobsService: scheduled jobs

A stored call the leader makes on a cron schedule, read in the job's IANA time
zone: [Jobs](jobs.md).

| Method              | Access | Does                                                                            |
| ------------------- | ------ | ------------------------------------------------------------------------------- |
| `JobsService/List`   | read   | Returns every job, with its next run and last run.                             |
| `JobsService/Set`    | write  | Makes a job, or replaces it; refuses a schedule that never comes.              |
| `JobsService/Remove` | write  | Deletes a job.                                                                  |
| `JobsService/Pause`  | write  | Stops a job from running until Resume.                                          |
| `JobsService/Resume` | write  | Lets a paused job run again, from its next time.                               |
| `JobsService/Run`    | write  | Makes a job's call now, whatever its schedule.                                 |

A job may call only an allow-listed procedure: `ImagesService/Check` and
`RemoveOldTags`; `WorkloadsService/UpdateImage`, `GoBack`, `Restart`, `Stop`
and `Start`; `RecipesService/Build` and `Deploy`; and `UpdatesService/Check`
and `Start`. None changes a login, a token, a job or who is a member, and none
carries a secret's value in its request, which the job's record keeps in the
clear.

### UpdatesService: updates of Homestead

Updates Homestead itself on every node, one at a time, to a release that
Homestead's release key signed. The leader does it, itself last. Nothing is
updated unless Start is called.

| Method                  | Access | Does                                                                                          |
| ----------------------- | ------ | --------------------------------------------------------------------------------------------- |
| `UpdatesService/Status` | read   | Returns the newest release found, and how far the last update is with each node.              |
| `UpdatesService/Check`  | write  | Looks for the newest release, and changes nothing.                                            |
| `UpdatesService/Start`  | write  | Begins the update to a release, or to the newest. After a failure it carries on.              |
| `UpdatesService/Stop`   | write  | Has no further node begun. The one being updated finishes.                                    |

A node has 10 minutes to come back: on the release, connected, its store in
step if it may lead, and the containers that ran on it running. The first that
doesn't stops the update. The next Start begins with it, and begins no other
until it is well. While it is off, Start for the same release is refused, as
"NAME failed and is off", until it returns or is removed; another release passes
it over. One that is just off is passed over, and updated as it returns. Its
state is one of `WAITING`, `DOWNLOADING`, `INSTALLING`, `DONE`,
`FAILED` and `OFF`, after `NODE_UPDATE_STATE_`.

Each answers with the same status, whose words are there to be shown as they
are. `standing` says how things stand on one line, and is never empty.
`summary` is the same, but empty when a person has nothing to do or to wait
for. `found` is what the last check found alone: a newer release, or why the
check failed. `offer` is the release a Start would take now, and `blocked` says
why there is none though one is out. `can_stop` says that an update runs, which
Stop would end after the node being updated. A caller who may only read gets no
`offer`, `blocked` or `can_stop`.
