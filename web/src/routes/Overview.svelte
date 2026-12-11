<!-- The home page, which answers "does anything need me, and what is the
     cluster doing?": a banner for each PENDING node, one when there is no
     leader or a pair is skewed, a line for each node or container that
     needs attention, then the cluster's figures and usage. It lists no
     nodes and has no settings: those are the Nodes page's. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import ApproveDialog from "../components/ApproveDialog.svelte";
  import PendingBanner from "../components/PendingBanner.svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { NodeState } from "../gen/homestead/v1/records_pb";
  import { doctorTally } from "../lib/doctor";
  import { bytes, percent, SKEW_LIMIT } from "../lib/format";
  import { attention, totals } from "../lib/overview";
  import { nodeHref } from "../lib/route";
  import type { ClusterStore, HeldNode } from "../lib/state.svelte";
  import type { HeldView } from "../lib/workloads.svelte";

  let {
    store,
    nodes,
    view,
  }: {
    store: ClusterStore;
    nodes: Client<typeof NodesService>;
    // undefined until the first view of the containers arrives.
    view: HeldView | undefined;
  } = $props();

  const pending = $derived(store.ordered.filter((n) => n.state === NodeState.PENDING));
  const lines = $derived(attention(store.approved, view?.workloads ?? []));
  const needing = $derived(lines.filter((l) => l.kind === "container").length);
  const figures = $derived(totals(store.approved));
  const doctor = $derived(doctorTally(store.nodes.values()));
  // The node as it was when the user chose Review. The dialog keeps it until
  // it closes, even once Watch shows the node approved, rejected or gone, so
  // that the outcome of its call is always shown.
  let reviewing = $state.raw<HeldNode | null>(null);
</script>

<h1 class="visually-hidden">Overview</h1>

{#each pending as node (node.id)}
  <PendingBanner {node} onreview={() => (reviewing = node)} />
{/each}

{#if store.leaderId === "" || store.skewedPairs.length > 0}
  <div class="banner">
    <span aria-hidden="true">⚠</span>
    <div class="problems">
      {#if store.leaderId === ""}
        <p>No leader: changes to the cluster fail until a leader-eligible node can lead.</p>
      {/if}
      {#each store.skewedPairs as pair (`${pair.nodeAId} ${pair.nodeBId}`)}
        <p>
          The clocks of <bdi>{store.named(pair.nodeAId).name}</bdi> and <bdi>{store.named(pair.nodeBId).name}</bdi> are
          more than {SKEW_LIMIT} apart, so the two share no records until they agree.
        </p>
      {/each}
    </div>
  </div>
{/if}

<section aria-labelledby="attention-title">
  <h2 id="attention-title">Needs attention</h2>
  {#if lines.length === 0}
    <!-- Until the containers arrive, it can't say none of them needs
         attention. -->
    <p class="calm">{view === undefined ? "Loading the containers…" : "Nothing needs attention."}</p>
  {:else}
    <ul class="box lines">
      {#each lines as line (line.key)}
        <li>
          <a href={line.href}><bdi class="name">{line.name}</bdi> {line.says}</a>
        </li>
      {/each}
    </ul>
  {/if}
</section>

<section aria-labelledby="cluster-title">
  <h2 id="cluster-title">Cluster</h2>
  <ul class="figures">
    <li>
      <a class="box" href="#/nodes">
        <span class="label">Nodes</span>
        <span class="value">{figures.online} of {figures.approved} online</span>
      </a>
    </li>
    <li>
      <a class="box" href="#/workloads">
        <span class="label">Containers</span>
        {#if view === undefined}
          <span class="value">Loading…</span>
        {:else if view.workloads.length === 0}
          <span class="value">none yet</span>
        {:else}
          <span class="value">{view.workloads.length}</span>
          <span class="sub">{needing === 0 ? "none need attention" : `${needing} ${needing === 1 ? "needs" : "need"} attention`}</span>
        {/if}
      </a>
    </li>
    <li>
      {#if store.leaderId === ""}
        <div class="box">
          <span class="label">Leader</span>
          <span class="value">none</span>
        </div>
      {:else}
        <a class="box" href={nodeHref(store.leaderId)}>
          <span class="label">Leader</span>
          <span class="value"><bdi>{store.named(store.leaderId).name}</bdi></span>
        </a>
      {/if}
    </li>
    <li>
      <a class="box" href="#/doctor">
        <span class="label">Doctor</span>
        <span class="value">
          {#if doctor.problems === 0}
            all checks pass
          {:else}
            {doctor.problems} {doctor.problems === 1 ? "problem" : "problems"} on {doctor.nodes}
            {doctor.nodes === 1 ? "node" : "nodes"}
          {/if}
        </span>
      </a>
    </li>
  </ul>

  {#if figures.cpu !== null && figures.memory !== null}
    <dl class="box usage">
      <div>
        <dt>CPU</dt>
        <dd>{percent(figures.cpu.percent)} of {figures.cpu.cores} {figures.cpu.cores === 1 ? "core" : "cores"}</dd>
      </div>
      <div>
        <dt>Memory</dt>
        <dd>{bytes(figures.memory.usedBytes)} of {bytes(figures.memory.totalBytes)}</dd>
      </div>
      {#if figures.fullestDisk !== null}
        <div>
          <dt>Fullest disk</dt>
          <dd>
            {percent(figures.fullestDisk.percent)}, <bdi>{figures.fullestDisk.mount}</bdi> on
            <bdi>{figures.fullestDisk.node}</bdi>
          </dd>
        </div>
      {/if}
      {#each figures.gpus as g (g.id)}
        <div>
          <dt>GPU</dt>
          <dd>{percent(g.percent)} on <bdi>{g.node}</bdi></dd>
        </div>
      {/each}
    </dl>
  {/if}
</section>

{#if reviewing}
  <ApproveDialog node={reviewing} {nodes} onclose={() => (reviewing = null)} />
{/if}

<style>
  .problems {
    flex: 1;
  }

  h2 {
    margin: 1rem 0 0.5rem;
    font-size: 0.875rem;
    font-weight: 700;
    letter-spacing: 0.08em;
    text-transform: uppercase;
    color: var(--muted);
  }

  .box {
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: var(--radius);
  }

  .calm {
    margin: 0;
    color: var(--muted);
  }

  ul {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .lines li + li {
    border-top: 1px solid var(--border);
  }

  .lines a {
    display: block;
    padding: 0.6rem 0.75rem;
    color: inherit;
    text-decoration: none;
    border-left: 3px solid var(--warn);
  }

  .lines a:hover {
    background: var(--hover);
  }

  .name {
    font-weight: 600;
  }

  .figures {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(10rem, 1fr));
    gap: 0.75rem;
  }

  .figures .box {
    display: flex;
    flex-direction: column;
    gap: 0.2rem;
    height: 100%;
    box-sizing: border-box;
    padding: 0.75rem;
    color: inherit;
    text-decoration: none;
  }

  .figures a.box:hover {
    background: var(--hover);
  }

  .label {
    font-size: 0.75rem;
    letter-spacing: 0.06em;
    text-transform: uppercase;
    color: var(--muted);
  }

  .value {
    font-size: 1.1rem;
    font-weight: 600;
  }

  .sub {
    color: var(--muted);
  }

  .usage {
    display: flex;
    flex-wrap: wrap;
    gap: 0.5rem 2rem;
    margin: 0.75rem 0 0;
    padding: 0.6rem 0.75rem;
  }

  .usage dt {
    display: inline;
    color: var(--muted);
  }

  .usage dt::after {
    content: " ";
  }

  .usage dd {
    display: inline;
    margin: 0;
  }
</style>
