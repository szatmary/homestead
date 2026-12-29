<!-- One node's page (spec §16), in panels: its standing under its name, then
     its usage with the last hour beside each figure, the devices it lists
     for containers (when it lists any), its machine, its settings, and
     removal. The settings are the Store CA box, which asks first and changes
     at once, and the priority of a node that stores the CA, in words. A
     PENDING node shows its join code and machine, and the Approve dialog. A
     missing data key or a skewed clock is a banner under the name; the CA on
     an unencrypted disk is a warning right under the Store CA box. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import ApproveDialog from "../components/ApproveDialog.svelte";
  import DeviceList from "../components/DeviceList.svelte";
  import RemoveDialog from "../components/RemoveDialog.svelte";
  import Sparkline from "../components/Sparkline.svelte";
  import StoreCaBox from "../components/StoreCaBox.svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { NodeState, Priority } from "../gen/homestead/v1/records_pb";
  import {
    bytes,
    CA_ON_PLAIN_DISK_DETAIL,
    CA_ON_PLAIN_DISK_WARNING,
    caOnPlainDisk,
    celsius,
    clockTime,
    dateTime,
    diskUsage,
    diskWords,
    gpu,
    machine,
    MISSING_DATA_KEY_WARNING,
    offline,
    percent,
    priorityMeaning,
    priorityName,
    poolUsage,
    role,
    SKEWED_WARNING,
    version,
  } from "../lib/format";
  import type { ClusterStore, HeldNode } from "../lib/state.svelte";

  let {
    store,
    nodes,
    id,
  }: {
    store: ClusterStore;
    nodes: Client<typeof NodesService>;
    id: string;
  } = $props();

  const uid = $props.id();

  const node = $derived(store.nodes.get(id));
  const samples = $derived(store.samplesOf(id));
  const cpuLine = $derived(samples.map((s) => s.cpuPercent));
  const memLine = $derived(samples.map((s) => Number(s.memUsedBytes)));
  // The GPU's line draws the samples that read it.
  const gpuLine = $derived(
    samples.flatMap((s) => (s.gpu.reading.case === "measured" ? [s.gpu.reading.value.percent] : [])),
  );

  // A line's label for a screen reader: what it draws, then its lowest and
  // highest values, which the line shows only by its shape.
  function lineLabel(what: string, values: readonly number[], text: (n: number) => string): string {
    if (values.length === 0) return what;
    return `${what}, ${text(Math.min(...values))} to ${text(Math.max(...values))}`;
  }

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
          <li class="online" class:troubled={node.missingDataKey || node.skewed}>online</li>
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
      <section class="page-section panel usage-panel" aria-labelledby="usage-title">
        <h2 id="usage-title">Usage</h2>
        {#if node.usage}
          {@const usage = node.usage}
          {@const hour = node.connected ? "the last hour" : `the hour to ${clockTime(usage.at)}`}
          {#if !node.connected}
            <p class="hint" title="last reported {dateTime(usage.at)}">Last reported {clockTime(usage.at)}</p>
          {/if}
          <div class="usage">
            <!-- Heads the lines; each line's label says it for a screen reader. -->
            <span class="hint line-head" aria-hidden="true">
              {node.connected ? "Last hour" : `Hour to ${clockTime(usage.at)}`}
            </span>
            <dl>
              <div>
                <dt>CPU</dt>
                <dd>{percent(usage.cpuPercent)}</dd>
                <dd class="line">
                  <Sparkline values={cpuLine} height={28} label={lineLabel(`CPU over ${hour}`, cpuLine, percent)} />
                </dd>
              </div>
              <div>
                <dt>Memory</dt>
                {#if node.facts.memTotalBytes > 0n}
                  <dd>{bytes(usage.memUsedBytes)} of {bytes(node.facts.memTotalBytes)}</dd>
                  <dd class="line">
                    <Sparkline
                      values={memLine}
                      max={Number(node.facts.memTotalBytes)}
                      height={28}
                      label={lineLabel(`Memory in use over ${hour}`, memLine, (n) => bytes(BigInt(n)))}
                    />
                  </dd>
                {:else}
                  <dd class="wide">{bytes(usage.memUsedBytes)} <span class="hint">no total</span></dd>
                {/if}
              </div>
              <div>
                <dt>GPU</dt>
                {#if usage.gpu.reading.case === "measured"}
                  <dd>{gpu(usage.gpu)}</dd>
                  <dd class="line">
                    <Sparkline values={gpuLine} height={28} label={lineLabel(`GPU over ${hour}`, gpuLine, percent)} />
                  </dd>
                {:else}
                  <dd class="wide">{gpu(usage.gpu)}</dd>
                {/if}
              </div>
              <!-- A GPU that shares the machine's memory has none of its own:
                   Memory above counts it. -->
              {#if usage.gpu.reading.case === "measured" && usage.gpu.reading.value.memUsedBytes !== undefined}
                <div>
                  <dt>GPU memory</dt>
                  <dd class="wide">{bytes(usage.gpu.reading.value.memUsedBytes)}</dd>
                </div>
              {/if}
              {#if usage.cpuCelsius !== undefined}
                <div>
                  <dt>CPU temperature</dt>
                  <dd class="wide">{celsius(usage.cpuCelsius)}</dd>
                </div>
              {/if}
              {#if usage.gpuCelsius !== undefined}
                <div>
                  <dt>GPU temperature</dt>
                  <dd class="wide">{celsius(usage.gpuCelsius)}</dd>
                </div>
              {/if}
              {#if usage.drives.length > 0}
                <div>
                  <dt>Drive temperatures</dt>
                  <dd class="wide"><bdi>{usage.drives.map((d) => `${d.name} ${celsius(d.celsius)}`).join(", ")}</bdi></dd>
                </div>
              {/if}
              {#if usage.fanRpm.length > 0}
                <div>
                  <dt>{usage.fanRpm.length === 1 ? "Fan" : "Fans"}</dt>
                  <dd class="wide">{usage.fanRpm.map((rpm) => `${rpm} rpm`).join(", ")}</dd>
                </div>
              {/if}
              {#if usage.zfsPoolsUnavailable}
                <div>
                  <dt>ZFS pools</dt>
                  <dd class="wide">can't be read</dd>
                </div>
              {/if}
              {#each usage.zfsPools as pool (pool.name)}
                <div>
                  <dt>ZFS pool <code><bdi>{pool.name}</bdi></code></dt>
                  <dd class="wide">{poolUsage(pool)}</dd>
                </div>
              {/each}
              {#each usage.disks as disk (disk.mount)}
                <div>
                  <dt>Disk <code><bdi>{disk.mount}</bdi></code></dt>
                  <dd class="wide">{diskUsage(disk)}</dd>
                </div>
              {/each}
            </dl>
          </div>
        {:else}
          <p class="hint" title="none reported since the node serving this page started">No usage reported yet</p>
        {/if}
      </section>

      {#if node.devices.length > 0}
        <section class="page-section panel" aria-labelledby="devices-title">
          <h2 id="devices-title">Devices</h2>
          <DeviceList {node} />
        </section>
      {/if}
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
        <!-- The page for detail: why it can't tell is under the words, where
             the Nodes list has room only for a tooltip. -->
        <dd>
          {diskWords(node.diskEncryption)}
          {#if node.diskEncryptionReason !== ""}
            <span class="hint reason"><bdi>{node.diskEncryptionReason}</bdi></span>
          {/if}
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
        <div>
          <StoreCaBox
            id="{uid}-store-ca"
            {node}
            {nodes}
            describedby={caOnPlainDisk(node) ? `${uid}-ca-warning` : undefined}
          />
        </div>
        {#if caOnPlainDisk(node)}
          <div class="banner" id="{uid}-ca-warning" title={CA_ON_PLAIN_DISK_DETAIL}>
            <span aria-hidden="true">⚠</span>
            <p>{CA_ON_PLAIN_DISK_WARNING}</p>
          </div>
        {/if}
        <!-- A node that doesn't store the CA has no priority to name. -->
        <p class="priority">
          {#if node.priority !== Priority.NEVER}Priority: {priorityName(node.priority)}{/if}
          <span class="hint meaning">{priorityMeaning(node.priority)}</span>
        </p>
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

  /* The Nodes list's dots: filled online, amber when the node needs the
     owner, hollow offline. */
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

  .standing .online.troubled::before {
    background: var(--warn);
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

  .code {
    font-family: var(--mono);
    letter-spacing: 0.1em;
  }

  .panel {
    padding: 1rem 1.25rem;
  }

  .panel h2 {
    margin: 0 0 0.75rem;
  }

  .panel > p {
    margin: 0 0 0.75rem;
  }

  /* The panel's padding ends it, not its last part's margin. */
  .panel > :global(:last-child) {
    margin-bottom: 0;
  }

  .priority {
    margin-top: 0.75rem;
  }

  .meaning {
    display: block;
    margin: 0;
  }

  .facts {
    display: grid;
    grid-template-columns: max-content 1fr;
    gap: 0.35rem 1.5rem;
    margin: 0;
  }

  .reason {
    display: block;
    margin: 0;
  }

  /* The panel's width decides whether each line sits beside its figure or
     under it. */
  .usage-panel {
    container-type: inline-size;
  }

  /* A figure, then its last hour beside it, under the lines' head. A figure
     with no line (a disk, GPU memory) runs on under the line column, so that
     only the figures with a line set the figure column's width. The list is
     a subgrid, so the head lines up with the lines. */
  .usage {
    display: grid;
    grid-template-columns: fit-content(12rem) max-content minmax(4rem, 1fr);
    align-items: center;
    gap: 0.35rem 1.5rem;
    font-variant-numeric: tabular-nums;
  }

  .line-head {
    grid-column: 3;
    margin: 0;
  }

  .usage dl {
    display: grid;
    grid-column: 1 / -1;
    grid-template-columns: subgrid;
    align-items: center;
    row-gap: 0.35rem;
    margin: 0;
  }

  .usage dl > div {
    display: contents;
  }

  .usage dt {
    grid-column: 1;
    overflow-wrap: anywhere;
  }

  .usage .wide {
    grid-column: 2 / -1;
  }

  /* The line's zero, so that a flat line reads as a chart, not a rule. */
  .line {
    border-bottom: 1px solid var(--border);
  }

  @container (max-width: 26rem) {
    .usage {
      grid-template-columns: fit-content(10rem) 1fr;
    }

    .line-head {
      grid-column: 1 / -1;
      justify-self: end;
    }

    /* Under its figure, with room before the next, so that it reads as
       the line of the figure above it. */
    .line {
      grid-column: 1 / -1;
      margin-bottom: 0.4rem;
    }
  }

  dt {
    color: var(--muted);
  }

  dd {
    margin: 0;
    overflow-wrap: anywhere;
  }
</style>
