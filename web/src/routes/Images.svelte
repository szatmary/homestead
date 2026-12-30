<!-- The Images tab: the images in the cluster's registry (public.proto,
     ImagesService), each by its latest tag alone, how many it has before
     that, and a link to its page, which shows them all; a recipe with no
     image yet too; and the images containers use from elsewhere, which have
     no page, size or time; each with the containers that use it, at any tag,
     whether each has an update, and an Update for one that does: it checks as
     it opens, and the containers' view brings what the check finds.
     Then the registry's size in all, which counts a layer two images share once, marked "not synced"
     while a copy of the registry's folder isn't in sync, as a push the copy
     in charge alone holds. Then,
     folded, the steps to push an image from a computer to the node that
     answered, and to run it. -->
<script lang="ts">
  import ImageName from "../components/ImageName.svelte";
  import ImageUsers from "../components/ImageUsers.svelte";
  import UpdateImageDialog from "../components/UpdateImageDialog.svelte";
  import type { Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import {
    ClusterCopyState,
    type Image,
    type ImagesService,
    type ImagesServiceListResponse,
    type WorkloadsService,
  } from "../gen/homestead/v1/public_pb";
  import { IMAGE_TIMEOUT_MS } from "../lib/api";
  import { Call } from "../lib/call.svelte";
  import { bytes, dateTime } from "../lib/format";
  import { errorText, IMAGES_CHECK, IMAGES_LIST } from "../lib/outcomes";
  import { imageHref } from "../lib/route";
  import type { HeldView } from "../lib/workloads.svelte";

  // view is undefined until the first view arrives.
  let {
    images,
    workloads,
    view,
  }: {
    images: Client<typeof ImagesService>;
    workloads: Client<typeof WorkloadsService>;
    view: HeldView | undefined;
  } = $props();

  const uid = $props.id();
  let listed = $state.raw<ImagesServiceListResponse | null>(null);
  let listError = $state<string | null>(null);
  const check = new Call(IMAGES_CHECK);
  let checked = $state(false); // it has answered
  // The container to update, once its Update is pressed.
  let updating = $state<string | null>(null);
  const notSynced = $derived(listed !== null && listed.clusterCopies.some((c) => c.state !== ClusterCopyState.IN_SYNC));

  interface Row {
    key: string; // a repository may be called what an image from elsewhere is
    name: string;
    href?: string; // its page, if it has one
    latest?: Image;
    older: number;
    usedBy: string[];
  }

  // A row for each repository, with its latest image, the first the API
  // lists, and one for each recipe with no image yet, by name; then one for
  // each image from elsewhere, as the API sorts them.
  const rows = $derived.by((): Row[] => {
    if (listed === null) return [];
    const byRepository = new Map<string, Row>();
    for (const image of listed.images) {
      const { repository, tag, usedBy } = image;
      const row = byRepository.get(repository);
      if (row === undefined) {
        byRepository.set(repository, {
          key: `own ${repository}`,
          name: `${repository}:${tag}`,
          href: imageHref(repository),
          latest: image,
          older: 0,
          usedBy: [...usedBy],
        });
      } else {
        row.older++;
        // Two tags of one image have the same users.
        row.usedBy.push(...usedBy.filter((name) => !row.usedBy.includes(name)));
      }
    }
    for (const repository of listed.recipes) {
      if (!byRepository.has(repository)) {
        byRepository.set(repository, { key: `own ${repository}`, name: repository, href: imageHref(repository), older: 0, usedBy: [] });
      }
    }
    // As the API sorts: by code unit.
    const own = [...byRepository].sort(([a], [b]) => (a < b ? -1 : 1)).map(([, row]) => row);
    return [...own, ...listed.others.map(({ name, usedBy }) => ({ key: `other ${name}`, name, older: 0, usedBy }))];
  });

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
    void check.run(
      () => images.check({}, { timeoutMs: IMAGE_TIMEOUT_MS }),
      () => (checked = true),
    );
  });
</script>

<h1>Images</h1>

{#if listError}<p class="error" role="alert"><bdi>{listError}</bdi></p>{/if}
<div role="status">{#if check.running}<p class="hint">Checking for updates…</p>{/if}</div>
{#if check.error}<p class="error" role="alert"><bdi>{check.error}</bdi></p>{/if}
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
          <th scope="col">Used by</th>
          <th scope="col">Size</th>
          <th scope="col">Pushed</th>
        </tr>
      </thead>
      <tbody>
        {#each rows as { key, name, href, latest, older, usedBy } (key)}
          <tr>
            <td>
              {#if href}<a {href}><ImageName image={name} /></a>{:else}<ImageName image={name} />{/if}
              {#if older > 0}<span class="hint">+{older} older</span>{/if}
            </td>
            <!-- An image from elsewhere, or not built yet, has no size or time. -->
            <td colspan={latest ? 1 : 3}>
              <ImageUsers
                image={name}
                names={usedBy}
                older={latest ? usedBy.filter((user) => !latest.usedBy.includes(user)) : []}
                {checked}
                {view}
                onupdate={(container) => (updating = container)}
              />
            </td>
            {#if latest}
              <td class="fixed">{bytes(latest.sizeBytes)}</td>
              <td class="fixed">{#if latest.pushedAt}{dateTime(latest.pushedAt)}{/if}</td>
            {/if}
          </tr>
        {/each}
      </tbody>
    </table>
  {/if}
  {#if listed.images.length > 0}
    <p class="hint">
      {bytes(listed.totalBytes)} in the registry{#if notSynced}, <span class="warn">not synced</span>{/if}
    </p>
  {/if}

  <details>
    <summary><h2 id="{uid}-push">Push an image</h2></summary>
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
  </details>
{/if}

{#if updating !== null && view !== undefined}
  <UpdateImageDialog to="newest" name={updating} {view} {workloads} onclose={() => (updating = null)} />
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
    vertical-align: top;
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

    /* The rest is the containers', whose names then fit. */
    th:first-child {
      width: 30%;
    }
  }

  details {
    margin-top: 1.5rem;
  }

  summary {
    cursor: pointer;
  }

  h2 {
    display: inline;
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
