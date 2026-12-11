<!-- One node's page (spec §16), in panels: its standing under its name, then
     its usage with the last hour beside each figure, its machine, its
     settings, and removal. A PENDING node shows its join code and machine,
     and the Approve dialog. A missing data key or a skewed clock is a
     banner under the name; the CA on an unencrypted disk is under the Store
     CA box (NodeSettings). -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import ApproveDialog from "../components/ApproveDialog.svelte";
  import RemoveDialog from "../components/RemoveDialog.svelte";
  import Sparkline from "../components/Sparkline.svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { NodeState } from "../gen/homestead/v1/records_pb";
  import {
    bytes,
    clockTime,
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
  import NodeSettings from "./node/NodeSettings.svelte";

  let { store, nodes, id }: { store: ClusterStore; nodes: Client<typeof NodesService>; id: string } = $props();

  const node = $derived(store.nodes.get(id));
  const samples = $derived(store.samplesOf(id));

  // The node as it was when the user opened a dialog. The dialog keeps it
  // until it closes, even once Watch shows the node changed or gone, so that
  // the outcome of its call is always shown.
  let reviewing = $state.raw<HeldNode | null>(null);
  let removing = $state.raw<HeldNode | null>(null);
</script>

<div class="node">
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
          <li class="online">online</li>
        {:else}
          {@const since = offline(node.lastHeard)}
          <li class="offline" title={since.title}>{since.text}</li>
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
      <p class="join">
        Join code <span class="code">{node.joinCode}</span>
        <button type="button" onclick={() => (reviewing = node)}>Review</button>
      </p>
    {/if}

    {#if node.state === NodeState.APPROVED}
      <section class="page-section panel" aria-labelledby="usage-title">
        <div class="panel-head">
          <h2 id="usage-title">Usage</h2>
          {#if node.usage}<span class="hint">Last hour</span>{/if}
        </div>
        {#if node.usage}
          {@const usage = node.usage}
          {#if !node.connected}<p class="hint">Last reported {clockTime(usage.at)}</p>{/if}
          <dl class="usage">
            <div>
              <dt>CPU</dt>
              <dd>{percent(usage.cpuPercent)}</dd>
              <dd class="line">
                <Sparkline values={samples.map((s) => s.cpuPercent)} height={28} label="CPU over the last hour" />
              </dd>
            </div>
            <div>
              <dt>Memory</dt>
              <dd>{bytes(usage.memUsedBytes)} of {bytes(node.facts.memTotalBytes)}</dd>
              <dd class="line">
                {#if node.facts.memTotalBytes > 0n}
                  <Sparkline
                    values={samples.map((s) => Number(s.memUsedBytes))}
                    max={Number(node.facts.memTotalBytes)}
                    height={28}
                    label="Memory in use over the last hour"
                  />
                {:else}
                  <span class="hint">no total</span>
                {/if}
              </dd>
            </div>
            {#each usage.disks as disk (disk.mount)}
              <div>
                <dt>Disk <bdi>{disk.mount}</bdi></dt>
                <dd>{diskUsage(disk)}</dd>
              </div>
            {/each}
            <div>
              <dt>GPU</dt>
              <dd>
                {gpu(usage.gpu)}{#if usage.gpu.reading.case === "measured"}, {bytes(
                    usage.gpu.reading.value.memUsedBytes,
                  )} memory used{/if}
              </dd>
            </div>
          </dl>
        {:else}
          <p class="hint">No usage yet</p>
        {/if}
      </section>
    {/if}

    <section class="page-section panel" aria-labelledby="machine-title">
      <h2 id="machine-title">Machine</h2>
      <dl class="facts">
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
        <!-- Why it can't tell, as the Nodes list has it: a tooltip. -->
        <dd>
          <span
            class:detail={node.diskEncryptionReason !== ""}
            title={node.diskEncryptionReason === "" ? undefined : node.diskEncryptionReason}
            >{diskWords(node.diskEncryption)}</span
          >
        </dd>
        <dt>Battery</dt>
        <dd>{node.facts.battery ? "yes" : "no"}</dd>
        <dt>Network</dt>
        <dd>{node.facts.wired ? "wired" : "not wired"}</dd>
        {#if node.reportedTime}
          <dt>Clock</dt>
          <dd>{dateTime(node.reportedTime)}</dd>
        {/if}
      </dl>
    </section>

    {#if node.state === NodeState.APPROVED}
      <section class="page-section panel" aria-labelledby="settings-title">
        <h2 id="settings-title">Settings</h2>
        <NodeSettings {node} {nodes} />
      </section>

      <section class="page-section panel" aria-labelledby="remove-title">
        <h2 id="remove-title">Remove</h2>
        <p>Takes it out of the cluster for good.</p>
        <button type="button" class="danger" onclick={() => (removing = node)}>Remove…</button>
      </section>
    {/if}
  {/if}
</div>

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
  /* One column, narrow enough that the facts and the lines stay readable. */
  .node {
    max-width: 48rem;
  }

  .back {
    margin: 0 0 0.5rem;
  }

  h1 {
    margin: 0;
  }

  .standing {
    display: flex;
    flex-wrap: wrap;
    gap: 0.4rem;
    margin: 0.5rem 0 1rem;
    padding: 0;
    list-style: none;
  }

  .standing li {
    padding: 0.1rem 0.65rem;
    border: 1px solid var(--border);
    border-radius: 999px;
    background: var(--surface);
    color: var(--muted);
    font-size: 0.875rem;
  }

  /* The Nodes list's dots: filled online, hollow offline. */
  .standing .online::before,
  .standing .offline::before {
    content: "";
    display: inline-block;
    box-sizing: border-box;
    width: 0.55rem;
    height: 0.55rem;
    margin-right: 0.4rem;
    border-radius: 50%;
  }

  .standing .online::before {
    background: var(--ok);
  }

  .standing .offline::before {
    border: 2px solid var(--muted);
  }

  .join {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.5rem 0.75rem;
  }

  /* A value with more in its tooltip. */
  .detail {
    cursor: help;
  }

  .code {
    font-family: var(--mono);
    letter-spacing: 0.1em;
  }

  .panel {
    padding: 1rem 1.25rem;
  }

  .panel h2 {
    margin: 0 0 0.75rem;
    font-size: 1.125rem;
  }

  .panel-head {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 1rem;
  }

  .panel p {
    margin: 0 0 0.75rem;
  }

  .facts {
    display: grid;
    grid-template-columns: max-content 1fr;
    gap: 0.35rem 1.5rem;
    margin: 0;
  }

  /* A figure, then its last hour beside it. */
  .usage {
    display: grid;
    grid-template-columns: max-content max-content 1fr;
    align-items: center;
    gap: 0.35rem 1.5rem;
    margin: 0;
    font-variant-numeric: tabular-nums;
  }

  .usage > div {
    display: contents;
  }

  .usage dt {
    grid-column: 1;
  }

  .line {
    min-width: 6rem;
  }

  dt {
    color: var(--muted);
  }

  dd {
    margin: 0;
    overflow-wrap: anywhere;
  }
</style>
