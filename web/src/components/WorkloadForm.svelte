<!-- The editor's Form tab (spec §6.2, §6.8, §5.10): a container's image,
     command, ports and environment variables, with add and remove buttons for
     each port and variable, and a Secret box on each variable, which takes
     its value from a secret: one typed in, never shown once saved, or one the
     cluster has; the secrets it gets as read-only files, each uploaded from
     a file; the devices it uses, each with the nodes that
     have it; where it runs: its copies, the nodes it may run on, each saying
     why it can't, if so, and, for a number of copies, what a copy does when
     its node goes away; its folders: the paths in the container kept on the
     node it runs on, the same on every node of its list, or each a whole
     network folder, which it may only read; whether its logs are kept; and,
     read-only, the settings only in its file. It edits fields in place, and
     calls onedit after every change, and onimage, if given, once an image is
     entered. -->
<script lang="ts">
  import { SvelteMap } from "svelte/reactivity";
  import type { NetworkFolder, WorkloadSetting } from "../gen/homestead/v1/public_pb";
  import { Failover } from "../gen/homestead/v1/records_pb";
  import { ANY_NODE, FIELD } from "../lib/definition";
  import {
    fileSecretOf,
    folderType,
    isNetwork,
    LOCAL,
    NEW_FILE_MODE,
    NEW_VALUE,
    NETWORK,
    secretOf,
    CLUSTER,
    type FormFields,
    type FormSecretFile,
    type FormFolder,
    type FormVariable,
  } from "../lib/draft.svelte";
  import { fileSize, nodePlatform } from "../lib/format";
  import type { HeldNode } from "../lib/state.svelte";
  import { hasDevice, listedUnnamed, clusterCannot, unnamedNode, whyCannotRun, whyNotSynced } from "../lib/workload";

  let {
    fields = $bindable(),
    container,
    secretNames,
    secretNamesError,
    approved,
    removedNodes,
    fileOnly,
    networkFolders,
    disabled,
    onedit,
    onimage,
    imageError,
  }: {
    fields: FormFields;
    // The container's name, which the secret of a New value or a new file
    // takes.
    container: string;
    // The names of the cluster's secrets, which a variable may take its
    // value from; and why they could not be listed, if so.
    secretNames: readonly string[];
    secretNamesError: string | null;
    // The nodes a container may be limited to, by name: a pending node is
    // no member yet.
    approved: readonly HeldNode[];
    // The IDs of the node list that the leader found naming removed nodes.
    removedNodes: readonly string[];
    fileOnly: readonly WorkloadSetting[];
    // The network folders a folder may be kept on, by name.
    networkFolders: readonly NetworkFolder[];
    disabled: boolean;
    onedit: () => void;
    // Called as the image input's value is committed, on a new container,
    // whose folders the image's own become; null on a stored one.
    onimage: (() => void) | null;
    // Why the image's folders could not be read.
    imageError: string | null;
  } = $props();

  const uid = $props.id();

  // The IDs of the node list that name none of the approved nodes, which the
  // user can only take out.
  const unnamed = $derived(listedUnnamed(fields.nodes, approved));

  // The names a container may give in Device=: every name a node network folders, and
  // every one the container uses, which no node may network folder now.
  const deviceNames = $derived(
    [...new Set([...approved.flatMap((n) => n.devices.map((d) => d.share)), ...fields.devices])]
      .filter((name) => name !== "")
      .sort(),
  );

  // The names of the nodes where a device shared under name is plugged in, in
  // node order.
  function havingDevice(name: string): string {
    return approved
      .filter((n) => hasDevice(n, name))
      .map((n) => n.name)
      .join(", ");
  }
  // Their images run as the user in PGID, which the device's group is not.
  const LINUXSERVER = ["lscr.io/linuxserver/", "ghcr.io/linuxserver/", "docker.io/linuxserver/"];
  const needsPgid = $derived(fields.devices.length > 0 && LINUXSERVER.some((p) => fields.image.startsWith(p)));

  function setUsed(name: string, used: boolean): void {
    if (used) fields.devices.push(name);
    else fields.devices = fields.devices.filter((d) => d !== name);
  }

  // Puts the node in the list, at its end, or takes it out.
  function setListed(id: string, listed: boolean): void {
    if (listed) fields.nodes.push(id);
    else fields.nodes = fields.nodes.filter((n) => n !== id);
  }

  function addPort(): void {
    fields.ports.push({ host: "", container: "", protocol: "tcp" });
    onedit();
  }

  function removePort(i: number): void {
    fields.ports.splice(i, 1);
    onedit();
  }

  // The IDs of the network folders the folders name that no network folder has, as a pasted
  // file may: the user can only choose another.
  const unknownNetworkFolders = $derived(
    [...new Set(fields.folders.filter(isNetwork).map((f) => f.keptOn))].filter((id) => !networkFolders.some((s) => s.id === id)),
  );

  // Why no folder can be Cluster as the form stands, in a few words; empty
  // when one can. A folder Cluster already stays so until changed, and the
  // form says why it can't be kept (cannotKeep).
  const notCluster = $derived(whyNotSynced(fields));
  const cannotKeep = $derived(clusterCannot(fields));

  // Whether the network folder whose ID is id is read-only: its Network folders are,
  // whatever their lines say.
  function readOnlyNetworkFolder(id: string): boolean {
    return networkFolders.some((s) => s.id === id && s.readOnly);
  }

  function addFolder(): void {
    fields.folders.push({ path: "", keptOn: LOCAL, readOnly: false });
    onedit();
  }

  // A folder that leaves the network folders, or goes to a read-only one, where the
  // box would add nothing to its line, is writable; one that moves from a
  // writable network folder to another keeps its box.
  function keptElsewhere(folder: FormFolder): void {
    if (!isNetwork(folder) || readOnlyNetworkFolder(folder.keptOn)) {
      folder.readOnly = false;
    }
    onedit();
  }

  // The folder's type chosen: Network keeps it on the first network folder, Local or
  // Cluster take it off the network folders.
  function keepOn(folder: FormFolder, type: string): void {
    if (type === NETWORK) {
      if (!isNetwork(folder)) {
        const first = networkFolders[0];
        if (first === undefined) {
          throw new Error("Network chosen with no network folder to keep the folder on");
        }
        folder.keptOn = first.id;
      }
    } else {
      folder.keptOn = type;
    }
    keptElsewhere(folder);
  }

  function removeFolder(i: number): void {
    fields.folders.splice(i, 1);
    onedit();
  }

  function addVariable(): void {
    fields.environment.push({ key: "", value: "", secret: false, secretName: NEW_VALUE });
    onedit();
  }

  // What a secret's variable or file shows while its secret holds a value.
  const DOTS = "••••••••";

  // The secrets a ticked variable may name: the cluster's, and the one it
  // names, which the cluster may not have, as a pasted file's.
  function secretChoices(v: FormVariable): readonly string[] {
    if (v.secretName === NEW_VALUE || secretNames.includes(v.secretName)) return secretNames;
    return [...secretNames, v.secretName].sort();
  }

  // Ticks or unticks the Secret box of v, which starts at New value. Ticked,
  // a plain value typed becomes the secret's new value; unticked, the row
  // asks for a plain value, and a value typed for a secret is not shown.
  function setSecret(v: FormVariable, secret: boolean): void {
    v.secret = secret;
    v.secretName = NEW_VALUE;
    if (!secret) v.value = "";
  }

  // Another secret was picked: a value typed was the one before's.
  function pickedSecret(v: FormVariable): void {
    v.value = "";
    onedit();
  }

  function removeVariable(i: number): void {
    fields.environment.splice(i, 1);
    onedit();
  }

  // The largest value a container's secret holds (64 KiB).
  const MAX_FILE_BYTES = 64 * 1024;

  // Why the file last chosen on a row was not kept.
  const notKept = new SvelteMap<FormSecretFile, string>();

  function addFile(): void {
    fields.secretFiles.push({ path: "", secretName: NEW_VALUE, mode: NEW_FILE_MODE, upload: null });
    onedit();
  }

  function removeFile(i: number): void {
    fields.secretFiles.splice(i, 1);
    onedit();
  }

  // Keeps the bytes of the file chosen on row f, as they are. The input is
  // emptied, so that choosing the same file again reads it again.
  async function chooseFile(f: FormSecretFile, input: HTMLInputElement): Promise<void> {
    const file = input.files?.[0];
    if (file === undefined) return;
    input.value = "";
    notKept.delete(f);
    if (file.size > MAX_FILE_BYTES) {
      notKept.set(f, "over 64 KiB");
      return;
    }
    let buffer: ArrayBuffer;
    try {
      buffer = await file.arrayBuffer();
    } catch (err) {
      notKept.set(f, `can't read ${file.name}: ${err instanceof Error ? err.message : String(err)}`);
      return;
    }
    f.upload = { name: file.name, bytes: new Uint8Array(buffer) };
    onedit();
  }
