# Updating

One command updates Homestead on every machine:

```sh
homestead update
```

It looks for the newest release, says what it will do, asks, and shows how
each machine goes until the end. In a script, `homestead update --yes` doesn't
ask; without it, and with no terminal, nothing is updated. Run it on any
computer where you have logged in with `homestead login`. The web page does the
same: when a check has found a release, the **Nodes** tab says
`v0.2.0 available`, with an **Update** button. So does an assistant, through
[MCP](mcp.md).

Nothing is installed unless you start it, or make a job that does.

**v0.1.0 and v0.1.1 can't update themselves.** Go from them to the next release
with the installer, once, on every machine, as the
[README](../README.md#installing) says. After that, `homestead update` is
enough.

Once the last machine is updated from v0.1.0 or v0.1.1, a recipe's next build
is also for the CPU types of the Linux machines that build no images. A recipe
that built before can then fail, for every type: if a base image lacks one, or
if a step needs emulation on a kernel older than Linux 6.7. A line in the
recipe's `.homestead` file, as `Platforms=linux/arm64`, keeps it to the types
it had. [Recipes](recipes.md#building-for-another-cpu-type) says more.

## What an update does

Machines are updated one at a time: first those that don't store the CA, then
the others, and the one that leads last. Each one downloads the release, checks
that Homestead's release key signed it, installs it and restarts its daemon.
The next begins only once that machine is back in the cluster, with the
containers that ran on it running. Each has 10 minutes.

- **Your containers keep running.** On each machine, Homestead's daemon
  restarts, and its services too if the machine stores the CA. A release that
  changes how storage works can restart the containers that use folders.
- **Files on Network and Cluster folders wait a moment** while Homestead
  restarts on the machine that serves them: a network folder's own, or the one
  in charge of the Cluster folder. A few operations can fail instead. If
  Homestead isn't back within minutes, the containers that use the folder are
  stopped, and start again once it is.
  [Storage](storage.md#when-the-network-folders-node-is-away) has the details.
  Local folders don't wait.
- **The web page and the API drop out for a moment** on the machine that
  restarts. `homestead update` waits, and goes on. When the leader restarts,
  another machine that stores the CA leads meanwhile, if you have one.
- **There is no automatic way back** to an older release. A bad release takes
  down one machine before the update stops.
- **Podman and the operating system aren't updated.** That stays with you.

Ctrl-C ends what the command shows, not the update.

```sh
homestead update v0.2.0    # a release you name, not the newest
homestead update status    # how the last update went
homestead update stop      # update no further machine
```

`stop` lets the machine that is being updated finish. It also cancels the
update of a machine that was off.

## Checking every day

Homestead doesn't look for releases by itself. This job has it look every day
at 05:00:

```sh
homestead job set check-updates --at "0 5 * * *" updates/check
```

It installs nothing. What it finds shows on the **Nodes** tab and the
**Doctor**, and so does a check that fails. Only the leader's memory holds it:
after an update, or when another machine comes to lead, it is gone until the
next check. To check now, run `homestead update check`.

A check asks github.com, which sees your home's internet address. It sends
nothing about your cluster.

A job can install new releases too, with `updates/start` in place of
`updates/check`. Then nobody is watching if one goes wrong.
[Jobs](jobs.md) says how to change or remove a job.

## A machine that is off

The update skips it, and says so: `v0.2.0 installed, but for node-d (off)`.
Leave it: when it is back, it is updated by itself. Machines on different
releases work together meanwhile, but what a new release adds may wait until
every machine has it. The Doctor names the machines it waits for.

If the machine isn't coming back, remove it on the web page, or with
`homestead node remove ID`.

## A Mac with Homebrew in `/usr/local`

On an Intel Mac, Homebrew makes `/usr/local/bin` belong to a person. Homestead
doesn't update itself there, because that person's programs could then have root
run something else in its place. The update stops at that Mac, before it
downloads anything, and says `/usr/local/bin isn't root's: use the installer`.
Don't change the folder's owner: Homebrew needs it.

Run the installer of the release on that Mac, as the
[README](../README.md#installing) says, then `homestead update` again: it takes
the Mac as done, and goes on. This is needed at every release.

## When a machine fails

The update stops at the first machine that doesn't come back well. The machines
after it stay on the release they run, and the cluster works on. The **Nodes**
tab, the Doctor and `homestead update status` name the machine, and why:

```
v0.2.0 stopped: node-b: disk full
```

1. Put right what it says. If it says too little, look on that machine:
   `sudo homestead status`, and its log, which is `sudo journalctl -u homestead`
   on Linux and `/Library/Logs/Homestead` on a Mac.
2. Run `homestead update` again. It begins with the machine that failed, and
   goes on to the others only once that one is well.

If the machine doesn't start Homestead any more, run the installer on it, as
the [README](../README.md#installing) says. It stays in the cluster.

While the failed machine is off, the same update can't be started again: the
command says `node-b failed and is off`. Turn it on, or remove it from the
cluster. A newer release can be started, and passes over that machine until it
is back.
