<!-- The container editor (spec §6.8), on a container's page and on the new
     container's: its definition on a Form tab and a File tab, which the draft
     keeps in step (lib/draft.svelte.ts), and Save, which stores the file of
     the tab showing with the new values typed for its secrets. The form is
     given the names of the cluster's secrets, which a variable may take its
     value from. A container saved stays in the editor, at the version
     stored; a new one saved opens its page. A new container is named here,
     and starts blank or from the hello world, and the folders its image
     names are added as Local folders as the image is entered; a .container
     file dropped on the File tab replaces the definition. -->
<script lang="ts">
  import { Code, type Client } from "@connectrpc/connect";
  import { onDestroy, onMount, untrack } from "svelte";
  import HELLO_WORLD from "../../../examples/hello.container?raw";
  import type { SecretsService, NetworkFolder, WorkloadProblem, WorkloadsService } from "../gen/homestead/v1/public_pb";
  import { Call, staleOn } from "../lib/call.svelte";
  import { WorkloadDraft } from "../lib/draft.svelte";
  import { problemText } from "../lib/format";
  import { getGuardLeaving } from "../lib/leaving";
  import { CREATE_WORKLOAD, errorText, UPDATE_WORKLOAD } from "../lib/outcomes";
  import { workloadHref } from "../lib/route";
  import type { HeldNode } from "../lib/state.svelte";
  import { clusterCannot } from "../lib/workload";
  import type { HeldWorkload } from "../lib/workloads.svelte";
  import DefinitionTabs from "./DefinitionTabs.svelte";
  import WorkloadForm from "./WorkloadForm.svelte";

  let {
    workloads,
    secrets,
    approved,
    networkFolders,
    workload,
  }: {
    workloads: Client<typeof WorkloadsService>;
    // Lists the secrets a variable may take its value from.
    secrets: Client<typeof SecretsService>;
    // The nodes a container may be limited to, by name.
    approved: readonly HeldNode[];
    // The network folders its folders may be kept on.
    networkFolders: readonly NetworkFolder[];
    // The container to edit, as the view shows it now, and null for a new
    // container. The editor opens it as it is when the editor is made, and
    // each newer version a later view brings while the user has changed
    // nothing; with changes, it keeps them until Reload. Its page makes a new
    // editor for each container, and shows none while the view does not have
    // it.
    workload: HeldWorkload | null;
  } = $props();

  const uid = $props.id();
  // The page makes a new editor for each container, so the editor reads its
  // clients, and the container's name and whether it is new, once.
  const draft = untrack(() => new WorkloadDraft(workloads, workload === null ? "" : workload.name));
  onDestroy(() => draft.close());
  const call = untrack(() => new Call(workload === null ? CREATE_WORKLOAD : UPDATE_WORKLOAD));

  // The names of the cluster's secrets (SecretsService.ListNames), which a
  // variable may take its value from, and which say whether a variable's
  // secret holds a value: read as the editor opens, and again after each
  // save, which may add some. Why the last read failed, if it did.
  let secretNames = $state.raw<readonly string[]>([]);
  let secretNamesError = $state<string | null>(null);
  async function listSecrets(): Promise<void> {
    try {
      secretNames = (await secrets.listNames({})).names;
      secretNamesError = null;
    } catch (err) {
      secretNamesError = errorText(err);
    }
  }
  onMount(() => void listSecrets());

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

  // The form's problems, as the server gives them, but the one the form
  // says under its folders.
  const formProblems = $derived.by(() => {
    const said = clusterCannot(draft.form);
    return draft.formProblems.filter((p) => p.message !== said);
  });

  // The suffix of a container's file name: hello.container is the container
  // hello.
  const SUFFIX = ".container";

  // The IDs of its node list that the leader found naming removed nodes, as
  // the view shows it now: none for a new container.
  const removedNodes = $derived(workload === null ? [] : workload.removedNodes);
  // The version of the container the editor holds, which Update sends back:
  // the one it opened, then each it saved; empty for a new container, which
  // Create stores.
  let version = $state("");
  // The version the view showed as the editor last looked: a view that
  // brings another is a newer version stored.
  let seen = "";
  // Update answered that the container changed since the editor opened it.
  let changed = $state(false);
  // Why a dropped file was not loaded.
  let dropError = $state<string | null>(null);

  function open(w: HeldWorkload): void {
    draft.load(w.file, w.fields, w.fileOnly, w.ignored);
    version = w.version;
    seen = w.version;
    changed = false;
  }

  untrack(() => {
    if (workload !== null) open(workload);
  });

  // A newer version stored opens in an editor the user has not changed, so
  // that it never holds an old one unasked; one with changes keeps them, and
  // Save then finds the container changed. The editor holds the version it
  // saved already, which a later view brings.
  $effect(() => {
    if (workload === null || workload.version === seen) return;
    const stored = workload;
    seen = stored.version;
    untrack(() => {
      if (!draft.dirty && stored.version !== version) open(stored);
    });
  });

  // Takes the container as the view shows it now, dropping the user's edits.
  function reload(): void {
    if (workload === null) throw new Error("WorkloadEditor.reload: a new container has nothing stored to reload");
    open(workload);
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
    if (draft.name === "") draft.rename("hello");
  }

  // What Save did: created the new container; stored the container at a new
  // version; found it changed since the editor opened it; or sent nothing, as
  // the form has problems, which the editor shows.
  type Saved = { done: "created" } | { done: "updated"; version: string } | { done: "changed" } | { done: "unsent" };

  function save(): void {
    // The container stays new, or not, for the editor's life; its name can't
    // change while the call is in flight.
    const stored = workload;
    const saving = draft.name;
    const at = version;
    changed = false;
    void call.run(
      async (): Promise<Saved> => {
        const file = await draft.fileToSave();
        if (file === null) return { done: "unsent" };
        const source = { source: { case: "file" as const, value: file } };
        const secretValues = draft.secretValues();
        if (stored === null) {
          await workloads.create({ name: saving, source, secretValues });
          return { done: "created" };
        }
        const answer = await staleOn(Code.Aborted, () =>
          workloads.update({ name: saving, version: at, source, secretValues }),
        );
        return answer === "stale" ? { done: "changed" } : { done: "updated", version: answer.version };
      },
      (saved) => {
        switch (saved.done) {
          case "created":
            draft.saved();
            location.hash = workloadHref(saving);
            break;
          case "updated":
            draft.saved();
            version = saved.version;
            void listSecrets();
            break;
          case "changed":
            changed = true;
            break;
          case "unsent":
            break;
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
    if (workload === null) draft.rename(file.name.slice(0, -SUFFIX.length));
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

{#if workload === null}
  <p class="start">
    Start from
    <button type="button" disabled={call.running} onclick={startBlank}>Blank</button>
    <button type="button" disabled={call.running} onclick={startHelloWorld}>Hello world</button>
  </p>
  <label for="{uid}-name">Name</label>
  <input
    id="{uid}-name"
    bind:value={() => draft.name, (name) => draft.rename(name)}
    disabled={call.running}
    autocomplete="off"
    spellcheck="false"
  />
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
        {@render problemList(formProblems)}
        {@render noteList(`${uid}-left-out`, "Left out", draft.leftOut.map((entry) => entry.message))}
        {@render ignoredList()}
        <WorkloadForm
          bind:fields={draft.form}
          container={draft.name}
          {secretNames}
          {secretNamesError}
          {approved}
          {removedNodes}
          fileOnly={draft.fileOnly}
          {networkFolders}
          disabled={draft.outOfDate || call.running}
          onedit={() => draft.formEdited()}
          onimage={workload === null ? () => void draft.imageEntered() : null}
          imageError={draft.imageError}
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

<style>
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
