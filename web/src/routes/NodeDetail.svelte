<!-- One node's page (spec §16): its own address, fixed facts, usage and its
     history, its name and priority, and removal. A PENDING node shows its
     facts and the Approve dialog instead. What needs the owner is said in a
     sentence: a missing data key or a skewed clock under the title, the CA
     on a disk that isn't encrypted under the Store CA box. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import ApproveDialog from "../components/ApproveDialog.svelte";
  import RemoveDialog from "../components/RemoveDialog.svelte";
  import Sparkline from "../components/Sparkline.svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { NodeState } from "../gen/homestead/v1/records_pb";
  import {
    bytes,
    dateTime,
    diskUsage,
    diskWords,
    gpu,
    machine,
    MISSING_DATA_KEY_WARNING,
    offline,
    percent,
    role,
    SKEWED_WARNING,
    version,
  } from "../lib/format";
  import type { ClusterStore, HeldNode } from "../lib/state.svelte";
  import NameAndPriority from "./node/NameAndPriority.svelte";

  let { store, nodes, id }: { store: ClusterStore; nodes: Client<typeof NodesService>; id: string } = $props();

  const node = $derived(store.nodes.get(id));
  const samples = $derived(store.samplesOf(id));

  // The node as it was when the user opened a dialog. The dialog keeps it
  // until it closes, even once Watch shows the node changed or gone, so that
  // the outcome of its call is always shown.
  let reviewing = $state.raw<HeldNode | null>(null);
  let removing = $state.raw<HeldNode | null>(null);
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
      {#if node.inProbation}<li>in probation</li>{/if}
      {#if node.connected}
        <li>online</li>
      {:else}
        {@const since = offline(node.lastHeard)}
        <li title={since.title}>{since.text}</li>
      {/if}
    {/if}
  </ul>

  {#if node.missingDataKey}
    <div class="banner"><span aria-hidden="true">⚠</span><p>{MISSING_DATA_KEY_WARNING}</p></div>
  {/if}
  {#if node.skewed}
    <div class="banner"><span aria-hidden="true">⚠</span><p>{SKEWED_WARNING}</p></div>
  {/if}

  {#if node.state === NodeState.PENDING}
    <p>
      Its join code is <span class="code">{node.joinCode}</span>.
      <button type="button" onclick={() => (reviewing = node)}>Review</button>
    </p>
  {/if}

  <section class="page-section">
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
      {#if node.state === NodeState.APPROVED}
        {@const built = version(node.version)}
        <dt>Software</dt>
        <dd title={built.title}>Homestead {built.text}</dd>
      {/if}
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
      <dt>Disk encryption</dt>
      <dd>
        {diskWords(node.diskEncryption)}{#if node.diskEncryptionReason !== ""}: <bdi>{node.diskEncryptionReason}</bdi>{/if}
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
    <section class="page-section">
      <h2>Usage</h2>
      {#if node.usage}
        <dl>
          <dt>CPU</dt>
          <dd>{percent(node.usage.cpuPercent)}</dd>
          <dt>Memory</dt>
          <dd>{bytes(node.usage.memUsedBytes)} of {bytes(node.facts.memTotalBytes)}</dd>
          {#each node.usage.disks as disk (disk.mount)}
            <dt>Disk <bdi>{disk.mount}</bdi></dt>
            <dd>{diskUsage(disk)}</dd>
          {/each}
          <dt>GPU</dt>
          <dd>
            {gpu(node.usage.gpu)}{#if node.usage.gpu.reading.case === "measured"}, {bytes(
                node.usage.gpu.reading.value.memUsedBytes,
              )} of its memory{/if}
          </dd>
        </dl>
      {:else}
        <p class="hint">No usage reported since the node serving this page started.</p>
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

    <section class="page-section">
      <h2>Name and priority</h2>
      <NameAndPriority {node} {nodes} />
    </section>

    <section class="page-section">
      <h2>Removal</h2>
      <p>Take this node out of the cluster for good.</p>
      <button type="button" class="danger" onclick={() => (removing = node)}>Remove…</button>
    </section>
  {/if}
{/if}

{#if reviewing}
  <ApproveDialog node={reviewing} {nodes} onclose={() => (reviewing = null)} />
{/if}
{#if removing}
  <RemoveDialog
    node={removing}
    {nodes}
    onclose={() => (removing = null)}
    onremoved={() => {
      location.hash = "#/nodes";
    }}
  />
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

  .code {
    font-family: var(--mono);
    letter-spacing: 0.1em;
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
