<!-- The Storage tab: the network folders that containers' folders use, each a folder
     on a node (public.proto, NetworkFoldersService), with whether each is
     read only, the containers that use it, and why a node can't, if so: its
     own node, when the folder there can't be used as the network folder
     needs. -->
<script lang="ts">
  import { networkFolderNode } from "../lib/networkfolders";
  import { workloadHref } from "../lib/route";
  import type { HeldView } from "../lib/workloads.svelte";

  // view is undefined until the first view arrives.
  let { view }: { view: HeldView | undefined } = $props();
</script>

<h1>Storage</h1>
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
        <th scope="col">Used by</th>
      </tr>
    </thead>
    <tbody>
      {#each view.networkFolders as s (s.id)}
        <tr>
          <td><bdi>{s.name}</bdi></td>
          <td><bdi>{networkFolderNode(s)}</bdi></td>
          <td><bdi>{s.path}</bdi>{#if s.readOnly}<span class="hint read-only">read only</span>{/if}</td>
          <td>
            {#each s.usedBy as container, i (container)}{#if i > 0}{", "}{/if}<a href={workloadHref(container)}><bdi>{container}</bdi></a>{/each}
          </td>
        </tr>
        {#each s.problems as p (p.nodeId)}
          <tr>
            <!-- The network folder's own node's problem is of its folder, which names the node. -->
            <td colspan="4" class="error"
              >{#if p.nodeId !== s.nodeId}<bdi>{p.nodeName}</bdi>{": "}{/if}<bdi>{p.problem}</bdi></td
            >
          </tr>
        {/each}
      {/each}
    </tbody>
  </table>
{/if}

<style>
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

  .read-only {
    margin-inline-start: 0.5rem;
  }
</style>
