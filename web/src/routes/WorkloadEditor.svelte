<!-- The container editor (spec §6.8), for a new container or an existing one:
     its definition on a Form tab and a File tab, which the draft keeps in step
     (lib/draft.svelte.ts), and Save, which stores the file of the tab showing
     and opens the container's page. A new container starts blank or from the
     hello world; a .container file dropped on the File tab replaces the
     definition. -->
<script lang="ts">
  import { Code, type Client } from "@connectrpc/connect";
  import { onDestroy, onMount, untrack } from "svelte";
  import HELLO_WORLD from "../../../examples/hello.container?raw";
  import DefinitionTabs from "../components/DefinitionTabs.svelte";
  import NoContainer from "../components/NoContainer.svelte";
  import WorkloadForm from "../components/WorkloadForm.svelte";
  import type { WorkloadProblem, WorkloadsService } from "../gen/homestead/v1/public_pb";
  import { Call, staleOn } from "../lib/call.svelte";
  import { WorkloadDraft } from "../lib/draft.svelte";
  import { problemText } from "../lib/format";
  import { getGuardLeaving } from "../lib/leaving";
  import { CREATE_WORKLOAD, UPDATE_WORKLOAD } from "../lib/outcomes";
  import { workloadHref } from "../lib/route";
  import type { ClusterStore } from "../lib/state.svelte";
  import type { HeldView, HeldWorkload } from "../lib/workloads.svelte";

  // name is the container to edit, and null for a new container; Frame
  // makes a new editor for each. view is undefined until the first view
  // arrives. store gives the nodes a container may be limited to.
  let {
    view,
    workloads,
    store,
    name,
  }: {
    view: HeldView | undefined;
    workloads: Client<typeof WorkloadsService>;
    store: ClusterStore;
    name: string | null;
  } = $props();

  const uid = $props.id();
  // Frame makes a new editor for each container, so the editor reads its
  // client and its name once.
  const draft = untrack(() => new WorkloadDraft(workloads));
  onDestroy(() => draft.close());
  const call = untrack(() => new Call(name === null ? CREATE_WORKLOAD : UPDATE_WORKLOAD));

  // While the user's changes are unsaved, leaving asks first: by a link or
  // Back, within the page, the editor asks; leaving the page itself, the
  // browser does.
  const guardLeaving = getGuardLeaving();
  onMount(() => guardLeaving(() => !draft.dirty || confirm("Leave without saving your changes?")));
  $effect(() => {
    if (!draft.dirty) return;
    const warn = (event: BeforeUnloadEvent): void => event.preventDefault();
    addEventListener("beforeunload", warn);
    return () => removeEventListener("beforeunload", warn);
  });

  // The suffix of a container's file name: hello.container is the container
  // hello.
  const SUFFIX = ".container";

  // A new container's name, as the user types it or a dropped file names it.
  let newName = $state("");
  // The container to edit, as the view shows it now; undefined for a new
  // container, and while the view does not have it.
  const current = $derived(name === null ? undefined : view?.workloads.find((w) => w.name === name));
  // The IDs of its node list that the leader found naming removed nodes, as
  // the view shows it now: none for a new container, and none known for one
  // the view no longer has.
  const removedNodes = $derived(current === undefined ? [] : current.removedNodes);
  // The node that keeps the storage of the container the editor holds, as
  // stored; empty for a new container.
  let storedNode = $state("");
  // The version of the container the editor holds, which Update sends back;
  // null for a new container, and until the editor opens the container.
  let version = $state<string | null>(null);
  // Update answered that the container changed since the editor opened it.
  let changed = $state(false);
  // Why a dropped file was not loaded.
  let dropError = $state<string | null>(null);

  function open(w: HeldWorkload): void {
    draft.load(w.file, w.fields, w.fileOnly, w.ignored);
    version = w.version;
    storedNode = w.fields.pairedNode;
    changed = false;
  }

  // The editor opens the container from the first view that has it. A later
  // view changes nothing in the editor, until Reload.
  $effect.pre(() => {
    if (version === null && current !== undefined) open(current);
  });

  // Takes the container as the view shows it now, dropping the user's edits.
  // A container the view no longer has shows as missing.
  function reload(): void {
    if (current === undefined) {
      version = null;
      changed = false;
      return;
    }
    open(current);
  }

  function startBlank(): void {
    dropError = null;
    draft.blank();
  }

  // Loads the hello world, examples/hello.container, and names a new
  // container after it, as a dropped file does, unless the user named it.
  function startHelloWorld(): void {
    dropError = null;
    draft.loadFile(HELLO_WORLD);
    if (newName === "") newName = "hello";
  }

  // What Save did: stored the definition; found the container changed since
  // the editor opened it; or sent nothing, as the form has problems, which
  // the editor shows.
  type Saved = "saved" | "changed" | "unsent";

  function save(): void {
    const saving = name ?? newName;
    // The version Update sends back; null only for a new container, which
    // Create stores.
    const at = version;
    if (name !== null && at === null) {
      throw new Error("WorkloadEditor.save: the editor has not opened the container, so it shows no Save");
    }
    changed = false;
    void call.run(
      async (): Promise<Saved> => {
        const file = await draft.fileToSave();
        if (file === null) return "unsent";
        const source = { source: { case: "file" as const, value: file } };
        if (at === null) {
          await workloads.create({ name: saving, source });
          return "saved";
        }
        const answer = await staleOn(Code.Aborted, () => workloads.update({ name: saving, version: at, source }));
        return answer === "stale" ? "changed" : "saved";
      },
      (saved) => {
        if (saved === "changed") {
          changed = true;
        } else if (saved === "saved") {
          draft.saved();
          location.hash = workloadHref(saving);
        }
      },
    );
  }

  function transferOf(event: DragEvent): DataTransfer {
    if (event.dataTransfer === null) throw new Error(`WorkloadEditor: a ${event.type} event with no dataTransfer`);
    return event.dataTransfer;
  }

  // Lets a file be dropped on the File tab, rather than opened by the
  // browser.
  function allowFileDrop(event: DragEvent): void {
    if (transferOf(event).types.includes("Files")) event.preventDefault();
  }

  // Loads a dropped .container file, and on a new container takes its name.
  // The File tab takes dropped text, not a file, as typing.
  async function dropped(event: DragEvent): Promise<void> {
    const files = Array.from(transferOf(event).files);
    const file = files[0];
    if (file === undefined) return;
    event.preventDefault();
    dropError = null;
    if (files.length > 1) {
      dropError = "Drop one .container file at a time.";
      return;
    }
    if (!file.name.endsWith(SUFFIX)) {
      dropError = `${file.name} is not a .container file.`;
      return;
    }
    let text: string;
    try {
      text = await file.text();
    } catch (err) {
      dropError = `${file.name} could not be read: ${err instanceof Error ? err.message : String(err)}`;
      return;
    }
    draft.loadFile(text);
    if (name === null) newName = file.name.slice(0, -SUFFIX.length);
  }
