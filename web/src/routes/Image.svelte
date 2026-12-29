<!-- An image's page: every tag of its repository in the cluster's registry
     (public.proto, ImagesService), the latest pushed first, with the
     containers that use it; Remove deletes a tag, after asking. Then its
     recipe, if it has one (Recipe.svelte). -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import RemoveImageDialog from "../components/RemoveImageDialog.svelte";
  import type { Image, ImagesService, ImagesServiceListResponse, RecipesService } from "../gen/homestead/v1/public_pb";
  import { bytes, dateTime } from "../lib/format";
  import { errorText, IMAGES_LIST } from "../lib/outcomes";
  import { workloadHref } from "../lib/route";
  import Recipe from "./Recipe.svelte";

  let {
    images,
    recipes,
    repository,
  }: { images: Client<typeof ImagesService>; recipes: Client<typeof RecipesService>; repository: string } = $props();

  let listed = $state.raw<ImagesServiceListResponse | null>(null);
  let listError = $state<string | null>(null);
  let removing = $state.raw<Image | null>(null);
  const history = $derived(listed?.images.filter((i) => i.repository === repository) ?? []);

  async function load(): Promise<void> {
    listError = null;
    try {
      listed = await images.list({});
    } catch (err) {
      listError = errorText(err, IMAGES_LIST);
    }
  }

  onMount(() => {
    void load();
  });
</script>

<h1><bdi>{repository}</bdi></h1>

{#if listError}<p class="error" role="alert"><bdi>{listError}</bdi></p>{/if}
{#if listed === null}
  {#if !listError}<p class="hint">Loading…</p>{/if}
{:else}
  <h2>History</h2>
  {#if history.length === 0}
    <p class="hint">No images</p>
  {:else}
    <table>
      <thead>
        <tr>
          <th scope="col">Tag</th>
          <th scope="col">Size</th>
          <th scope="col">Pushed</th>
          <th scope="col">Used by</th>
          <th scope="col"><span class="visually-hidden">Actions</span></th>
        </tr>
      </thead>
      <tbody>
        {#each history as image (image.tag)}
          <tr>
            <td><bdi>{image.tag}</bdi></td>
            <td class="fixed">{bytes(image.sizeBytes)}</td>
            <td class="fixed">{#if image.pushedAt}{dateTime(image.pushedAt)}{/if}</td>
            <td>
              {#each image.usedBy as name, i (name)}{#if i > 0}{", "}{/if}<a href={workloadHref(name)}>{name}</a>{/each}
            </td>
            <td class="row-actions">
              <button
                type="button"
                class="danger"
                aria-label="Remove {repository}:{image.tag}"
                onclick={() => (removing = image)}
              >
                Remove
              </button>
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
  {/if}
  {#if listed.recipes.includes(repository)}
    <Recipe
      {recipes}
      name={repository}
      onbuilt={() => {
        void load();
      }}
    />
  {/if}
{/if}

{#if removing !== null}
  <RemoveImageDialog
    image={removing}
    {images}
    onclose={() => (removing = null)}
    onremoved={() => {
      void load();
    }}
  />
{/if}

<style>
  h2 {
    margin-top: 1.5rem;
    font-size: 1.125rem;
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
    overflow-wrap: normal;
    color: var(--muted);
    font-weight: 600;
  }

  .fixed {
    white-space: nowrap;
  }

  /* A date takes two lines. */
  @media (max-width: 700px) {
    .fixed {
      overflow-wrap: normal;
      white-space: normal;
    }
  }

  .row-actions {
    text-align: right;
    white-space: nowrap;
  }
</style>
