<!-- The new container's page (spec §6.8): the container editor, for a
     container not stored yet. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import WorkloadEditor from "../components/WorkloadEditor.svelte";
  import type { SecretsService, WorkloadsService } from "../gen/homestead/v1/public_pb";
  import type { ClusterStore } from "../lib/state.svelte";
  import type { HeldView } from "../lib/workloads.svelte";

  // store gives the nodes a container may be limited to, and view the network folders
  // its folders may be kept on: the editor waits for the first view.
  let {
    view,
    workloads,
    secrets,
    store,
  }: {
    view: HeldView | undefined;
    workloads: Client<typeof WorkloadsService>;
    secrets: Client<typeof SecretsService>;
    store: ClusterStore;
  } = $props();
</script>

<p class="back"><a href="#/containers">← All containers</a></p>
<h1>New container</h1>
{#if view === undefined}
  <p class="hint">Loading…</p>
{:else}
  <WorkloadEditor {workloads} {secrets} approved={store.approved} networkFolders={view.networkFolders} workload={null} />
{/if}

<style>
  .back {
    margin: 0 0 0.5rem;
  }

  h1 {
    margin: 0 0 0.5rem;
  }
</style>
