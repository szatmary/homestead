<!-- The Doctor (spec §6.8): for each APPROVED node, what it checked of what it
     needs to run containers. Nodes with a failed check come first. A failure
     shows its fix: a command typed at the node as code, saying on which
     node, with a button that copies it; any other fix, as where to set
     something, as plain text, as a note shows what it says. An
     offline node shows only that it is offline: its last results are
     stale. -->
<script lang="ts">
  import { problemsOf } from "../lib/doctor";
  import { offline, version } from "../lib/format";
  import { errorText } from "../lib/outcomes";
  import { nodeHref } from "../lib/route";
  import type { ClusterStore, HeldNode } from "../lib/state.svelte";

  let { store }: { store: ClusterStore } = $props();

  // The two fixes typed at the node, by a person with sudo (doctor.FixCommand
  // and doctor.InstallCommand). The page copies its own text of one, and only
  // for a fix that is exactly it: never other text a node sent.
  const TYPED_AT_NODE = ["sudo homestead fix", "sudo homestead install"];

  // What the last Copy said, by the node and check it was for.
  let copyNote = $state<{ key: string; text: string } | null>(null);

  async function copy(key: string, fix: string): Promise<void> {
    try {
      await navigator.clipboard.writeText(fix);
      copyNote = { key, text: "Copied." };
    } catch (err) {
      copyNote = { key, text: `Could not copy: ${errorText(err)}` };
    }
  }

  // The problems of a node that reports: none for an offline node.
  const failing = (node: HeldNode): boolean => node.connected && problemsOf(node).length > 0;

  // Array.prototype.sort is stable, so each group keeps the order by name.
  const nodes = $derived([...store.approved].sort((a, b) => Number(failing(b)) - Number(failing(a))));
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
        {#each node.checks as check, i}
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
              {#if check.containers.length > 0}
                <bdi class="affects">Affects: {check.containers.join(", ")}</bdi>
              {/if}
              {@const command = TYPED_AT_NODE.find((c) => c === check.fix)}
              {#if !command}
                <bdi class="says">{check.fix}</bdi>
              {:else}
                {@const key = `${node.id}/${i}`}
                <code class="fix">{command}</code>
                <div class="copy">
                  <span>on <bdi>{node.name}</bdi></span>
                  <button
                    type="button"
                    aria-label={`Copy the ${check.name} fix for ${node.name}`}
                    onclick={() => copy(key, command)}>Copy</button
                  >
                  {#if copyNote?.key === key}<span role="status">{copyNote.text}</span>{/if}
                </div>
              {/if}
            {/if}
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

  .affects {
    grid-column: 3;
  }

  .copy {
    grid-column: 3;
    display: flex;
    gap: 0.5rem;
    align-items: baseline;
    color: var(--muted);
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
