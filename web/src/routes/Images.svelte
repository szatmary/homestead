<!-- The Images tab: the images in the cluster's registry (public.proto,
     ImagesService), each tag with its image's size, a name that has a recipe
     linking to it, one with no image yet included; the registry's size
     in all, which counts a layer two images share once, marked "not synced"
     while a copy of the registry's folder isn't in sync, as a push the copy
     in charge alone holds; Remove deletes a tag, after asking. Then the
     steps to push an image from a computer to the node that answered, and
     to run it. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import RemoveImageDialog from "../components/RemoveImageDialog.svelte";
  import {
    SyncedState,
    type Image,
    type ImagesService,
    type ImagesServiceListResponse,
  } from "../gen/homestead/v1/public_pb";
  import { bytes } from "../lib/format";
  import { errorText, IMAGES_LIST } from "../lib/outcomes";
  import { recipeHref } from "../lib/route";

  let { images }: { images: Client<typeof ImagesService> } = $props();

  const uid = $props.id();
  let listed = $state.raw<ImagesServiceListResponse | null>(null);
  let listError = $state<string | null>(null);
  let removing = $state.raw<Image | null>(null);
  const notSynced = $derived(listed !== null && listed.synced.some((c) => c.state !== SyncedState.IN_SYNC));

  // A row for each tag, and one for each recipe with no image yet, by name.
  const rows = $derived.by((): { repository: string; image?: Image }[] => {
    if (listed === null) return [];
    const images = listed.images.map((image) => ({ repository: image.repository, image }));
    const built = new Set(images.map((r) => r.repository));
    const unbuilt = listed.recipes.filter((name) => !built.has(name)).map((repository) => ({ repository }));
    // As the API sorts: by code unit, and the sort keeps a name's tags in order.
    return [...images, ...unbuilt].sort((a, b) => (a.repository < b.repository ? -1 : a.repository > b.repository ? 1 : 0));
  });
  const recipes = $derived(new Set(listed?.recipes));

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

<h1>Images</h1>

{#if listError}<p class="error" role="alert"><bdi>{listError}</bdi></p>{/if}
{#if listed === null}
  {#if !listError}<p class="hint">Loading…</p>{/if}
{:else}
  {#if rows.length === 0}
    <p class="hint">No images yet.</p>
  {:else}
    <table>
      <thead>
        <tr>
          <th scope="col">Image</th>
          <th scope="col">Size</th>
          <th scope="col"><span class="visually-hidden">Actions</span></th>
        </tr>
      </thead>
      <tbody>
        {#each rows as { repository, image } (`${repository}:${image?.tag ?? ""}`)}
          <tr>
            <td>
              <bdi>
                {#if recipes.has(repository)}<a href={recipeHref(repository)}>{repository}</a>{:else}{repository}{/if}{#if image}:{image.tag}{/if}
              </bdi>
            </td>
            <td>{#if image}{bytes(image.sizeBytes)}{/if}</td>
            <td class="row-actions">
              {#if image}
                <button
                  type="button"
                  class="danger"
                  aria-label="Remove {image.repository}:{image.tag}"
                  onclick={() => (removing = image)}
                >
                  Remove
                </button>
              {/if}
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
  {/if}
  {#if listed.images.length > 0}
    <p class="hint">
      {bytes(listed.totalBytes)} in all{#if notSynced}, <span class="warn">not synced</span>{/if}
    </p>
  {/if}

  <h2 id="{uid}-push">Push an image</h2>
  <ol class="steps" aria-labelledby="{uid}-push">
    <li>
      Trust the <a href="#/settings">web CA</a> for <code>{listed.pushAddress}</code>
      <dl>
        <dt>Podman on Linux</dt>
        <dd><code>~/.config/containers/certs.d/{listed.pushAddress}/ca.crt</code></dd>
        <dt>Podman on a Mac</dt>
        <dd>the same, inside <code>podman machine ssh</code></dd>
        <dt>Docker on Linux</dt>
        <dd><code>/etc/docker/certs.d/{listed.pushAddress}/ca.crt</code></dd>
        <dt>Docker Desktop</dt>
        <dd><code>~/.docker/certs.d/{listed.pushAddress}/ca.crt</code></dd>
      </dl>
    </li>
    <li>
      Log in: any user name, the admin password
      <dl>
        <dt>Podman</dt>
        <dd><code>podman login {listed.pushAddress}</code></dd>
        <dt>Docker</dt>
        <dd><code>docker login {listed.pushAddress}</code></dd>
      </dl>
    </li>
    <li>
      Push
      <dl>
        <dt>Podman</dt>
        <dd><code>podman push &lt;image&gt; {listed.pushAddress}/&lt;repo&gt;:&lt;tag&gt;</code></dd>
        <dt>Docker</dt>
        <dd>
          <code>docker tag &lt;image&gt; {listed.pushAddress}/&lt;repo&gt;:&lt;tag&gt;</code>, then
          <code>docker push {listed.pushAddress}/&lt;repo&gt;:&lt;tag&gt;</code>
        </dd>
      </dl>
    </li>
    <li>
      Run, from a container file
      <div class="line"><code>Image=registry.homestead.internal/&lt;repo&gt;:&lt;tag&gt;</code></div>
    </li>
  </ol>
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

  .row-actions {
    text-align: right;
    white-space: nowrap;
  }

  h2 {
    margin-top: 1.5rem;
    font-size: 1.125rem;
  }

  .steps li {
    margin-bottom: 0.75rem;
  }

  .steps code {
    overflow-wrap: anywhere;
  }

  dl {
    display: grid;
    grid-template-columns: max-content 1fr;
    gap: 0.25rem 1rem;
    margin: 0.5rem 0 0;
  }

  .line {
    margin-top: 0.5rem;
  }

  dt {
    color: var(--muted);
  }

  dd {
    margin: 0;
  }

  .warn {
    color: var(--warn-text);
  }
</style>
