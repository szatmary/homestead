<!-- The Doctor (spec §6.8): only what to change. For each connected APPROVED
     node, each check that failed, with its fix: a command typed at the node
     as code, saying on which node, with a button that copies it; any other
     fix, as where to set something, as plain text. Then the old images the
     node keeps, which take space and which nothing uses. Last, the
     registry's (public.proto, ImagesService.ListOld). A node with neither is
     left out, and what passed, or is only a note, is never shown. Above them,
     one line counts the containers that have a newer image, and one says
     what the last check for a newer Homestead found, a failure included. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import OldImages from "../components/OldImages.svelte";
  import type { ImagesService, ImagesServiceListOldResponse, OldImage, UpdatesService } from "../gen/homestead/v1/public_pb";
  import { problemsOf } from "../lib/doctor";
  import { updateAvailable } from "../lib/imageupdates";
  import { errorText, OLD_IMAGES } from "../lib/outcomes";
  import { nodeHref } from "../lib/route";
  import type { ClusterStore } from "../lib/state.svelte";
  import { UpdatesStore } from "../lib/updates.svelte";
  import type { HeldView } from "../lib/workloads.svelte";

  // view is undefined until the first view arrives.
  let {
    store,
    images,
    updates,
    view,
  }: {
    store: ClusterStore;
    images: Client<typeof ImagesService>;
    updates: Client<typeof UpdatesService>;
    view: HeldView | undefined;
  } = $props();

  // svelte-ignore state_referenced_locally (the page has one client)
  const releases = new UpdatesStore(updates);
  onMount(() => releases.start());

  const imageUpdates = $derived(view?.workloads.filter(updateAvailable).length ?? 0);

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

  // The nodes with something to change. An offline node's last results are
  // stale, so it has none.
  const nodes = $derived(
    store.approved
      .filter((node) => node.connected)
      .map((node) => ({ node, problems: problemsOf(node), old: old?.nodes.find((n) => n.nodeId === node.id) }))
      .filter(({ problems, old }) => problems.length > 0 || old !== undefined),
  );
  const registry = $derived(old !== null && (old.registry.length > 0 || old.registryError !== ""));
  // Nothing to change, once every node has said what it checked.
  const clear = $derived(
    old !== null &&
      !oldError &&
      view !== undefined &&
      imageUpdates === 0 &&
      releases.known &&
      !releases.status?.found &&
      nodes.length === 0 &&
      !registry &&
      store.approved.every((n) => !n.connected || n.checks.length > 0),
  );
</script>

<h1>Doctor</h1>
{#if oldError}<p class="error" role="alert"><bdi>{oldError}</bdi></p>{/if}
{#if releases.error}<p class="error" role="alert"><bdi>{releases.error}</bdi></p>{/if}

{#if clear}<p class="hint">Nothing to change.</p>{/if}
{#if releases.status?.found}<p><a href="#/nodes"><bdi>{releases.status.found}</bdi></a></p>{/if}
{#if imageUpdates > 0}<p><a href="#/images">{imageUpdates} image update{imageUpdates === 1 ? "" : "s"}</a></p>{/if}

{#each nodes as { node, problems, old: here } (node.id)}
  <section class="node" aria-labelledby={`doctor-${node.id}`}>
    <h2 id={`doctor-${node.id}`}><a href={nodeHref(node.id)}><bdi>{node.name}</bdi></a></h2>
    {#if problems.length > 0}
      <ul>
        <!-- Unkeyed: the names come from the node, which the page does not
             trust to keep them apart. -->
        {#each problems as check, i}
          {@const command = TYPED_AT_NODE.find((c) => c === check.fix)}
          <li>
            <span class="mark" role="img" aria-label="failed">✗</span>
            <span class="name"><bdi>{check.name}</bdi></span>
            <span class="found"><bdi>{check.found}</bdi></span>
            {#if check.containers.length > 0}
              <bdi class="affects">Affects: {check.containers.join(", ")}</bdi>
            {/if}
            {#if !command}
              <bdi class="says">{check.fix}</bdi>
            {:else}
              {@const key = `${node.id}/${check.name}/${i}`}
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
          </li>
        {/each}
      </ul>
    {/if}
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
  </section>
{/each}

{#if old !== null && registry}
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

  h2 {
    margin: 0.25rem 0;
    font-size: 1.125rem;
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
    color: var(--bad-text);
    font-weight: 700;
    text-align: center;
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
