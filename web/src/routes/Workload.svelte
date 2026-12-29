<!-- One container's page (spec §6.8, §5.10): its image, the one an update had
     it run, whether there is a newer one, with Update and Go back; the image's
     platforms, and how many of its copies run, with why no more are placed
     while fewer are than it wants, and where a copy goes if its node goes down;
     Stop, Start and Restart; a row for each node it is assigned, with its state, how long it has been
     up, its restarts, links to open it, and Move for a copy that waits for
     its node; below the rows, that the image's platforms are being read, or
     why they could not be, if so; each Cluster folder, with how each store
     node's copy of it stands; its logs, once Logs is pressed; and its
     definition, only shown: its settings, where a secret's value can be set,
     and its file. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import ImageName from "../components/ImageName.svelte";
  import LogView from "../components/LogView.svelte";
  import MoveCopyDialog from "../components/MoveCopyDialog.svelte";
  import NoContainer from "../components/NoContainer.svelte";
  import RunButtons from "../components/RunButtons.svelte";
  import RemoveWorkloadDialog from "../components/RemoveWorkloadDialog.svelte";
  import SetSecretDialog from "../components/SetSecretDialog.svelte";
  import UpdateImageDialog from "../components/UpdateImageDialog.svelte";
  import WorkloadFile from "../components/WorkloadFile.svelte";
  import WorkloadSettings from "../components/WorkloadSettings.svelte";
  import {
    ClusterCopyState,
    type SecretsService,
    type WorkloadOnNode,
    type WorkloadsService,
  } from "../gen/homestead/v1/public_pb";
  import { WorkloadState } from "../gen/homestead/v1/records_pb";
  import { secretsOf, secretUsers, startedWith } from "../lib/definition";
  import { dateTime, platformText, shortDigest, secondsUntil, clusterCopyStateName, upFor, workloadStateName } from "../lib/format";
  import { downloading, updateAvailable, updateLines } from "../lib/imageupdates";
  import { errorText } from "../lib/outcomes";
  import type { ClusterStore } from "../lib/state.svelte";
  import WebLinks from "../components/WebLinks.svelte";
  import { ifNodeGoesDown, runningWords, clusterFolders, waitsForItsNode, whyShort } from "../lib/workload";
  import type { HeldView, HeldWorkload } from "../lib/workloads.svelte";

  // view is undefined until the first view arrives. store names the nodes of
  // the container's node list.
  let {
    view,
    workloads,
    secrets,
    store,
    name,
  }: {
    view: HeldView | undefined;
    workloads: Client<typeof WorkloadsService>;
    secrets: Client<typeof SecretsService>;
    store: ClusterStore;
    name: string;
  } = $props();

  const workload = $derived(view?.workloads.find((w) => w.name === name));
  // Where a copy goes if its node goes down; empty when the page says nothing
  // of it.
  const goesDown = $derived(workload === undefined ? "" : ifNodeGoesDown(workload));
  const folders = $derived(workload === undefined ? [] : clusterFolders(workload));

  // The clock that "Up for" and "trying again" count against.
  let now = $state.raw(new Date());
  onMount(() => {
    const tick = setInterval(() => (now = new Date()), 1000);
    return () => clearInterval(tick);
  });

  let showLogs = $state(false);
  // The container as it was when the user opened the dialog, which the
  // dialog keeps until it closes, even once Watch shows the container gone.
  let removing = $state.raw<HeldWorkload | null>(null);
  // The row of the copy to move, as it was when the user opened the dialog.
  let moving = $state.raw<WorkloadOnNode | null>(null);
  // The change of image to confirm, with the container as it was when the user
  // opened the dialog.
  let changing = $state.raw<{ to: "newest" | "previous"; workload: HeldWorkload } | null>(null);
  // The secret whose value the user is setting.
  let setting = $state<string | null>(null);

  // The names of the cluster's secrets (SecretsService.ListNames), each of
  // which has a value; undefined until they are listed, and once a listing
  // fails, with why.
  let secretNames = $state.raw<readonly string[] | undefined>(undefined);
  let secretNamesError = $state<string | null>(null);
  // The listings asked for: only the last one's answer counts.
  let listings = 0;
  async function listSecrets(): Promise<void> {
    const listing = ++listings;
    let names: readonly string[] | undefined;
    let error: string | null = null;
    try {
      names = (await secrets.listNames({})).names;
    } catch (err) {
      error = errorText(err);
    }
    if (listing !== listings) return;
    secretNames = names;
    secretNamesError = error;
  }

  // A container that uses secrets has them listed, and again as its
  // definition or a copy's state changes: a value set elsewhere starts a copy
  // that waited for it. Empty for one that uses none.
  const listedFor = $derived(
    workload === undefined || secretsOf(workload.fields).length === 0
      ? ""
      : JSON.stringify([workload.version, workload.nodes.map((on) => [on.nodeId, on.state])]),
  );
  $effect(() => {
    if (listedFor !== "") void listSecrets();
  });
