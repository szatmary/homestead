# Jobs

A job has the cluster make one call of its [API](api.md) at set times, with
nobody asking. A new cluster has none. For a daily check for newer images,
at 04:00:

```sh
homestead job set check-images --at "0 4 * * *" images/check
```

What the check finds shows on the **Images** tab, and as one line on the
**Doctor**, as `3 image updates`. It downloads nothing.

For a daily check for a new release of Homestead itself, at 05:00:

```sh
homestead job set check-updates --at "0 5 * * *" updates/check
```

It shows on the **Nodes** tab and the **Doctor**, as `v0.2.0 available`, and
installs nothing ([Updating](updating.md)).

## Making a job

```sh
homestead job set NAME --at SCHEDULE [--zone ZONE] PROCEDURE [REQUEST-JSON]
```

`job set` with a name that a job has replaces that job.

- **NAME** is lowercase letters, digits and `-`, 63 at most.
- **SCHEDULE** is cron's five fields: minute, hour, day of month, month and
  day of week (0 to 7, where 0 and 7 are Sunday). Each takes a number, `*`,
  a list (`1,15`), a range (`1-5`) or a step (`*/15`). When both days are
  restricted, either one matching is enough. There are no names and no
  `@daily`.
- **ZONE** is the time zone the schedule is read in, as `Europe/Paris`. By
  default it is the zone of the computer you run the command on, from `TZ`
  or `/etc/localtime`. If neither names one, the command says to pass
  `--zone`.
- **PROCEDURE** is one of these, written as `images/check` or
  `ImagesService/Check`:

  | Procedure                   | Request                                  |
  | --------------------------- | ---------------------------------------- |
  | `images/check`              | none                                     |
  | `images/removeoldtags`      | `{"tags":["team/app:1.0"]}`              |
  | `workloads/updateimage`     | `{"name":"app1"}`                        |
  | `workloads/goback`          | `{"name":"app1"}`                        |
  | `workloads/restart`         | `{"name":"app1"}`                        |
  | `workloads/stop`            | `{"name":"app1"}`                        |
  | `workloads/start`           | `{"name":"app1"}`                        |
  | `recipes/build`             | `{"name":"team/app"}`                    |
  | `recipes/deploy`            | `{"name":"team/app","tag":"abc123"}`     |
  | `updates/check`             | none                                     |
  | `updates/start`             | none, or `{"version":"v0.2.0"}`          |

The request is stored in the clear.

## Looking after jobs

```sh
homestead job list
homestead job run NAME      # make its call now
homestead job pause NAME
homestead job resume NAME
homestead job rm NAME
```

The web page lists the jobs under **Settings**, with **Run now**, **Pause**,
**Resume** and **Remove**. An assistant has the same through
[MCP](mcp.md).

## How jobs run

- The leader runs them, so a job runs once for the whole cluster.
- With no leader at its time, a job runs up to an hour late. After that the
  run is **missed**.
- A job whose run is still going isn't started again.
- A run cut off by a change of leader is **interrupted**, and isn't repeated.
- When the clock jumps ahead, a time it skips runs at the next minute there
  is. A time that comes twice runs once.
- A paused job runs none of the times that pass while it is paused.
- Only the last run of each job is kept.
- A build, an image update or an update of Homestead goes on after its job's run is **done**: the run
  only starts it.

If a split cluster has two leaders for a while, both run its jobs.
