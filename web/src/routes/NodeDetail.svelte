<!-- One node's page (spec §16): its own address, fixed facts, usage and its
     history, its name and priority, and removal. A PENDING node shows its
     facts and the Approve dialog instead. -->
<script lang="ts">
  import { Code, type Client } from "@connectrpc/connect";
  import ApproveDialog from "../components/ApproveDialog.svelte";
  import RemoveDialog from "../components/RemoveDialog.svelte";
  import Sparkline from "../components/Sparkline.svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { NodeState, Priority } from "../gen/homestead/v1/records_pb";
  import { errorText, type Meanings } from "../lib/api";
  import {
    bytes,
    clockTime,
    dateTime,
    gpu,
    machine,
    percent,
    priorityChoices,
    priorityMeaning,
    priorityName,
    role,
  } from "../lib/format";
  import type { ClusterStore } from "../lib/state.svelte";

  let { store, nodes, id }: { store: ClusterStore; nodes: Client<typeof NodesService>; id: string } = $props();

  // public.proto: NodesService.Update's table of outcomes.
  const MEANINGS: Meanings = {
    [Code.Aborted]: "The leader's hand-off timed out, so nothing changed. You can try again.",
    [Code.FailedPrecondition]: "That would leave the cluster with no leader-eligible node.",
    [Code.NotFound]: "This node is no longer an approved member.",
    [Code.InvalidArgument]: "The cluster refused the name or the priority.",
  };

  const uid = $props.id();
  const node = $derived(store.nodes.get(id));
  const samples = $derived(store.samplesOf(id));

  // The form shows the node's own values until the user changes one.
  let draftName = $state<string | null>(null);
  let draftPriority = $state<Priority | null>(null);
  const nameChange = $derived(node && draftName !== null && draftName !== node.name ? draftName : undefined);
  const priorityChange = $derived(
    node && draftPriority !== null && draftPriority !== node.priority ? draftPriority : undefined,
  );
  let saving = $state(false);
  let saveError = $state<string | null>(null);
  let saved = $state<string | null>(null);

  let reviewing = $state(false);
  let removing = $state(false);

  async function save(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    saving = true;
    saveError = null;
    saved = null;
    try {
      const { confirmed } = await nodes.update({ id, name: nameChange, priority: priorityChange });
      draftName = null;
      draftPriority = null;
      saved = confirmed
        ? "Saved."
        : "The change is recorded and waiting for another node to confirm it. It finishes on its own; you do not need to try again.";
    } catch (err) {
      saveError = errorText(err, MEANINGS);
    } finally {
      saving = false;
    }
  }
</script>

<p class="back"><a href="#/nodes">← All nodes</a></p>