</script>

<p class="back"><a href="#/containers">← All containers</a></p>

{#if view === undefined || workload === undefined}
  <NoContainer loading={view === undefined} {name} />
{:else}
  {@const fields = workload.fields}
  <div class="head">
    <div>
      <h1><bdi>{workload.name}</bdi></h1>
      <p class="image">
        <ImageName image={fields.image} />
        {#if workload.runningImage}
          <span class="runs">runs <code title={workload.runningImage}>{shortDigest(workload.runningImage)}</code></span>
        {/if}
      </p>
      <div id="image-update" aria-live="polite">
        {#each updateLines(workload) as line}
          <p class:why={line.warn}><bdi>{line.text}</bdi></p>
        {/each}
      </div>
      {#if workload.platformsRead}
        <p class="image platforms">
          Platforms
          <!-- Unkeyed: an image may list one platform twice. -->
          {#each workload.platforms as p}
            <span class="tag">{platformText(p)}</span>
          {/each}
        </p>
      {/if}
      <p>
        {runningWords(workload)}{#each whyShort(workload) as why, i (why.reason)}<span class="why"
            >{i === 0 ? " · " : "; "}{why.reason} (<bdi>{why.nodes.join(", ")}</bdi>)</span
          >{/each}
      </p>
      {#if goesDown !== ""}<p class="hint">{goesDown}</p>{/if}
    </div>
    <div class="buttons">
      {#if updateAvailable(workload)}{@render changeImage("Update", "newest", workload)}{/if}
      {#if workload.canGoBack}{@render changeImage("Go back", "previous", workload)}{/if}
      <RunButtons {name} stopped={workload.stopped} {workloads} />
      <button type="button" aria-expanded={showLogs} onclick={() => (showLogs = !showLogs)}>Logs</button>
      <button type="button" class="danger" onclick={() => (removing = workload)}>Remove…</button>
    </div>
  </div>

  <table>
    <thead>
      <tr><th>Node</th><th>State</th><th>Up for</th><th>Restarts</th><th>Open</th></tr>
    </thead>
    <tbody>
      {#each workload.nodes as on (on.nodeId)}
        <tr>
          <td class="node"><bdi>{on.nodeName}</bdi></td>
          <td>
            {#if on.state === WorkloadState.BLOCKED}
              <a href="#/doctor">{workloadStateName(on.state)}</a>
            {:else}
              {workloadStateName(on.state)}
            {/if}
            {#if on.detail}<span class="detail"><bdi>{on.detail}</bdi></span>{/if}
            {#if on.state === WorkloadState.FAILED && on.nextStart}
              <span class="detail">trying again in {secondsUntil(on.nextStart, now)} s</span>
            {/if}
            {#if waitsForItsNode(fields, on)}
              <button type="button" class="move" onclick={() => (moving = on)}>Move to another node…</button>
            {/if}
          </td>
          <td>{#if on.state === WorkloadState.RUNNING && on.runningSince}{upFor(on.runningSince, now)}{/if}</td>
          <td>{#if on.state !== WorkloadState.OFFLINE && on.state !== WorkloadState.NO_REPORT}{on.restarts}{/if}</td>
          <td>
            <WebLinks links={on.links} />
          </td>
        </tr>
      {/each}
    </tbody>
  </table>

  {#if workload.platformsError}
    <p class="error"><bdi>{workload.platformsError}</bdi></p>
    <p class="hint">
      {#if workload.platformsRead}
        Placed by the image's platforms as read {dateTime(workload.platformsRead)}.
      {:else}
        The image's platforms have never been read, so it runs on no node until a read works.
      {/if}
    </p>
  {:else if workload.platformsRead === undefined}
    <p class="hint">reading the image's platforms</p>
  {/if}

  {#if folders.length > 0}
    <section class="cluster-folders" aria-labelledby="cluster-folders-title">
      <h2 id="cluster-folders-title">Cluster folders</h2>
      <div class="folders">
        {#each folders as s (s.folder)}
          <code><bdi>{s.folder}</bdi></code>
          <ul aria-label="{s.folder} on each node">
            {#each s.copies as c (c.nodeId)}
              <li class:warn={c.state !== ClusterCopyState.IN_SYNC}><bdi>{c.nodeName}</bdi> {clusterCopyStateName(c.state)}</li>
            {/each}
          </ul>
        {/each}
      </div>
    </section>
  {/if}

  {#if showLogs}<LogView {name} nodes={workload.nodes} {workloads} onclose={() => (showLogs = false)} />{/if}

  <WorkloadSettings
    {workload}
    approved={store.approved}
    networkFolders={view.networkFolders}
    {secretNames}
    {secretNamesError}
    onset={(secret) => (setting = secret)}
  />
  <WorkloadFile {workload} />
{/if}

{#snippet changeImage(label: string, to: "newest" | "previous", workload: HeldWorkload)}
  <button
    type="button"
    disabled={downloading(workload)}
    aria-describedby="image-update"
    onclick={() => (changing = { to, workload })}>{label}</button
  >
{/snippet}

{#if changing !== null && view !== undefined}
  <UpdateImageDialog {...changing} {view} {workloads} onclose={() => (changing = null)} />
{/if}

{#if moving}
  <MoveCopyDialog {name} on={moving} {workloads} onclose={() => (moving = null)} />
{/if}

{#if removing}
  <RemoveWorkloadDialog
    workload={removing}
    {workloads}
    onclose={() => (removing = null)}
    onremoved={() => (location.hash = "#/containers")}
  />
{/if}

{#if setting !== null && view !== undefined}
  {@const users = secretUsers(view.workloads, setting)}
  <SetSecretDialog
    secret={setting}
    noValue={secretNames !== undefined && !secretNames.includes(setting)}
    {users}
    starting={startedWith(view.workloads, users)}
    {secrets}
    onclose={() => (setting = null)}
    onset={() => void listSecrets()}
  />
{/if}

<style>
  .back {
    margin: 0 0 0.5rem;
  }

  .head {
    display: flex;
    flex-wrap: wrap;
    justify-content: space-between;
    gap: 1rem;
  }

  h1 {
    margin: 0;
  }

  .head p {
    margin: 0.125rem 0;
  }

  .image {
    color: var(--muted);
  }

  .runs {
    white-space: nowrap;
  }

  .buttons {
    display: flex;
    flex-wrap: wrap;
    align-content: flex-start;
    justify-content: flex-end;
    gap: 0.5rem;
  }

  table {
    width: 100%;
    margin-top: 1rem;
    border-collapse: collapse;
    background: var(--surface);
    border: 1px solid var(--border);
  }

  th,
  td {
    padding: 0.5rem 0.75rem;
    text-align: left;
    vertical-align: top;
    border-top: 1px solid var(--border);
  }

  th {
    border-top: none;
    font-size: 0.875rem;
    color: var(--muted);
  }

  td {
    font-variant-numeric: tabular-nums;
  }

  .why {
    color: var(--warn-text);
  }

  .detail {
    display: block;
    white-space: pre-line;
    color: var(--warn-text);
    font-size: 0.875rem;
  }

  .move {
    margin-top: 0.25rem;
    font-size: 0.875rem;
  }

  .platforms {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 0.25rem;
  }

  .tag {
    padding: 0 0.4rem;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    color: var(--muted);
    font-family: var(--mono);
    font-size: 0.8125rem;
  }

  .node {
    white-space: nowrap;
  }

  .cluster-folders {
    margin-top: 1rem;
  }

  .cluster-folders h2 {
    margin: 0 0 0.25rem;
    font-size: 1rem;
  }

  .folders {
    display: grid;
    grid-template-columns: max-content 1fr;
    align-items: baseline;
    gap: 0.5rem 1rem;
  }

  .folders code {
    font-family: var(--mono);
  }

  .folders ul {
    display: flex;
    flex-wrap: wrap;
    gap: 0.25rem 1rem;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .warn {
    color: var(--warn-text);
  }
</style>
