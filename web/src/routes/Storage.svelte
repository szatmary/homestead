<!-- The Storage tab: the shares that containers' folders use, each a folder
     on a node (public.proto, SharesService), which it adds, edits and
     removes, with whether each is read only, the containers that use it,
     and why a node can't, if so: its own node, when the folder there can't
     be used as the share needs. A share in use can't be removed: its
     Remove button is greyed, and described by the containers that use
     it. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import RemoveShareDialog from "../components/RemoveShareDialog.svelte";
  import ShareDialog from "../components/ShareDialog.svelte";
  import type { Share, SharesService } from "../gen/homestead/v1/public_pb";
  import { shareNode } from "../lib/shares";
  import type { ClusterStore } from "../lib/state.svelte";
  import type { HeldView } from "../lib/workloads.svelte";

  // view is undefined until the first view arrives. store gives the nodes a
  // share's folder may be on.
  let {
    view,
    store,
    shares,
  }: { view: HeldView | undefined; store: ClusterStore; shares: Client<typeof SharesService> } = $props();

  const uid = $props.id();

  // The share the dialog edits, or "new" while it adds one.
  let editing = $state.raw<Share | "new" | null>(null);
  let removing = $state.raw<Share | null>(null);
</script>

<div class="head">
  <h1>Storage</h1>
  <button type="button" class="primary" onclick={() => (editing = "new")}>Add a share</button>
</div>
<p class="hint">Folders on one node, for containers on any node</p>

{#if view === undefined}
  <p class="hint">Loading…</p>
{:else if view.shares.length === 0}
  <p class="hint">No shares yet.</p>
{:else}
  <table>
    <thead>
      <tr>
        <th scope="col">Name</th>
        <th scope="col">Node</th>
        <th scope="col">Folder</th>
        <th scope="col" id="{uid}-used-by">Used by</th>
        <th scope="col"><span class="visually-hidden">Actions</span></th>
      </tr>
    </thead>
    <tbody>
      {#each view.shares as s, i (s.id)}
        <tr>
          <td><bdi>{s.name}</bdi></td>
          <td><bdi>{shareNode(s)}</bdi></td>
          <td><bdi>{s.path}</bdi>{#if s.readOnly}<span class="hint read-only">read only</span>{/if}</td>
          <td id="{uid}-users-{i}"><bdi>{s.usedBy.join(", ")}</bdi></td>
          <td class="row-actions">
            <button type="button" aria-label="Edit {s.name}" onclick={() => (editing = s)}>Edit</button>
            <button
              type="button"
              class="danger"
              aria-label="Remove {s.name}"
              aria-describedby={s.usedBy.length > 0 ? `${uid}-used-by ${uid}-users-${i}` : undefined}
              disabled={s.usedBy.length > 0}
              onclick={() => (removing = s)}
            >
              Remove
            </button>
          </td>
        </tr>
        {#each s.problems as p (p.nodeId)}
          <tr>
            <!-- The share's own node's problem is of its folder, which names the node. -->
            <td colspan="5" class="error"
              >{#if p.nodeId !== s.nodeId}<bdi>{p.nodeName}</bdi>{": "}{/if}<bdi>{p.problem}</bdi></td
            >
          </tr>
        {/each}
      {/each}
    </tbody>
  </table>
{/if}

{#if editing !== null}
  <ShareDialog share={editing === "new" ? null : editing} approved={store.approved} {shares} onclose={() => (editing = null)} />
{/if}
{#if removing !== null}
  <RemoveShareDialog share={removing} {shares} onclose={() => (removing = null)} />
{/if}

<style>
  .head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 1rem;
  }

  table {
    width: 100%;
    border-collapse: collapse;
  }

  th,
  td {
    padding: 0.4rem 0.5rem;
    text-align: left;
    border-bottom: 1px solid var(--border);
    overflow-wrap: anywhere;
  }

  th {
    color: var(--muted);
    font-weight: 600;
  }

  .row-actions {
    text-align: right;
    white-space: nowrap;
  }

  .read-only {
    margin-inline-start: 0.5rem;
  }
</style>