{#if node === undefined}
  <h1>No such node</h1>
  <p>No pending or approved node has the id <bdi>{id}</bdi>. It may have been removed.</p>
{:else}
  <h1><bdi>{node.name}</bdi></h1>
  <ul class="standing">
    {#if node.state === NodeState.PENDING}
      <li>waiting for approval</li>
    {:else}
      <li>{role(node)}</li>
      {#if node.connected}
        <li>online</li>
      {:else if node.lastHeard}
        <li title="last heard {dateTime(node.lastHeard)}">offline since {clockTime(node.lastHeard)}</li>
      {:else}
        <li>offline, not heard from since this node started</li>
      {/if}
      {#if node.inProbation}<li>in probation</li>{/if}
      {#if node.missingDataKey}<li class="flag">missing the data key</li>{/if}
      {#if node.skewed}<li class="flag">clock skewed</li>{/if}
    {/if}
  </ul>

  {#if node.state === NodeState.PENDING}
    <p>
      Its join code is <span class="code">{node.joinCode}</span>.
      <button type="button" onclick={() => (reviewing = true)}>Review</button>
    </p>
  {/if}

  <section>
    <h2>Machine</h2>
    <dl>
      <dt>Address</dt>
      <dd>
        {#if node.address}
          <a href={node.address}><bdi>{node.address}</bdi></a>
        {:else}
          not known yet
        {/if}
      </dd>
      <dt>Hostname</dt>
      <dd><bdi>{node.hostname}</bdi></dd>
      <dt>System</dt>
      <dd><bdi>{machine(node.facts)}</bdi></dd>
      <dt>CPU</dt>
      <dd>
        {#if node.facts.cpuModel}<bdi>{node.facts.cpuModel}</bdi>{:else}model not reported{/if}
      </dd>
      <dt>GPU</dt>
      <dd>{#if node.facts.gpuModel}<bdi>{node.facts.gpuModel}</bdi>{:else}none it can read{/if}</dd>
      <dt>Disks</dt>
      <dd>
        {#each node.facts.disks as disk (disk.mount)}
          <div><bdi>{disk.mount}</bdi>: {bytes(disk.totalBytes)}</div>
        {:else}
          none reported
        {/each}
      </dd>
      <dt>Battery</dt>
      <dd>{node.facts.battery ? "yes" : "no"}</dd>
      <dt>Network</dt>
      <dd>{node.facts.wired ? "wired" : "not wired"}</dd>
      {#if node.reportedTime}
        <dt>Its clock</dt>
        <dd>{dateTime(node.reportedTime)}</dd>
      {/if}
    </dl>
  </section>

  {#if node.state === NodeState.APPROVED}
    <section>
      <h2>Usage</h2>
      {#if node.usage}
        <dl>
          <dt>CPU</dt>
          <dd>{percent(node.usage.cpuPercent)}</dd>
          <dt>Memory</dt>
          <dd>{bytes(node.usage.memUsedBytes)} of {bytes(node.facts.memTotalBytes)}</dd>
          {#each node.usage.disks as disk (disk.mount)}
            <dt>Disk <bdi>{disk.mount}</bdi></dt>
            <dd>{bytes(disk.usedBytes)} of {bytes(disk.totalBytes)}</dd>
          {/each}
          <dt>GPU</dt>
          <dd>
            {gpu(node.usage.gpu)}{#if node.usage.gpu.reading.case === "measured"}, {bytes(
                node.usage.gpu.reading.value.memUsedBytes,
              )} of its memory{/if}
          </dd>
        </dl>
      {:else}
        <p class="hint">No usage reported since this node started.</p>
      {/if}

      <h3>CPU, last hour</h3>
      <Sparkline values={samples.map((s) => s.cpuPercent)} height={48} label="CPU over the last hour" />
      <h3>Memory, last hour</h3>
      {#if node.facts.memTotalBytes > 0n}
        <Sparkline
          values={samples.map((s) => Number(s.memUsedBytes))}
          max={Number(node.facts.memTotalBytes)}
          height={48}
          label="Memory in use over the last hour"
        />
      {:else}
        <p class="hint">It reports no total memory, so its memory use cannot be drawn.</p>
      {/if}
    </section>

    <section>
      <h2>Settings</h2>
      <form onsubmit={save}>
        <label for="{uid}-name">Name</label>
        <input id="{uid}-name" bind:value={() => draftName ?? node.name, (v) => (draftName = v)} />
        <label for="{uid}-priority">Priority</label>
        <select id="{uid}-priority" bind:value={() => draftPriority ?? node.priority, (v) => (draftPriority = v)}>
          {#each priorityChoices as choice (choice)}
            <option value={choice}>{priorityName(choice)}</option>
          {/each}
        </select>
        <p class="hint">{priorityMeaning(draftPriority ?? node.priority)}</p>
        {#if saveError}<p class="error" role="alert"><bdi>{saveError}</bdi></p>{/if}
        {#if saved}<p role="status">{saved}</p>{/if}
        <button
          type="submit"
          class="primary"
          disabled={saving || (nameChange === undefined && priorityChange === undefined)}>Save</button
        >
      </form>
    </section>

    <section>
      <h2>Removal</h2>
      <p>Take this node out of the cluster for good.</p>
      <button type="button" class="danger" onclick={() => (removing = true)}>Remove…</button>
    </section>
  {/if}

  {#if reviewing && node.state === NodeState.PENDING}
    <ApproveDialog {node} {nodes} onclose={() => (reviewing = false)} />
  {/if}
  {#if removing && node.state === NodeState.APPROVED}
    <RemoveDialog
      {node}
      {nodes}
      onclose={() => (removing = false)}
      onremoved={() => {
        location.hash = "#/nodes";
      }}
    />
  {/if}
{/if}

<style>
  .back {
    margin: 0 0 0.5rem;
  }

  h1 {
    margin: 0;
  }

  .standing {
    display: flex;
    flex-wrap: wrap;
    gap: 0.25rem 1rem;
    margin: 0.25rem 0 1rem;
    padding: 0;
    list-style: none;
    color: var(--muted);
  }

  .standing .flag {
    color: var(--warn-text);
  }

  .code {
    font-family: var(--mono);
    letter-spacing: 0.1em;
  }

  section {
    margin-top: 1.5rem;
  }

  h2 {
    font-size: 1.125rem;
  }

  h3 {
    margin: 1rem 0 0.25rem;
    font-size: 0.875rem;
    color: var(--muted);
  }

  dl {
    display: grid;
    grid-template-columns: max-content 1fr;
    gap: 0.25rem 1.5rem;
    margin: 0;
  }

  dt {
    color: var(--muted);
  }

  dd {
    margin: 0;
    overflow-wrap: anywhere;
  }
</style>
