# Assistants (MCP)

An assistant, such as Claude, can see and run your cluster through tools
that Homestead offers over MCP, the Model Context Protocol. There are two
ways to connect one:

- **`homestead mcp`**, a command the assistant starts on your own computer.
  It uses your `homestead login`, so the assistant needs no token and no
  certificate. Use this one where you can.
- **`https://<node>:7443/mcp`**, on every node, for an assistant on a machine
  or in a container without the `homestead` command.

What the assistant reads, such as your containers' files and logs, goes to
the company that runs its model.

## With the command

Log in once, on the computer the assistant runs on:

```sh
homestead login https://node-a.local:7443
```

**Claude Code:**

```sh
claude mcp add homestead -- homestead mcp --read-only
```

Leave out `--read-only` to let it change the cluster too. Add
`--scope user` before `homestead` to have it in every project, not only the
folder you are in.

**Claude Desktop:** in its settings, under **Developer**, choose **Edit
Config**, add this to `claude_desktop_config.json`, and start it again:

```json
{
  "mcpServers": {
    "homestead": {
      "command": "/usr/local/bin/homestead",
      "args": ["mcp", "--read-only"]
    }
  }
}
```

- `--read-only` leaves out the tools that change anything. The saved login
  itself may still write, so an assistant that can also run commands on your
  computer can change the cluster by running `homestead`. Only a **Read**
  token keeps an assistant from it, over HTTP.
- `homestead mcp` ends at once if you aren't logged in, and says so on
  stderr, which assistants show in their logs.

## Over HTTP

Every node serves `/mcp` on its port, 7443, over Streamable HTTP. Any node
does: one that doesn't store the CA sends the request to the leader.

