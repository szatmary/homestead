<!-- The recipe of an image, on its page (Image.svelte), the git repository it is built from (public.proto,
     RecipesService): where it is, the files and commits of main, and the last
     build with its log. Nothing here edits it. The one button builds main and,
     if that works, deploys the tag built: the page makes both calls, so
     closing it during a build deploys nothing. It tells the page of each
     build that ends (onbuilt). -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import {
    RecipeBuild_State,
    type BuildEvent,
    type Recipe,
    type RecipeBuild,
    type RecipeCommit,
    type RecipesService,
    type RecipesServiceFileResponse,
    type RecipesServiceFilesResponse,
  } from "../gen/homestead/v1/public_pb";
  import { required } from "../lib/api";
  import { buildStateName, dateTime, fileSize } from "../lib/format";
  import { errorText, RECIPE } from "../lib/outcomes";

  let { recipes, name, onbuilt }: { recipes: Client<typeof RecipesService>; name: string; onbuilt: () => void } = $props();

  // The files a recipe is built by, shown without being asked for.
  const BUILT_BY = ["Containerfile", "Dockerfile"];

  let recipe = $state.raw<Recipe | null>(null);
  let commits = $state.raw<RecipeCommit[]>([]);
  let tree = $state.raw<RecipesServiceFilesResponse | null>(null);
  let contents = $state<Record<string, RecipesServiceFileResponse["content"]>>({});
  let loadError = $state<string | null>(null);

  // The build followed: what it has written, and how it ended.
  let output = $state("");
  let ended = $state.raw<RecipeBuild | null>(null);
  let building = $state(false);
  let result = $state<string | null>(null);
  let buildError = $state<string | null>(null);

  const last = $derived(ended ?? recipe?.lastBuild);

  // Ends the following of a build someone else asked for.
  const following = new AbortController();

  async function load(): Promise<void> {
    loadError = null;
    try {
      const found = (await recipes.list({})).recipes.find((r) => r.name === name);
      if (found === undefined) {
        loadError = "No such recipe.";
        return;
      }
      recipe = found;
      commits = (await recipes.commits({ name })).commits;
      const head = commits[0];
      contents = {};
      tree = head === undefined ? null : await recipes.files({ name, commit: head.hash });
      for (const file of tree?.files ?? []) {
        if (BUILT_BY.includes(file.path)) await read(file.path);
      }
    } catch (err) {
      loadError = errorText(err, RECIPE);
    }
  }

  async function read(path: string): Promise<void> {
    if (contents[path] !== undefined || tree === null) return;
    try {
      contents[path] = (await recipes.file({ name, commit: tree.commit, path })).content;
    } catch (err) {
      loadError = errorText(err, RECIPE);
    }
  }

  // Shows the output of a build as it comes, and then how it ended.
  async function show(events: AsyncIterable<BuildEvent>): Promise<RecipeBuild> {
    const decoder = new TextDecoder();
    output = "";
    ended = null;
    for await (const { event } of events) {
      if (event.case === "output") output += decoder.decode(event.value, { stream: true });
      if (event.case === "build") ended = event.value;
    }
    return required<RecipeBuild>(ended ?? undefined, "the build that ends a stream");
  }

  async function buildAndDeploy(): Promise<void> {
    following.abort();
    building = true;
    result = null;
    buildError = null;
    try {
      const build = await show(recipes.build({ name }));
      if (build.state === RecipeBuild_State.BUILT) {
        const { containers } = await recipes.deploy({ name, tag: build.tag });
        result = containers.length === 0 ? "Built, not used" : `Deployed to ${containers.length}`;
      }
    } catch (err) {
      buildError = errorText(err, RECIPE);
    } finally {
      building = false;
    }
    onbuilt();
    // A build of a recipe from elsewhere fetched it.
    await load();
  }

  async function open(): Promise<void> {
    await load();
    if (recipe?.lastBuild === undefined || following.signal.aborted) return;
    try {
      await show(recipes.log({ name }, { signal: following.signal }));
    } catch (err) {
      if (!following.signal.aborted) buildError = errorText(err, RECIPE);
    }
  }

  onMount(() => {
    void open();
    return () => following.abort();
  });
</script>

<h2>Recipe</h2>

{#if loadError}<p class="error" role="alert"><bdi>{loadError}</bdi></p>{/if}
{#if recipe === null}
  {#if !loadError}<p class="hint">Loading…</p>{/if}
{:else}
  <p><code>{recipe.url}</code></p>
  {#if recipe.hostKeyFingerprint !== ""}
    <p class="hint">Host key <code>{recipe.hostKeyFingerprint}</code></p>
  {/if}

  <button type="button" disabled={building} onclick={() => void buildAndDeploy()}>Build and deploy</button>
  {#if result}<p role="status">{result}</p>{/if}
  {#if buildError}<p class="error" role="alert"><bdi>{buildError}</bdi></p>{/if}

  <h3>Last build</h3>
  {#if building && ended === null}
    <p>building</p>
  {:else if last === undefined}
    <p class="hint">Never built</p>
  {:else}
    <p>{buildStateName(last.state)}{#if last.tag !== ""}{" · "}<code>{last.tag}</code>{/if}</p>
    {#if last.error !== ""}<p class="error"><bdi>{last.error}</bdi></p>{/if}
  {/if}
  {#if output !== ""}<pre aria-label="Build log">{output}</pre>{/if}

  <h3>Files</h3>
  {#if tree === null}
    <p class="hint">No files</p>
  {:else}
    <ul class="files">
      {#each tree.files as file (`${tree.commit}:${file.path}`)}
        {@const content = contents[file.path]}
        <li>
          <details
            open={BUILT_BY.includes(file.path)}
            ontoggle={(e) => {
              if (e.currentTarget.open) void read(file.path);
            }}
          >
            <summary><bdi>{file.path}</bdi> <span class="hint">{fileSize(Number(file.size))}</span></summary>
            {#if content?.case === "text"}
              <pre>{content.value}</pre>
            {:else if content?.case === "notShown"}
              <p class="hint">Not shown</p>
            {/if}
          </details>
        </li>
      {/each}
    </ul>
  {/if}

  <h3>Commits</h3>
  {#if commits.length === 0}
    <p class="hint">No commits</p>
  {:else}
    <ul class="commits">
      {#each commits as commit (commit.hash)}
        <li>
          <code>{commit.hash.slice(0, 7)}</code>
          <bdi>{commit.subject}</bdi>
          <span class="hint">
            <bdi>{commit.author}</bdi>{#if commit.time}, {dateTime(commit.time)}{/if}
          </span>
        </li>
      {/each}
    </ul>
  {/if}
{/if}

<style>
  h2 {
    margin-top: 1.5rem;
    font-size: 1.125rem;
  }

  h3 {
    margin-top: 1.25rem;
    font-size: 1rem;
  }

  code {
    overflow-wrap: anywhere;
  }

  pre {
    max-height: 24rem;
    overflow: auto;
    padding: 0.75rem;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    background: var(--surface);
  }

  ul {
    padding: 0;
    list-style: none;
  }

  li {
    padding: 0.25rem 0;
    overflow-wrap: anywhere;
  }
</style>
