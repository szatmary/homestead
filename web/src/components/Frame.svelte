<!-- The logged-in page's frame: a header with the one cluster status and a
     log-out button, a sidebar of the areas that exist, and the page the hash
     names. -->
<script lang="ts">
  import { onMount } from "svelte";
  import { errorText, type Clients } from "../lib/api";
  import { clusterHealth } from "../lib/health";
  import { parseRoute } from "../lib/route";
  import type { ClusterStore } from "../lib/state.svelte";
  import NodeDetail from "../routes/NodeDetail.svelte";
  import Nodes from "../routes/Nodes.svelte";
  import Overview from "../routes/Overview.svelte";
  import Settings from "../routes/Settings.svelte";

  let {
    clients,
    store,
    onsessionend,
  }: { clients: Clients; store: ClusterStore; onsessionend: (note: string) => void } = $props();

  let hash = $state(location.hash);
  onMount(() => {
    const follow = (): void => {
      hash = location.hash;
    };
    addEventListener("hashchange", follow);
    return () => removeEventListener("hashchange", follow);
  });

  const route = $derived(parseRoute(hash));
  const health = $derived(clusterHealth(store));

  let loggingOut = $state(false);
  let logoutError = $state<string | null>(null);

  async function logout(): Promise<void> {
    loggingOut = true;
    logoutError = null;
    try {
      await clients.auth.logout({});
      onsessionend("You are logged out.");
    } catch (err) {
      logoutError = errorText(err);
    } finally {
      loggingOut = false;
    }
  }
</script>

<div class="frame">
  <header class="top">
    <span class="brand">Homestead</span>
    <span class="status" class:healthy={health.healthy} role="status" aria-label="Cluster status">
      <span class="dot" aria-hidden="true"></span>{health.text}
    </span>
    <button type="button" class="logout" disabled={loggingOut} onclick={logout}>Log out</button>
  </header>

  <nav class="side" aria-label="Areas">
    <a href="#/" aria-current={route.page === "overview" ? "page" : undefined}>Overview</a>
    <a href="#/nodes" aria-current={route.page === "nodes" || route.page === "node" ? "page" : undefined}>Nodes</a>
    <a href="#/settings" aria-current={route.page === "settings" ? "page" : undefined}>Settings</a>
  </nav>

  <main class="page">
    {#if !store.live}<p class="notice">Live updates paused; reconnecting…</p>{/if}
    {#if store.error}<p class="error" role="alert"><bdi>{store.error}</bdi></p>{/if}
    {#if logoutError}<p class="error" role="alert"><bdi>{logoutError}</bdi></p>{/if}

    {#if route.page === "overview"}
      <Overview {store} nodes={clients.nodes} />
    {:else if route.page === "nodes"}
      <Nodes {store} heading="h1" />
    {:else if route.page === "node"}
      {#key route.id}
        <NodeDetail {store} nodes={clients.nodes} id={route.id} />
      {/key}
    {:else if route.page === "settings"}
      <Settings {clients} {onsessionend} />
    {:else}
      <h1>No such page</h1>
      <p>Nothing is at <bdi>{route.hash}</bdi>. <a href="#/">Go to the overview.</a></p>
    {/if}
  </main>
</div>

<style>
  .frame {
    display: grid;
    grid-template-columns: 11rem minmax(0, 1fr);
    grid-template-rows: auto 1fr;
    grid-template-areas:
      "top top"
      "side page";
    min-height: 100vh;
  }

  .top {
    grid-area: top;
    display: flex;
    align-items: center;
    gap: 1rem;
    padding: 0.6rem 1rem;
    background: var(--surface);
    border-bottom: 1px solid var(--border);
  }

  .brand {
    width: 10rem;
    font-weight: 700;
    font-size: 1.125rem;
  }

  .status {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    margin-left: auto;
    color: var(--warn-text);
    font-weight: 600;
  }

  .status.healthy {
    color: var(--ok);
  }

  .status .dot {
    flex: none;
    width: 0.6rem;
    height: 0.6rem;
    border-radius: 50%;
    background: currentColor;
  }

  .side {
    grid-area: side;
    display: flex;
    flex-direction: column;
    gap: 0.125rem;
    padding: 1rem 0.5rem;
    border-right: 1px solid var(--border);
  }

  .side a {
    padding: 0.4rem 0.75rem;
    border-radius: var(--radius);
    color: var(--text);
    text-decoration: none;
  }

  .side a:hover {
    background: var(--hover);
  }

  .side a[aria-current="page"] {
    background: var(--hover);
    font-weight: 600;
  }

  .page {
    grid-area: page;
    box-sizing: border-box;
    width: 100%;
    max-width: 64rem;
    padding: 1rem 1.5rem 3rem;
  }

  @media (max-width: 700px) {
    .frame {
      grid-template-columns: minmax(0, 1fr);
      grid-template-rows: auto auto 1fr;
      grid-template-areas:
        "top"
        "side"
        "page";
    }

    .top {
      flex-wrap: wrap;
      gap: 0.5rem;
    }

    .brand {
      width: auto;
    }

    .status {
      order: 3;
      flex-basis: 100%;
      margin-left: 0;
    }

    .logout {
      margin-left: auto;
    }

    .side {
      flex-direction: row;
      overflow-x: auto;
      padding: 0.25rem 0.5rem;
      border-right: none;
      border-bottom: 1px solid var(--border);
    }

    .page {
      padding: 1rem;
    }
  }
</style>