</script>

<!-- Every input's input event reaches onedit here, a checkbox's and a radio
     button's too, which a click fires before its change. A select's binding
     takes its value on change, so each select calls onedit then too. A radio
     button or a checkbox is named by its title, device name or node name,
     not by the words beside it. -->
<fieldset class="fields" {disabled} oninput={onedit}>
  <label for="{uid}-image">{FIELD.image}</label>
  <input
    id="{uid}-image"
    class="wide"
    bind:value={fields.image}
    onchange={onimage ?? undefined}
    autocomplete="off"
    spellcheck="false"
  />
  {#if imageError}<p class="error" role="alert"><bdi>{imageError}</bdi></p>{/if}

  <label for="{uid}-command">{FIELD.command}</label>
  <input id="{uid}-command" class="wide" bind:value={fields.command} autocomplete="off" spellcheck="false" />
  <p class="hint">Empty runs the image's own command. Quote as a systemd unit does.</p>

  <fieldset>
    <legend>{FIELD.ports}</legend>
    {#if fields.ports.length > 0}
      <div class="port heads" aria-hidden="true">
        <span>On the node</span><span>In the container</span><span>Protocol</span>
      </div>
    {/if}
    {#each fields.ports as port, i}
      <div class="port">
        <input aria-label="Port {i + 1} on the node" inputmode="numeric" autocomplete="off" bind:value={port.host} />
        <input
          aria-label="Port {i + 1} in the container"
          inputmode="numeric"
          autocomplete="off"
          bind:value={port.container}
        />
        <select aria-label="Port {i + 1} protocol" bind:value={port.protocol} onchange={onedit}>
          <option value="tcp">TCP</option>
          <option value="udp">UDP</option>
        </select>
        <button type="button" aria-label="Remove port {i + 1}" onclick={() => removePort(i)}>Remove</button>
      </div>
    {/each}
    <button type="button" onclick={addPort}>Add a port</button>
  </fieldset>

  <fieldset>
    <legend>{FIELD.environment}</legend>
    <!-- A secret's variable picks its secret, New value or one the cluster
         has, and takes a new value for it in a password field, which shows
         dots while the secret holds a value: typing replaces it. -->
    {#each fields.environment as variable, i}
      <div class="variable">
        <input
          class="key"
          aria-label="Variable {i + 1} name"
          autocomplete="off"
          spellcheck="false"
          bind:value={variable.key}
        />
        <span aria-hidden="true">=</span>
        {#if variable.secret}
          <select
            aria-label="Variable {i + 1} secret's name"
            bind:value={variable.secretName}
            onchange={() => pickedSecret(variable)}
          >
            <option value={NEW_VALUE}>New value</option>
            {#each secretChoices(variable) as name (name)}<option value={name}>{name}</option>{/each}
          </select>
          <input
            type="password"
            aria-label="Variable {i + 1} value"
            autocomplete="new-password"
            placeholder={secretNames.includes(secretOf(variable, container)) ? DOTS : ""}
            bind:value={variable.value}
          />
        {:else}
          <input aria-label="Variable {i + 1} value" autocomplete="off" spellcheck="false" bind:value={variable.value} />
        {/if}
        <label class="tick">
          <input
            type="checkbox"
            aria-label="Variable {i + 1} secret"
            checked={variable.secret}
            onchange={(event) => setSecret(variable, event.currentTarget.checked)}
          />
          Secret
        </label>
        <button type="button" aria-label="Remove variable {i + 1}" onclick={() => removeVariable(i)}>Remove</button>
      </div>
    {/each}
    <button type="button" onclick={addVariable}>Add a variable</button>
    <p class="hint">Tick Secret to hide a value.</p>
    {#if secretNamesError}<p class="error"><bdi>Can't list the secrets: {secretNamesError}</bdi></p>{/if}
  </fieldset>

  <fieldset>
    <legend>{FIELD.secretFiles}</legend>
    {#if fields.secretFiles.length > 0}
      <div class="secret-file heads" aria-hidden="true">
        <span class="file-path">Path</span><span class="file-value">File</span><span class="mode">Mode</span>
      </div>
    {/if}
    <!-- A row's file input fills nothing in by itself: its own input event
         is stopped, and chooseFile calls onedit once it keeps the file. -->
    {#each fields.secretFiles as file, i (file)}
      <div class="secret-file">
        <input
          class="file-path"
          aria-label="File {i + 1} path"
          placeholder="/etc/app/key"
          autocomplete="off"
          spellcheck="false"
          bind:value={file.path}
        />
        <span class="file-value">
          {#if file.upload !== null}
            <bdi>{file.upload.name}, {fileSize(file.upload.bytes.length)}</bdi>
          {:else if (file.secretName !== NEW_VALUE || file.path !== "") && secretNames.includes(fileSecretOf(file, container))}
            {DOTS}
          {/if}
        </span>
        <label class="upload">
          Upload
          <input
            type="file"
            class="visually-hidden"
            aria-label="File {i + 1} upload"
            oninput={(event) => event.stopPropagation()}
            onchange={(event) => void chooseFile(file, event.currentTarget)}
          />
        </label>
        <input class="mode" aria-label="File {i + 1} mode" autocomplete="off" spellcheck="false" bind:value={file.mode} />
        <button type="button" aria-label="Remove file {i + 1}" onclick={() => removeFile(i)}>Remove</button>
        {#if notKept.has(file)}<span class="cannot" role="alert"><bdi>{notKept.get(file)}</bdi></span>{/if}
      </div>
    {/each}
    <button type="button" onclick={addFile}>Add a file</button>
    <p class="hint">Upload a file to set it.</p>
  </fieldset>

  <fieldset>
    <legend>{FIELD.devices}</legend>
    <div class="chips">
      {#each deviceNames as name, i (name)}
        {@const having = havingDevice(name)}
        <label class="choice chip">
          <input
            type="checkbox"
            aria-labelledby="{uid}-device-{i}"
            checked={fields.devices.includes(name)}
            onchange={(event) => setUsed(name, event.currentTarget.checked)}
          />
          <bdi id="{uid}-device-{i}">{name}</bdi>
          {#if having !== ""}<span class="platform"><bdi>{having}</bdi></span>{/if}
        </label>
      {/each}
    </div>
    {#if deviceNames.length === 0}<p class="hint">none: add one on its node's page</p>{/if}
    {#if needsPgid}<p class="hint">linuxserver.io images: set PGID=1023</p>{/if}
  </fieldset>

  <fieldset class="runs-on">
    <legend>{FIELD.runsOn}</legend>

    <label for="{uid}-group">{FIELD.group}</label>
    <input id="{uid}-group" bind:value={fields.group} autocomplete="off" spellcheck="false" />
    <p class="hint">Same node, private network</p>

    <fieldset>
      <legend>{FIELD.copies}</legend>
      <div class="cards">
        <label class="choice card">
          <input
            type="radio"
            name="{uid}-copies"
            value={false}
            aria-labelledby="{uid}-copies-number"
            bind:group={fields.allNodes}
          />
          <span id="{uid}-copies-number" class="title">A number</span>
          <span class="description with-number hint">
            <input
              class="copies"
              type="number"
              min="1"
              step="1"
              aria-label="Number of copies"
              disabled={fields.allNodes}
              bind:value={fields.copies}
            />
            <span>copies, each on a different node</span>
          </span>
        </label>
        <label class="choice card">
          <input
            type="radio"
            name="{uid}-copies"
            value={true}
            aria-labelledby="{uid}-copies-every"
            disabled={fields.group !== "" && !fields.allNodes}
            bind:group={fields.allNodes}
          />
          <span id="{uid}-copies-every" class="title">Every node</span>
          <span class="description hint">One copy on each node it can run on.</span>
        </label>
      </div>
    </fieldset>

    <fieldset>
      <legend>{FIELD.nodes}</legend>
      <div class="chips">
        <!-- A node that can't run the container as the form stands says why,
             and can't be checked; one in the list already stays checked
             until unchecked. -->
        {#each approved as node (node.id)}
          {@const listed = fields.nodes.includes(node.id)}
          {@const why = whyCannotRun(node, fields.devices)}
          <label class="choice chip">
            <input
              type="checkbox"
              aria-labelledby="{uid}-node-{node.id}"
              checked={listed}
              disabled={why !== "" && !listed}
              onchange={(event) => setListed(node.id, event.currentTarget.checked)}
            />
            <bdi id="{uid}-node-{node.id}">{node.name}</bdi>
            <span class="platform">{nodePlatform(node.facts)}</span>
            {#if why !== ""}<span class="cannot"><bdi>{why}</bdi></span>{/if}
          </label>
        {/each}
        {#each unnamed as id (id)}
          <label class="choice chip unnamed">
            <input type="checkbox" checked onchange={() => setListed(id, false)} />
            {unnamedNode(id, removedNodes)}
          </label>
        {/each}
      </div>
      <p class="hint">With none checked, it may run on {ANY_NODE}.</p>
    </fieldset>

    {#if !fields.allNodes}
      <fieldset>
        <legend>{FIELD.failover}</legend>
        <div class="cards">
          <label class="choice card">
            <input
              type="radio"
              name="{uid}-failover"
              value={Failover.MOVE}
              aria-labelledby="{uid}-failover-move"
              bind:group={fields.failover}
            />
            <span id="{uid}-failover-move" class="title">Move to another node</span>
            <span class="description hint">After 5 minutes away, its copy starts on another node.</span>
          </label>
          <label class="choice card">
            <input
              type="radio"
              name="{uid}-failover"
              value={Failover.STAY}
              aria-labelledby="{uid}-failover-stay"
              bind:group={fields.failover}
            />
            <span id="{uid}-failover-stay" class="title">Wait for it</span>
            <span class="description hint">
              Its copy waits for the node to come back. The container's page offers to move it.
            </span>
          </label>
        </div>
      </fieldset>
    {/if}
  </fieldset>

  <fieldset class="section">
    <legend>{FIELD.folders}</legend>
    {#each fields.folders as folder, i}
      {@const onReadOnlyNetworkFolder = readOnlyNetworkFolder(folder.keptOn)}
      <div class="path">
        <input
          aria-label="Folder {i + 1} in the container"
          class="wide"
          placeholder="/config"
          autocomplete="off"
          spellcheck="false"
          bind:value={folder.path}
        />
        <select
          aria-label="Folder {i + 1} kept on"
          value={folderType(folder)}
          onchange={(event) => keepOn(folder, event.currentTarget.value)}
        >
          <option value={LOCAL}>Local</option>
          <option value={NETWORK} disabled={networkFolders.length === 0 && !isNetwork(folder)}>Network</option>
          <option value={CLUSTER} disabled={notCluster !== "" && folder.keptOn !== CLUSTER}>Cluster</option>
        </select>
        {#if isNetwork(folder)}
          <select aria-label="Folder {i + 1} network folder" bind:value={folder.keptOn} onchange={() => keptElsewhere(folder)}>
            {#each networkFolders as s (s.id)}<option value={s.id}>{s.name}</option>{/each}
            {#each unknownNetworkFolders as id (id)}<option value={id} disabled>Unknown network folder</option>{/each}
          </select>
          <label class="tick">
            <input
              type="checkbox"
              aria-label="Folder {i + 1} read-only"
              checked={folder.readOnly || onReadOnlyNetworkFolder}
              disabled={onReadOnlyNetworkFolder}
              onchange={(event) => (folder.readOnly = event.currentTarget.checked)}
            />
            Read-only
          </label>
        {/if}
        <button type="button" aria-label="Remove folder {i + 1}" onclick={() => removeFolder(i)}>Remove</button>
      </div>
    {/each}
    <button type="button" onclick={addFolder}>Add a folder</button>
    <p class="hint">Local: each node has its own</p>
    <p class="hint">Network: one folder, on a node you pick</p>
    <p class="hint">Cluster: one folder, kept by the cluster</p>
    {#if cannotKeep !== ""}
      <p class="cannot">{cannotKeep}</p>
    {:else if notCluster !== "" && fields.folders.length > 0}
      <p class="hint">{notCluster}</p>
    {/if}
    {#if networkFolders.length === 0 && fields.folders.length > 0}
      <p class="hint"><a href="#/storage">Add a network folder in Storage</a></p>
    {/if}
  </fieldset>

  <fieldset class="section">
    <legend>{FIELD.logs}</legend>
    <label class="tick">
      <input type="checkbox" bind:checked={fields.keepLogs} />
      Keep logs
    </label>
    <p class="hint">100 MiB, on store nodes</p>
  </fieldset>
</fieldset>

{#if fileOnly.length > 0}
  <h3 id="{uid}-file-only">Settings only in the file</h3>
  <ul class="file-only" aria-labelledby="{uid}-file-only">
    {#each fileOnly as s (s.line)}
      <li><code><bdi>[{s.section}] {s.key}={s.value}</bdi></code></li>
    {/each}
  </ul>
  <p class="hint">Edit them on the File tab.</p>
{/if}

<style>
  fieldset {
    margin: 0;
    padding: 0;
    border: none;
    min-width: 0;
  }

  /* A legend sits in its fieldset's border, which ignores the legend's
     margins: the space above it is the fieldset's. */
  fieldset fieldset {
    margin-top: 0.75rem;
  }

  legend {
    margin-bottom: 0.25rem;
    padding: 0;
    font-weight: 600;
  }

  /* An image or a command is often longer than a name. */
  .wide {
    max-width: 40rem;
  }

  /* A section of the form, set off from the fields above. */
  .runs-on,
  .section {
    max-width: 40rem;
    margin-top: 1.5rem;
    padding-top: 0;
    border-top: 1px solid var(--border);
  }

  .runs-on > legend,
  .section > legend {
    margin-bottom: 0;
    font-size: 1.0625rem;
  }

  /* A choice: a card or a chip, with a native radio button or checkbox. */
  .choice {
    display: flex;
    margin: 0;
    background: var(--surface);
    border: 1px solid var(--border);
    font-weight: normal;
    cursor: pointer;
  }

  .fields:not(:disabled) .choice:hover:not(:has(input:checked)) {
    border-color: var(--muted);
  }

  .choice:has(input:checked) {
    border-color: var(--accent);
    box-shadow: inset 0 0 0 1px var(--accent);
    background: color-mix(in srgb, var(--accent) 8%, var(--surface));
  }

  .fields:disabled .choice,
  .choice:has(input:disabled) {
    opacity: 0.6;
    cursor: default;
  }

  .choice input[type="radio"],
  .choice input[type="checkbox"] {
    margin: 0;
  }

  /* On a card the radio button sits on the title's line. */
  .card input[type="radio"] {
    margin-top: 0.2rem;
  }

  .cards {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(14rem, 1fr));
    gap: 0.75rem;
  }

  .card {
    display: grid;
    grid-template-columns: auto 1fr;
    align-items: start;
    align-content: start;
    gap: 0.25rem 0.5rem;
    padding: 0.75rem 0.9rem;
    border-radius: var(--radius);
  }

  .title {
    font-weight: 600;
  }

  .description {
    grid-column: 2;
    margin: 0;
  }

  /* The number input and its words stay side by side, the words wrapping
     to the input's right. */
  .with-number {
    display: flex;
    align-items: baseline;
    gap: 0.4rem;
  }

  .copies {
    flex: none;
    width: 5rem;
  }

  .chips {
    display: flex;
    flex-wrap: wrap;
    gap: 0.5rem;
  }

  .chip {
    align-items: center;
    gap: 0.4rem;
    padding: 0.3rem 0.75rem;
    border-radius: 999px;
  }

  .platform {
    color: var(--muted);
    font-family: var(--mono);
    font-size: 0.8125rem;
  }

  /* Why a node can't run the container. */
  .cannot {
    color: var(--warn-text);
    font-size: 0.8125rem;
  }

  /* An ID that names no approved node, which can only be taken out. */
  .chip.unnamed,
  .chip.unnamed:hover:not(:has(input:checked)),
  .chip.unnamed:has(input:checked) {
    border-color: var(--warn);
    color: var(--warn-text);
  }

  .chip.unnamed:has(input:checked) {
    box-shadow: inset 0 0 0 1px var(--warn);
  }

  .port,
  .variable {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    margin-bottom: 0.5rem;
  }

  .path {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    margin-bottom: 0.5rem;
  }

  .secret-file {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.5rem;
    margin-bottom: 0.5rem;
  }

  .secret-file .file-path {
    flex: none;
    width: 18rem;
  }

  .file-value {
    width: 12rem;
    overflow-wrap: anywhere;
  }

  .secret-file .mode {
    flex: none;
    width: 5rem;
  }

  /* The headings stand over the columns: Upload has none of its own. */
  .secret-file.heads span.mode {
    margin-left: 6rem;
  }

  /* The file input's button, drawn as the others are. */
  .upload {
    margin: 0;
    padding: 0.4rem 0.9rem;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    background: var(--surface);
    font-weight: normal;
    cursor: pointer;
  }

  .upload:focus-within {
    outline: 2px solid var(--accent);
    outline-offset: 2px;
  }

  .fields:not(:disabled) .upload:hover {
    background: var(--hover);
  }

  .fields:disabled .upload {
    opacity: 0.6;
    cursor: default;
  }

  /* A box ticked in a row, with its word: a folder's Read-only, a
     variable's Secret. */
  .tick {
    display: flex;
    align-items: center;
    gap: 0.3rem;
    margin: 0;
    font-weight: normal;
    white-space: nowrap;
  }

  .port input,
  .port span {
    width: 8rem;
  }

  .port select {
    width: 6rem;
  }

  .heads {
    margin-bottom: 0.25rem;
    color: var(--muted);
    font-size: 0.875rem;
  }

  .heads span:last-child {
    width: auto;
  }

  .variable .key {
    flex: none;
    width: 12rem;
  }

  h3 {
    margin: 1rem 0 0.25rem;
    font-size: 0.875rem;
    color: var(--muted);
  }

  .file-only {
    margin: 0;
    padding: 0;
    list-style: none;
  }
</style>
