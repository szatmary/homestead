<!-- What a container's definition sets, each setting on a row, and none for
     one it leaves alone (spec §6.8): its command, ports, environment
     variables, secret files, devices and folders, where it runs, its group,
     whether its logs are kept, and the settings that only its file has. Each
     variable and file that takes its value from a secret names it, says if
     it has no value yet, and offers to set one. -->
<script lang="ts">
  import type { NetworkFolder } from "../gen/homestead/v1/public_pb";
  import { copiesText, FIELD, nodeGoesAwayText, portText } from "../lib/definition";
  import { networkFolderNode } from "../lib/networkfolders";
  import type { HeldNode } from "../lib/state.svelte";
  import { unnamedNode } from "../lib/workload";
  import type { HeldWorkload } from "../lib/workloads.svelte";

  let {
    workload,
    approved,
    networkFolders,
    secretNames,
    secretNamesError,
    onset,
  }: {
    workload: HeldWorkload;
    // The approved nodes, which name those of the container's node list.
    approved: readonly HeldNode[];
    networkFolders: readonly NetworkFolder[];
    // The names of the cluster's secrets, each of which has a value;
    // undefined while the page doesn't have them.
    secretNames: readonly string[] | undefined;
    // Why they could not be listed, if so.
    secretNamesError: string | null;
    // The user asks to set the secret's value.
    onset: (secret: string) => void;
  } = $props();

  const uid = $props.id();
  const fields = $derived(workload.fields);
  const goesAway = $derived(nodeGoesAwayText(fields));
  const onlyOn = $derived(
    fields.nodes
      .map((id) => approved.find((n) => n.id === id)?.name ?? unnamedNode(id, workload.removedNodes))
      .join(", "),
  );
</script>

{#snippet secretValue(secret: string)}
  <span class="muted">secret</span> <code><bdi>{secret}</bdi></code>
  {#if secretNames !== undefined && !secretNames.includes(secret)}<span class="warn">no value yet</span>{/if}
  <button type="button" aria-label="Set… {secret}" onclick={() => onset(secret)}>Set…</button>
{/snippet}

<section class="page-section" aria-labelledby="{uid}-title">
  <h2 id="{uid}-title">Settings</h2>
  <!-- The lists are unkeyed: a file may set a variable twice, or publish a
       port twice. -->
  <dl>
    {#if fields.command !== ""}
      <dt>{FIELD.command}</dt>
      <dd><code><bdi>{fields.command}</bdi></code></dd>
    {/if}
    {#if fields.ports.length > 0}
      <dt>{FIELD.ports}</dt>
      {#each fields.ports as port}<dd>{portText(port)}</dd>{/each}
    {/if}
    {#if fields.environment.length > 0}
      <dt>{FIELD.environment}</dt>
      {#each fields.environment as variable}
        <dd>
          {#if variable.secret !== ""}
            <code><bdi>{variable.key}</bdi> =</code> {@render secretValue(variable.secret)}
          {:else}
            <code><bdi>{variable.key}</bdi> = <bdi>{variable.value}</bdi></code>
          {/if}
        </dd>
      {/each}
    {/if}
    {#if fields.secretFiles.length > 0}
      <dt>{FIELD.secretFiles}</dt>
      {#each fields.secretFiles as file}
        <dd><code><bdi>{file.path}</bdi></code> {@render secretValue(file.secret)}</dd>
      {/each}
    {/if}
    {#if fields.devices.length > 0}
      <dt>{FIELD.devices}</dt>
      {#each fields.devices as device}<dd><bdi>{device}</bdi></dd>{/each}
    {/if}
    {#if fields.local.length + fields.network.length + fields.cluster.length > 0}
      <dt>{FIELD.folders}</dt>
      {#each fields.local as path}<dd><code><bdi>{path}</bdi></code> Local</dd>{/each}
      {#each fields.network as use}
        {@const folder = networkFolders.find((f) => f.id === use.networkFolderId)}
        <dd>
          <code><bdi>{use.path}</bdi></code>
          {#if folder === undefined}
            Network: <span class="warn">unknown network folder <bdi>{use.networkFolderId}</bdi></span>
          {:else}
            Network: <bdi>{folder.name}</bdi> (<bdi>{networkFolderNode(folder)}:{folder.path}</bdi>)
          {/if}
          {#if use.readOnly || folder?.readOnly}<span class="muted">read only</span>{/if}
        </dd>
      {/each}
      {#each fields.cluster as path}<dd><code><bdi>{path}</bdi></code> Cluster</dd>{/each}
    {/if}
    <dt>{FIELD.runsOn}</dt>
    <dd>{copiesText(fields)}</dd>
    {#if onlyOn !== ""}<dd>only on <bdi>{onlyOn}</bdi></dd>{/if}
    {#if goesAway !== ""}<dd>{goesAway}</dd>{/if}
    {#if fields.group !== ""}
      <dt>{FIELD.group}</dt>
      <dd><bdi>{fields.group}</bdi></dd>
    {/if}
    {#if fields.keepLogs}
      <dt>{FIELD.logs}</dt>
      <dd>kept</dd>
    {/if}
    {#if workload.fileOnly.length > 0}
      <dt>{FIELD.other}</dt>
      {#each workload.fileOnly as setting}
        <dd><code><bdi>{setting.key}</bdi> = <bdi>{setting.value}</bdi></code></dd>
      {/each}
    {/if}
  </dl>
  {#if secretNamesError !== null}
    <p class="error" role="alert"><bdi>Can't list the secrets: {secretNamesError}</bdi></p>
  {/if}
</section>

<style>
  dl {
    display: grid;
    grid-template-columns: max-content minmax(0, 1fr);
    gap: 0.25rem 1.5rem;
    margin: 0;
  }

  dt {
    grid-column: 1;
    color: var(--muted);
  }

  dd {
    grid-column: 2;
    margin: 0;
    overflow-wrap: anywhere;
  }

  /* The space before each setting but the first. */
  dt:not(:first-child),
  dt:not(:first-child) + dd {
    margin-top: 0.5rem;
  }

  /* A value's own spaces and lines show. */
  code bdi {
    white-space: pre-wrap;
  }

  button {
    margin-left: 0.25rem;
    padding: 0 0.5rem;
    font-size: 0.875rem;
  }

  .muted {
    color: var(--muted);
  }

  .warn {
    color: var(--warn-text);
  }
</style>
