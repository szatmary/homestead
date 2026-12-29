<!-- The Storage tab: the network folders that containers' folders use, each a folder
     on a node (public.proto, NetworkFoldersService), which it adds, edits and
     removes, with whether each is read only, the containers that use it,
     and why a node can't, if so: its own node, when the folder there can't
     be used as the network folder needs. A network folder in use can't be removed: its
     Remove button is greyed, and described by the containers that use
     it. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import RemoveNetworkFolderDialog from "../components/RemoveNetworkFolderDialog.svelte";
  import NetworkFolderDialog from "../components/NetworkFolderDialog.svelte";
  import type { NetworkFolder, NetworkFoldersService } from "../gen/homestead/v1/public_pb";
  import { networkFolderNode } from "../lib/networkfolders";
  import type { ClusterStore } from "../lib/state.svelte";
  import type { HeldView } from "../lib/workloads.svelte";

  // view is undefined until the first view arrives. store gives the nodes a
  // network folder's folder may be on.
  let {
    view,
    store,
    networkFolders,
  }: { view: HeldView | undefined; store: ClusterStore; networkFolders: Client<typeof NetworkFoldersService> } = $props();

  const uid = $props.id();

  // The network folder the dialog edits, or "new" while it adds one.
  let editing = $state.raw<NetworkFolder | "new" | null>(null);
  let removing = $state.raw<NetworkFolder | null>(null);
</script>

<div class="head">
  <h1>Storage</h1>
  <button type="button" class="primary" onclick={() => (editing = "new")}>Add a network folder</button>
</div>
<p class="hint">Folders on one node, for containers on any node</p>

{#if view === undefined}
  <p class="hint">Loading…</p>
{:else if view.networkFolders.length === 0}
  <p class="hint">No network folders yet.</p>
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
      {#each view.networkFolders as s, i (s.id)}
        <tr>
          <td><bdi>{s.name}</bdi></td>
          <td><bdi>{networkFolderNode(s)}</bdi></td>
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
            <!-- The network folder's own node's problem is of its folder, which names the node. -->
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
  <NetworkFolderDialog networkFolder={editing === "new" ? null : editing} approved={store.approved} {networkFolders} onclose={() => (editing = null)} />
{/if}
{#if removing !== null}
  <RemoveNetworkFolderDialog networkFolder={removing} {networkFolders} onclose={() => (removing = null)} />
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
