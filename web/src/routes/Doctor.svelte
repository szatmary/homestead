<!-- The Doctor (spec §6.8): for each APPROVED node, what it checked of what it
     needs to run containers. Nodes with a failed check come first. A failure
     or a note shows its fix: a command typed at the node as code, saying on
     which node, with a button that copies it; any other fix, as where to
     set something, or what a note says, as plain text. An offline node
     shows only that it is offline: its last results are stale. Then the old
     images each node keeps, which take space and which nothing uses, and
     last the registry's (public.proto, ImagesService.ListOld). -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import OldImages from "../components/OldImages.svelte";
  import type { ImagesService, ImagesServiceListOldResponse, OldImage } from "../gen/homestead/v1/public_pb";
  import { problemsOf } from "../lib/doctor";
  import { offline, version } from "../lib/format";
  import { errorText, OLD_IMAGES } from "../lib/outcomes";
  import { nodeHref } from "../lib/route";
  import type { ClusterStore, HeldNode } from "../lib/state.svelte";

  let { store, images }: { store: ClusterStore; images: Client<typeof ImagesService> } = $props();

  let old = $state.raw<ImagesServiceListOldResponse | null>(null);
  let oldError = $state<string | null>(null);

  // The newest listing alone counts: one asked for before a delete may answer
  // after one asked for since.
  let newest = 0;

  async function loadOld(): Promise<void> {
    const mine = ++newest;
    try {
      const listed = await images.listOld({});
      if (mine !== newest) return;
      old = listed;
      oldError = null;
    } catch (err) {
      if (mine === newest) oldError = errorText(err, OLD_IMAGES);
    }
  }

  onMount(() => {
    void loadOld();
  });

  // One whose tag another image took has only its ID.
  const oldName = (image: OldImage): string => image.names.join(", ") || image.id.slice(0, 12);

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
{#if oldError}<p class="error" role="alert"><bdi>{oldError}</bdi></p>{/if}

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
            {#if check.note || !check.ok}
              {#if !check.note && check.containers.length > 0}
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
    {#if node.connected}
      {@const here = old?.nodes.find((n) => n.nodeId === node.id)}
      {#if here && here.error !== ""}
        <p class="error"><bdi>Old images: {here.error}</bdi></p>
      {:else if here}
        <OldImages
          rows={here.images.map((i) => ({ key: i.id, name: oldName(i), sizeBytes: i.sizeBytes, time: i.createdAt }))}
          from={node.name}
          note="Downloaded again if used again"
          remove={(rows) => images.removeOld({ nodeId: node.id, ids: rows.map((r) => r.key) })}
          onchange={() => void loadOld()}
        />
      {/if}
    {/if}
  </section>
{/each}

{#if old !== null && (old.registry.length > 0 || old.registryError !== "")}
  <section class="node" aria-labelledby="doctor-registry">
    <h2 id="doctor-registry"><a href="#/images">Registry</a></h2>
    {#if old.registryError !== ""}
      <p class="error"><bdi>Old images: {old.registryError}</bdi></p>
    {:else}
      <OldImages
        rows={old.registry.map((i) => {
          const name = `${i.repository}:${i.tag}`;
          return { key: name, name, sizeBytes: i.sizeBytes, time: i.pushedAt };
        })}
        from="the registry"
        note="Gone for good; space freed an hour after the last push"
        remove={(rows) => images.removeOldTags({ tags: rows.map((r) => r.key) })}
        onchange={() => void loadOld()}
      />
    {/if}
  </section>
{/if}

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
