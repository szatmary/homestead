<!-- One node's page (spec §16): its own address, fixed facts, usage and its
     history, its name and priority, the paired storage it keeps for
     containers that no longer use it, and removal. A PENDING node shows its
     facts and the Approve dialog instead. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import ApproveDialog from "../components/ApproveDialog.svelte";
  import DeleteStorageDialog from "../components/DeleteStorageDialog.svelte";
  import RemoveDialog from "../components/RemoveDialog.svelte";
  import Sparkline from "../components/Sparkline.svelte";
  import type { KeptStorage, NodesService, WorkloadsService } from "../gen/homestead/v1/public_pb";
  import { NodeState } from "../gen/homestead/v1/records_pb";
  import { bytes, caOnPlainDisk, dateTime, diskUsage, diskWords, gpu, machine, offline, percent, role } from "../lib/format";
  import type { ClusterStore, HeldNode } from "../lib/state.svelte";
  import type { HeldView } from "../lib/workloads.svelte";
  import NameAndPriority from "./node/NameAndPriority.svelte";

  // view is undefined until the first view of containers arrives; it lists
  // the storage this node keeps.
  let {
    store,
    nodes,
    view,
    workloads,
    id,
  }: {
    store: ClusterStore;
    nodes: Client<typeof NodesService>;
    view: HeldView | undefined;
    workloads: Client<typeof WorkloadsService>;
    id: string;
  } = $props();

  const node = $derived(store.nodes.get(id));
  const samples = $derived(store.samplesOf(id));
  const kept = $derived((view?.kept ?? []).filter((k) => k.nodeId === id));

  // The node as it was when the user opened a dialog. The dialog keeps it
  // until it closes, even once Watch shows the node changed or gone, so that
  // the outcome of its call is always shown.
  let reviewing = $state.raw<HeldNode | null>(null);
  let removing = $state.raw<HeldNode | null>(null);
  // The kept storage to delete, and the name of the node that keeps it, as
  // they were when the user opened the dialog.
  let deleting = $state.raw<{ kept: KeptStorage; nodeName: string } | null>(null);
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
      {#if node.missingDataKey}<li class="flag">missing the data key</li>{/if}
      {#if node.skewed}<li class="flag">clock skewed</li>{/if}
    {/if}
  </ul>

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
        <dt>Software</dt>
        <dd>Homestead {node.version === "" ? "version unknown" : node.version}</dd>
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
      <dt>Battery</dt>
      <dd>{node.facts.battery ? "yes" : "no"}</dd>
      <dt>Network</dt>
      <dd>{node.facts.wired ? "wired" : "not wired"}</dd>
      {#if node.reportedTime}
        <dt>Its clock</dt>
        <dd>{dateTime(node.reportedTime)}</dd>
      {/if}
    </dl>
    <p title={node.diskEncryptionReason === "" ? undefined : node.diskEncryptionReason}>
      Disk: {diskWords(node.diskEncryption)}
    </p>
    {#if caOnPlainDisk(node)}
      <p class="flag">
        This node stores the cluster's CA key and secrets on a disk that isn't encrypted. Anyone who takes the disk can
        read them.
      </p>
    {/if}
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

    {#if kept.length > 0}
      <section class="page-section">
        <h2>Kept storage</h2>
        <p class="hint">Data of containers that no longer use this node.</p>
        <ul class="kept">
          {#each kept as k (k.id)}
            <li>
              <bdi>{k.container}</bdi>
              {#if k.deleting}
                <span class="hint">deleting</span>
              {:else}
                <button
                  type="button"
                  class="danger"
                  aria-label="Delete… {k.container}"
                  onclick={() => (deleting = { kept: k, nodeName: node.name })}>Delete…</button
                >
              {/if}
            </li>
          {/each}
        </ul>
      </section>
    {/if}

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
{#if deleting}
  <DeleteStorageDialog kept={deleting.kept} nodeName={deleting.nodeName} {workloads} onclose={() => (deleting = null)} />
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

  .flag {
    color: var(--warn-text);
  }

  .code {
    font-family: var(--mono);
    letter-spacing: 0.1em;
  }

  .kept {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .kept li {
    display: flex;
    align-items: center;
    gap: 0.75rem;
    margin-bottom: 0.25rem;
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