You can have the `homestead` command on a computer that isn't a node, and use
it as above instead. Build it as the [README](../README.md#trying-it) says,
and copy that system's `homestead` alone to the computer, in
`/usr/local/bin`. Don't run `homestead install` there: that makes the computer
run Homestead.

1. **Make a token** on the web page, under Settings, **API tokens**, or with
   `homestead token create NAME --scope read`. With a **Read** token the
   assistant is offered only the tools that change nothing. With a **Write**
   token it is offered all of them.
2. **Get the cluster's web CA**, on the same page: **Download the web CA
   certificate**.
3. **Call the node by a name in its certificate:** `node-a`, `node-a.local`
   or `homestead.local`. An IP address doesn't work.

**Claude Code** reads the CA from the file `NODE_EXTRA_CA_CERTS` names, which
has to be set each time it starts:

```sh
claude mcp add --transport http homestead https://node-a.local:7443/mcp \
  --header "Authorization: Bearer <token>"
NODE_EXTRA_CA_CERTS=$HOME/Downloads/homestead-web-ca.crt claude
```

That is where most browsers put the download: if yours put it elsewhere, or you
moved it, name that file.

Claude Code keeps the token, readable, in its configuration file.

- **The client must offer a post-quantum key exchange** in TLS 1.3
  ([API](api.md#tls)). Claude Code 2.1.358 on a Mac does (tried). Others
  haven't been tried: one that doesn't is refused at the handshake, whatever
  its settings.
- **The connectors of claude.ai can't reach your cluster.** They connect from
  Anthropic's servers, not from your computer, and your nodes are on your
  home network. That goes for the connectors you add in Claude Desktop by
  their address too. Use the command there. Don't open port 7443 to the
  internet for this.
- `/mcp` takes the token in `Authorization: Bearer` alone. It ignores the web
  page's login. Without a valid token the answer is 401.
- A request may be 1 MiB at most, and holds one message: a batch is refused.
- There are no sessions, and nothing is sent between answers. If the node
  stops or changes its role during a call, the answer is 503. A change may
  have been made by then: have the assistant look before it tries again.

## While the cluster is open

**Until you set the admin password, `/mcp` needs no token and offers every
tool to anyone who can reach port 7443**, as the API does. Set the password
first ([SECURITY.md](../SECURITY.md)).

## The tools

These only read:

| Tool | Gives |
| ---- | ----- |
| `list_nodes` | The nodes: state, processor, memory, disks, devices, and what their Doctor finds. |
| `list_containers`, `get_container` | The containers, where each runs or why it doesn't, and one's file. |
| `container_logs` | The last lines a container printed, 1,000 at most in one call. |
| `check_container_file` | What is wrong with a container file. Stores nothing. |
| `list_network_folders`, `list_secrets` | The network folders, and the secrets' names. |
| `list_images`, `list_old_images` | The images in the cluster's registry, and those nothing uses. |
| `check_images` | Which containers have a newer image. Downloads none. |
| `list_recipes`, `list_recipe_files`, `read_recipe_file`, `build_log` | The image recipes, their files, and the last build's output. |
| `list_jobs` | The [scheduled jobs](jobs.md), with each one's next and last run. |
| `get_update` | Whether there is a newer release of Homestead itself, and how the last [update](updating.md) went. |

These change the cluster:

| Tool | Does |
| ---- | ---- |
| `create_container`, `update_container`, `remove_container` | Adds, changes or removes a container, and its data if asked. |
| `start_container`, `stop_container`, `restart_container`, `move_container` | Runs a container, or not, or moves its copy off a disconnected node. |
| `update_image`, `go_back_image` | Has a container run its tag's newest image, or the one before. |
| `create_recipe`, `build_recipe`, `cancel_build`, `deploy_recipe` | Adds a recipe, builds it, and has its containers run the image. |
| `save_network_folder`, `remove_network_folder` | Adds, changes or removes a network folder. |
| `share_device`, `unshare_device` | Shares a node's device with containers, or stops. |
| `remove_old_images` | Deletes images that nothing uses. |
| `update_node` | Renames a node, or says whether it builds images. |
| `set_job`, `remove_job`, `pause_job`, `resume_job`, `run_job` | Makes, deletes, pauses, resumes or runs a [scheduled job](jobs.md). |
| `check_update`, `start_update`, `stop_update` | Looks for a newer release of Homestead itself, starts the [update](updating.md) of every node, or stops it. |

Each call is a call of the [API](api.md), and is allowed or refused as that
is.

- A long answer is cut at about 40,000 characters, and says so. Logs keep
  their newest lines.
- A build goes on when the assistant stops waiting for it. A change of leader
  interrupts it, and drops those that wait: ask for them again.
- `update_container` refuses a file that no longer names one of the
  container's secrets, as that can delete the secret for good, unless the
  assistant names the secret in `drop_secrets`.

**Never a tool:** the admin password and logins, API tokens, SSH keys, the
values of secrets, letting a node in or removing one, a node's **Store CA**
setting, the cluster's settings, the secret a recipe is fetched with, and
deleting one image that may be in use. Do those on the web page or with the
`homestead` command. A new secret is set with `homestead secret set NAME`,
before the container that names it is stored: the page only changes the value
of a secret that a stored container names.

The web page has no forms for containers, network folders, devices, or a
node's name and priority. Without an assistant, use `homestead workload`,
`homestead folder`, `homestead device` and `homestead node set`.

An assistant that can run commands on your computer is not held to this
list: it can run `homestead` itself, with your login.

## What the assistant is shown

- **The values of `Environment=` lines are hidden.** The assistant sees
  `NAME=<hidden>`, and when it sends the file back so, the stored value
  stays. It can set a new value, which it then knows.
- **The rest of a container's file is shown**, `Exec=` included. A password
  written there goes to the assistant. Keep passwords in secrets
  ([API](api.md#workloadsservice-containers)).
- **No tool's own answer shows a secret.** To set one, run
  `homestead secret set NAME` yourself.
- **An assistant that may write can get at your secrets all the same.** It can
  store a container that is given a secret and prints it, changed enough that
  the log doesn't blank it, and then read the log, or have the container send
  it elsewhere. Treat a **Write** token, and `homestead mcp` without
  `--read-only`, as if it could read every secret a container can use.
- **Logs are shown as the web page shows them:** the values of the
  container's secrets are blanked, but not the values of its `Environment=`
  lines, or anything else the program prints.

## Text that isn't yours

Logs, build output and the files of a recipe can hold text written by others,
and some of it may be written to look like instructions to an assistant: a
stranger's request to a web server ends up in its log. Homestead takes out
the control characters, and marks such text as something to read, not to
follow. That lowers the risk, and doesn't remove it: a model may still
follow what it reads.

- Give an assistant that reads logs a Read token, unless you watch what it
  does.
- Have your assistant ask before it uses a tool that changes something.
  Homestead marks which do, and marks `remove_container`,
  `remove_network_folder`, `unshare_device`, `remove_old_images`, `set_job`
  and `start_update` as needing a person, but it is the assistant's program
  that asks. The others can lose something too: `update_container` can delete a
  secret, if the call names it. The token is the only limit Homestead enforces.
