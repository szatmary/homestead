<!-- The Doctor (spec §6.8): for each APPROVED node, what it checked of what it
     needs to run containers. Nodes with a failed check come first. A failure
     shows its fix as text to copy; a note shows what it says as plain text.
     An offline node shows only that it is offline: its last results are
     stale. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import FixRun from "../components/FixRun.svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { NodeState } from "../gen/homestead/v1/records_pb";
  import { problemsOf } from "../lib/doctor";
  import { offline, version } from "../lib/format";
  import { nodeHref } from "../lib/route";
  import type { ClusterStore, HeldNode } from "../lib/state.svelte";

  let { store, nodes: nodesClient }: { store: ClusterStore; nodes: Client<typeof NodesService> } = $props();

  // The problems of a node that reports: none for an offline node.
  const failing = (node: HeldNode): boolean => node.connected && problemsOf(node).length > 0;

  const approved = $derived(store.ordered.filter((n) => n.state === NodeState.APPROVED));
  // Array.prototype.sort is stable, so each group keeps the order by name.
  const nodes = $derived([...approved].sort((a, b) => Number(failing(b)) - Number(failing(a))));
</script>

<h1>Doctor</h1>
<p class="hint">What each node needs to run containers, and what it found.</p>

{#each nodes as node (node.id)}
  {@const built = version(node.version)}
  <section class="node" aria-labelledby={`doctor-${node.id}`}>
    <header>
      <h2 id={`doctor-${node.id}`}><a href={nodeHref(node.id)}><bdi>{node.name}</bdi></a></h2>
      <span class="version" title={built.title}>{built.text}</span>
    </header>
    {#if !node.connected}
      {@const since = offline(node.lastHeard)}
      <p class="hint" title={since.title}>{since.text}</p>
    {:else if node.checks.length === 0}
      <p class="hint">No results yet.</p>
    {:else}
      <ul>
        <!-- Unkeyed: the names come from the node, which the page does not
             trust to keep them apart. -->
        {#each node.checks as check}
          <li>
            {#if check.note}
              <span class="mark note" role="img" aria-label="note">i</span>
            {:else if check.ok}
              <span class="mark ok" role="img" aria-label="passed">✓</span>
            {:else}
              <span class="mark bad" role="img" aria-label="failed">✗</span>
            {/if}
            <span class="name"><bdi>{check.name}</bdi></span>
            <span class="found"><bdi>{check.found}</bdi></span>
            {#if check.note}
              <bdi class="says">{check.fix}</bdi>
            {:else if !check.ok}
              <code class="fix">{check.fix}</code>
            {/if}
            <FixRun nodes={nodesClient} {node} {check} />
          </li>
        {/each}
      </ul>
    {/if}
  </section>
{/each}

<style>
  .node {
    margin-top: 1rem;
    padding: 0.5rem 1rem;
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: var(--radius);
  }

  header {
    display: flex;
    gap: 0.5rem;
    align-items: baseline;
  }

  h2 {
    margin: 0.25rem 0;
    font-size: 1.125rem;
  }

  .version {
    color: var(--muted);
    font-size: 0.875rem;
  }

  ul {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  li {
    display: grid;
    grid-template-columns: 1.25rem 8rem minmax(0, 1fr);
    gap: 0.25rem 0.5rem;
    align-items: baseline;
    padding: 0.4rem 0;
  }

  li + li {
    border-top: 1px solid var(--border);
  }

  .mark {
    font-weight: 700;
    text-align: center;
  }

  .mark.ok {
    color: var(--ok);
  }

  .mark.bad {
    color: var(--bad-text);
  }

  .mark.note {
    color: var(--muted);
    font-style: italic;
  }

  .name {
    font-weight: 600;
  }

  .found {
    color: var(--muted);
  }

  .says {
    grid-column: 3;
  }

  /* One click selects the whole fix, to copy. */
  .fix {
    grid-column: 3;
    padding: 0.25rem 0.5rem;
    background: var(--hover);
    border-radius: var(--radius);
    user-select: all;
    overflow-wrap: anywhere;
  }
</style>
