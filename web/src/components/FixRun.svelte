<!-- Runs the fix of one failed Doctor check on its node (spec §6.13): the
     button, the confirmation that lists the commands, the password sudo may
     need, and the run's output until it ends. It is made for every check, not
     only a failed one, so that a run's end stays shown after the node's next
     Doctor run finds the check passing. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { onDestroy } from "svelte";
  import { FixOutcome, type DoctorCheck, type FixRun, type NodesService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { errorText, FIX } from "../lib/outcomes";
  import type { HeldNode } from "../lib/state.svelte";

  // How often the run is read while it goes on.
  const POLL_MS = 1000;

  let { nodes, node, check }: { nodes: Client<typeof NodesService>; node: HeldNode; check: DoctorCheck } = $props();

  const uid = $props.id();
  const call = new Call(FIX);

  // What the user is doing: nothing, confirming, or giving the password of
  // the account sudo needs, which RunFix names.
  let step = $state<"idle" | "confirming" | "password">("idle");
  let account = $state("");
  let password = $state("");
  let refused = $state(false);
  // A run was going when this one was asked for. It is said only while that
  // run is followed: once it ends, its end shows as any run's does.
  let busy = $state(false);

  // The latest run read from the node, and whether it is still being read.
  let run = $state<FixRun>();
  let following = $state(false);
  // Why following stopped before the run's end, said in place of "running":
  // the node answered that it has no run, or asking it failed, in the call's
  // words. null while the run is followed, and once it ended.
  type Lost = { kind: "no run" } | { kind: "failed"; error: string };
  let lost = $state<Lost | null>(null);
  let destroyed = false;

  const runnable = $derived(!check.ok && !check.note && check.run.length > 0);

  onDestroy(() => {
    destroyed = true;
  });

  function ask(): void {
    call.error = null;
    step = "confirming";
  }

  function cancel(): void {
    password = "";
    refused = false;
    step = "idle";
  }

  async function send(): Promise<void> {
    // The password goes with this call alone: whatever the call's outcome, it
    // is not kept to be sent with the next one.
    const sent = password;
    password = "";
    refused = false;
    await call.run(
      () => nodes.runFix({ nodeId: node.id, check: check.name, password: sent }),
      (answer) => {
        refused = answer.outcome === FixOutcome.PASSWORD_REFUSED;
        switch (answer.outcome) {
          case FixOutcome.PASSWORD_NEEDED:
          case FixOutcome.PASSWORD_REFUSED:
            account = answer.account;
            step = "password";
            return;
          case FixOutcome.STARTED:
          case FixOutcome.BUSY:
            busy = answer.outcome === FixOutcome.BUSY;
            step = "idle";
            run = undefined;
            void follow();
            return;
          default:
            throw new Error(`RunFix answered outcome ${answer.outcome}, which the contract does not allow`);
        }
      },
    );
    // A failure ends the asking: sudo's own words are an error, not a reason
    // to ask for the password again.
    if (call.error !== null) step = "idle";
  }

  // Reads the node's run every second until it ends, the node has none, a
  // read fails, or the page leaves (spec §6.13, "Following a run ends").
  async function follow(): Promise<void> {
    if (following) return;
    following = true;
    lost = null;
    try {
      while (!destroyed) {
        let answer;
        try {
          answer = await nodes.fixRun({ nodeId: node.id });
        } catch (err) {
          if (!destroyed) lost = { kind: "failed", error: errorText(err, FIX) };
          return;
        }
        if (destroyed) return;
        if (answer.run === undefined) {
          lost = { kind: "no run" };
          return;
        }
        run = answer.run;
        if (run.ended) return;
        await new Promise((resolve) => setTimeout(resolve, POLL_MS));
      }
    } finally {
      following = false;
      busy = false;
    }
  }

  const ending = (r: FixRun): string => {
    if (r.error !== "") return r.error;
    return r.exitCode === 0 ? "finished" : `failed with exit code ${r.exitCode}`;
  };
</script>

{#snippet lostWords(lost: Lost)}
  {#if lost.kind === "no run"}
    <span><bdi>{node.name}</bdi> has no run now; its Homestead may have restarted</span>
  {:else}
    <span class="error" role="alert">can't tell how the run is going: <bdi>{lost.error}</bdi></span>
  {/if}
{/snippet}

{#if runnable || run || lost || call.error}
  <div class="fix-run">
    {#if runnable && step === "idle"}
      <button type="button" disabled={call.running || following} onclick={ask}>Run on <bdi>{node.name}</bdi></button>
    {:else if step === "confirming"}
      <p>Run these commands on <bdi>{node.name}</bdi>?</p>
      <ul class="commands">
        {#each check.run as command}
          <li><code>{command}</code></li>
        {/each}
      </ul>
      <button type="button" class="primary" disabled={call.running} onclick={() => void send()}>Run</button>
      <button type="button" disabled={call.running} onclick={cancel}>Cancel</button>
    {:else if step === "password"}
      <form
        onsubmit={(event) => {
          event.preventDefault();
          void send();
        }}
      >
        {#if refused}<p class="error" role="alert">sudo refused that password.</p>{/if}
        <label for="{uid}-password">
          <bdi>{node.name}</bdi>'s Homestead runs as <bdi>{account}</bdi>, and sudo needs its password.
        </label>
        <input id="{uid}-password" type="password" bind:value={password} autocomplete="off" />
        <button type="submit" class="primary" disabled={call.running}>Run</button>
        <button type="button" disabled={call.running} onclick={cancel}>Cancel</button>
      </form>
    {/if}
    {#if call.error}<p class="error" role="alert"><bdi>{call.error}</bdi></p>{/if}
    {#if busy}<p class="hint">A run is going on <bdi>{node.name}</bdi> already.</p>{/if}
    {#if run}
      <p class="status">
        <bdi>{run.check}</bdi>:
        {#if lost}{@render lostWords(lost)}{:else if !run.ended}<span>running</span>{:else}<span>{ending(run)}</span>{/if}
      </p>
      {#if run.truncated}<p class="hint">Earlier output was dropped.</p>{/if}
      <pre class="output"><bdi>{run.output}</bdi></pre>
    {:else if lost}
      <p class="status">{@render lostWords(lost)}</p>
    {/if}
  </div>
{/if}

<style>
  .fix-run {
    grid-column: 3;
  }

  .commands {
    margin: 0 0 0.5rem;
    padding: 0;
    list-style: none;
  }

  .output {
    margin: 0.25rem 0 0;
    padding: 0.25rem 0.5rem;
    max-height: 20rem;
    overflow: auto;
    background: var(--hover);
    border-radius: var(--radius);
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
</style>
