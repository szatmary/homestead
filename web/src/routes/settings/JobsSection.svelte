<!-- Scheduled jobs (public.proto, JobsService): each with when it runs next
     and how its last run went, and Run now, Pause or Resume, and Remove, which
     asks first. Jobs are made by command, API or assistant, not here. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import type { Job, JobsService } from "../../gen/homestead/v1/public_pb";
  import { JobRun_Result, type JobRun } from "../../gen/homestead/v1/records_pb";
  import { contractError, required } from "../../lib/api";
  import { Call } from "../../lib/call.svelte";
  import { dateTime } from "../../lib/format";
  import { errorText } from "../../lib/outcomes";
  import RemoveJobDialog from "./RemoveJobDialog.svelte";

  let { jobs }: { jobs: Client<typeof JobsService> } = $props();

  const uid = $props.id();
  let listed = $state.raw<readonly Job[] | null>(null);
  let listError = $state<string | null>(null);
  // Run now, Pause and Resume, one at a time.
  const change = new Call();
  let removing = $state<string | null>(null);

  const RESULTS: Record<Exclude<JobRun_Result, JobRun_Result.UNSPECIFIED>, string> = {
    [JobRun_Result.RUNNING]: "running",
    [JobRun_Result.DONE]: "done",
    [JobRun_Result.FAILED]: "failed",
    [JobRun_Result.INTERRUPTED]: "interrupted",
    [JobRun_Result.MISSED]: "missed",
  };

  // How run went, and when: it ended, or, for one that did not, it began or
  // was due.
  function lastRun(run: JobRun | undefined): string {
    if (run === undefined) return "never";
    if (run.result === JobRun_Result.UNSPECIFIED) throw contractError("a JobRun has no result");
    const at = run.finished ?? run.started ?? required(run.due, "JobRun.due");
    return `${RESULTS[run.result]} ${dateTime(at)}`;
  }

  function nextRun(job: Job): string {
    if (job.paused) return "paused";
    return job.nextRun ? dateTime(job.nextRun) : "never";
  }

  async function load(): Promise<void> {
    listError = null;
    try {
      listed = (await jobs.list({})).jobs;
    } catch (err) {
      listError = errorText(err);
    }
  }

  onMount(() => {
    void load();
  });

  function send(call: () => Promise<unknown>): void {
    void change.run(call, () => void load());
  }
</script>

<section class="page-section" aria-labelledby="{uid}-title">
  <h2 id="{uid}-title">Jobs</h2>
  {#if listError}<p class="error" role="alert"><bdi>{listError}</bdi></p>{/if}
  {#if change.error}<p class="error" role="alert"><bdi>{change.error}</bdi></p>{/if}
  {#if listed === null}
    {#if !listError}<p class="notice">Loading…</p>{/if}
  {:else if listed.length === 0}
    <p>No jobs yet.</p>
    <code>homestead job set &lt;name&gt; --at "0 4 * * *" images/check</code>
  {:else}
    <ul>
      {#each listed as job (job.name)}
        <li>
          <div class="what">
            <strong><bdi>{job.name}</bdi></strong>
            <span class="hint"><bdi>{job.schedule} {job.zone}</bdi></span>
            <code><bdi>{job.procedure}{job.request ? ` ${job.request}` : ""}</bdi></code>
          </div>
          <div class="runs">
            <span>Next: {nextRun(job)}</span>
            <span>
              Last: {lastRun(job.lastRun)}
              {#if job.lastRun?.detail}<bdi class="detail">{job.lastRun.detail}</bdi>{/if}
            </span>
          </div>
          <div class="buttons">
            <button
              type="button"
              aria-label="Run {job.name} now"
              disabled={change.running}
              onclick={() => send(() => jobs.run({ name: job.name }))}>Run now</button
            >
            <button
              type="button"
              aria-label="{job.paused ? 'Resume' : 'Pause'} {job.name}"
              disabled={change.running}
              onclick={() => send(() => (job.paused ? jobs.resume({ name: job.name }) : jobs.pause({ name: job.name })))}
              >{job.paused ? "Resume" : "Pause"}</button
            >
            <button
              type="button"
              class="danger"
              aria-label="Remove {job.name}"
              disabled={change.running}
              onclick={() => (removing = job.name)}>Remove</button
            >
          </div>
        </li>
      {/each}
    </ul>
  {/if}
</section>

{#if removing !== null}
  <RemoveJobDialog name={removing} {jobs} onclose={() => (removing = null)} onremoved={() => void load()} />
{/if}

<style>
  ul {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  li {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.5rem 1.5rem;
    padding: 0.6rem 0;
  }

  li + li {
    border-top: 1px solid var(--border);
  }

  .what,
  .runs {
    display: flex;
    flex-direction: column;
    min-width: 0;
    overflow-wrap: anywhere;
  }

  .what {
    flex: 1 1 14rem;
  }

  .runs {
    flex: 1 1 14rem;
  }

  .detail {
    display: block;
    color: var(--muted);
  }

  .buttons {
    display: flex;
    gap: 0.5rem;
    margin-left: auto;
  }
</style>