</script>

{#snippet problemList(problems: readonly WorkloadProblem[])}
  {#if problems.length > 0}
    <ul class="problems">
      {#each problems as problem}
        <li><bdi>{problemText(problem)}</bdi></li>
      {/each}
    </ul>
  {/if}
{/snippet}

<!-- Notes, not errors, under their heading: the lines Homestead ignores, which
     the file saves with, and those it left out of the file the form shows. -->
{#snippet noteList(id: string, heading: string, notes: readonly string[])}
  {#if notes.length > 0}
    <div class="notes" role="status">
      <p class="hint" {id}>{heading}</p>
      <ul aria-labelledby={id}>
        {#each notes as note}
          <li><bdi>{note}</bdi></li>
        {/each}
      </ul>
    </div>
  {/if}
{/snippet}

{#snippet ignoredList()}
  {@render noteList(`${uid}-ignored`, "Homestead ignores these lines:", draft.ignored.map(problemText))}
{/snippet}

{#if name === null}
  <p class="back"><a href="#/workloads">← All containers</a></p>
{:else}
  <p class="back"><a href={workloadHref(name)}>← <bdi>{name}</bdi></a></p>
{/if}

{#if name !== null && version === null}
  <NoContainer loading={view === undefined} {name} />
{:else}
  {#if name === null}
    <h1>New container</h1>
    <p class="start">
      Start from
      <button type="button" disabled={call.running} onclick={startBlank}>Blank</button>
      <button type="button" disabled={call.running} onclick={startHelloWorld}>Hello world</button>
    </p>
    <label for="{uid}-name">Name</label>
    <input id="{uid}-name" bind:value={newName} disabled={call.running} autocomplete="off" spellcheck="false" />
  {:else}
    <h1>Edit <bdi>{name}</bdi></h1>
  {/if}

  <section class="page-section">
    {#if draft.error}
      <div class="failed">
        <p class="error" role="alert"><bdi>{draft.error}</bdi></p>
        <button type="button" onclick={() => draft.retry()}>Try again</button>
      </div>
    {/if}
    <DefinitionTabs selected={draft.tab} onselect={(tab) => draft.show(tab)}>
      {#if draft.tab === "form"}
        {#if draft.outOfDate && draft.error === null}<p class="hint" role="status">Reading the file…</p>{/if}
        {#if draft.fileProblems.length > 0}
          <p class="error">Fix the file first:</p>
          {@render problemList(draft.fileProblems)}
        {:else}
          {@render problemList(draft.formProblems)}
          {@render noteList(`${uid}-left-out`, "Left out", draft.leftOut.map((entry) => entry.message))}
          {@render ignoredList()}
          <WorkloadForm
            bind:fields={draft.form}
            approved={store.approved}
            {removedNodes}
            {storedNode}
            fileOnly={draft.fileOnly}
            disabled={draft.outOfDate || call.running}
            onedit={() => draft.formEdited()}
          />
        {/if}
      {:else}
        {#if draft.outOfDate && draft.error === null}<p class="hint" role="status">Writing the file…</p>{/if}
        {#if draft.formProblems.length > 0}
          <p class="hint">The form has problems, so this file does not have its latest changes.</p>
        {/if}
        <textarea
          aria-label="File"
          aria-describedby="{uid}-file-problems"
          autocomplete="off"
          spellcheck="false"
          readonly={draft.outOfDate}
          disabled={call.running}
          bind:value={() => draft.file, (text) => draft.editFile(text)}
          ondragover={allowFileDrop}
          ondrop={dropped}
        ></textarea>
        <!-- Announced as they change, and read with the File box. -->
        <div id="{uid}-file-problems" aria-live="polite">
          {@render problemList(draft.problems)}
        </div>
        {@render ignoredList()}
        {#if dropError}<p class="error" role="alert"><bdi>{dropError}</bdi></p>{/if}
        <p class="hint">Drop a .container file here to load it.</p>
      {/if}
    </DefinitionTabs>
  </section>

  {#if changed}
    <div class="banner" role="alert">
      <p>This container changed since you opened it.</p>
      <button type="button" disabled={call.running} onclick={reload}>Reload, losing your changes</button>
    </div>
  {/if}
  {#if call.error}<p class="error" role="alert"><bdi>{call.error}</bdi></p>{/if}
  <button
    type="button"
    class="primary save"
    disabled={call.running || draft.outOfDate || draft.problems.length > 0}
    onclick={save}
  >
    {call.running ? "Saving…" : "Save"}
  </button>
{/if}

<style>
  .back {
    margin: 0 0 0.5rem;
  }

  h1 {
    margin: 0 0 0.5rem;
  }

  .start {
    display: flex;
    align-items: center;
    gap: 0.5rem;
  }

  .failed {
    display: flex;
    align-items: center;
    gap: 0.75rem;
  }

  .problems {
    margin: 0.25rem 0 0.75rem;
    padding-left: 1.25rem;
    color: var(--bad-text);
  }

  .notes ul {
    margin: 0.25rem 0 0.75rem;
    padding-left: 1.25rem;
  }

  textarea {
    box-sizing: border-box;
    display: block;
    width: 100%;
    min-height: 20rem;
    padding: 0.75rem;
    font-family: var(--mono);
    font-size: 0.875rem;
    background: var(--surface);
    color: var(--text);
    border: 1px solid var(--border);
    border-radius: var(--radius);
    resize: vertical;
  }

  .banner {
    margin-top: 1rem;
  }

  .save {
    margin-top: 1rem;
  }
</style>
