<!-- The editor's Form tab (spec §6.2, §6.8, §5.10): a container's image,
     command, ports and environment variables, with add and remove buttons for
     each port and variable; where it runs: its copies, the nodes it may run
     on, and, for a number of copies, what a copy does when its node goes
     away; and, read-only, the settings only in its file. It edits fields in
     place, and calls onedit after every change. -->
<script lang="ts">
  import type { WorkloadSetting } from "../gen/homestead/v1/public_pb";
  import { ANY_NODE, EVERY_NODE, FIELD } from "../lib/definition";
  import type { FormFields } from "../lib/draft.svelte";
  import { failoverChoices, failoverName } from "../lib/format";
  import type { HeldNode } from "../lib/state.svelte";
  import { listedUnnamed, unnamedNode } from "../lib/workload";

  let {
    fields = $bindable(),
    approved,
    removedNodes,
    fileOnly,
    disabled,
    onedit,
  }: {
    fields: FormFields;
    // The nodes a container may be limited to, by name: a pending node is
    // no member yet.
    approved: readonly HeldNode[];
    // The IDs of the node list that the leader found naming removed nodes.
    removedNodes: readonly string[];
    fileOnly: readonly WorkloadSetting[];
    disabled: boolean;
    onedit: () => void;
  } = $props();

  const uid = $props.id();

  // The IDs of the node list that name none of the approved nodes, which the
  // user can only take out.
  const unnamed = $derived(listedUnnamed(fields.nodes, approved));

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

  function addVariable(): void {
    fields.environment.push({ key: "", value: "" });
    onedit();
  }

  function removeVariable(i: number): void {
    fields.environment.splice(i, 1);
    onedit();
  }
</script>

<!-- Every input's input event reaches onedit here, a checkbox's and a radio
     button's too, which a click fires before its change. A select's binding
     takes its value on change, so each select calls onedit then too. -->
<fieldset class="fields" {disabled} oninput={onedit}>
  <label for="{uid}-image">{FIELD.image}</label>
  <input id="{uid}-image" class="wide" bind:value={fields.image} autocomplete="off" spellcheck="false" />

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
    {#each fields.environment as variable, i}
      <div class="variable">
        <input aria-label="Variable {i + 1} name" autocomplete="off" spellcheck="false" bind:value={variable.key} />
        <span aria-hidden="true">=</span>
        <input aria-label="Variable {i + 1} value" autocomplete="off" spellcheck="false" bind:value={variable.value} />
        <button type="button" aria-label="Remove variable {i + 1}" onclick={() => removeVariable(i)}>Remove</button>
      </div>
    {/each}
    <button type="button" onclick={addVariable}>Add a variable</button>
    <p class="hint">Values here are not secret: anyone who can see this cluster can read them.</p>
  </fieldset>

  <fieldset>
    <legend>{FIELD.copies}</legend>
    <div class="option">
      <label><input type="radio" name="{uid}-copies" value={false} bind:group={fields.allNodes} /> a number</label>
      <input
        class="copies"
        type="number"
        min="1"
        step="1"
        aria-label="Number of copies"
        disabled={fields.allNodes}
        bind:value={fields.copies}
      />
    </div>
    <div class="option">
      <label>
        <input type="radio" name="{uid}-copies" value={true} bind:group={fields.allNodes} />
        {EVERY_NODE}
      </label>
    </div>
  </fieldset>

  <fieldset>
    <legend>{FIELD.nodes}</legend>
    {#each approved as node (node.id)}
      <div class="option">
        <label>
          <input
            type="checkbox"
            checked={fields.nodes.includes(node.id)}
            onchange={(event) => setListed(node.id, event.currentTarget.checked)}
          />
          <bdi>{node.name}</bdi>
        </label>
      </div>
    {/each}
    {#each unnamed as id (id)}
      <div class="option">
        <label>
          <input type="checkbox" checked onchange={() => setListed(id, false)} />
          {unnamedNode(id, removedNodes)}
        </label>
      </div>
    {/each}
    <p class="hint">With none checked, it may run on {ANY_NODE}.</p>
  </fieldset>

  {#if !fields.allNodes}
    <label for="{uid}-failover">{FIELD.failover}</label>
    <select id="{uid}-failover" bind:value={fields.failover} onchange={onedit}>
      {#each failoverChoices as choice (choice)}
        <option value={choice}>{failoverName(choice)}</option>
      {/each}
    </select>
  {/if}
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

  /* A radio button or a checkbox, with its label beside it. */
  .option {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    margin-bottom: 0.25rem;
  }

  .option label {
    display: flex;
    align-items: center;
    gap: 0.4rem;
    margin: 0;
    font-weight: normal;
  }

  .option label input {
    width: auto;
    margin: 0;
  }

  .copies {
    width: 6rem;
  }

  .port,
  .variable {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    margin-bottom: 0.5rem;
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

  .variable input:first-child {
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
