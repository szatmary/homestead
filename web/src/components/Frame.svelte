<!-- The page's frame: while the cluster has no password, the red banner
     that says so; a header with the one cluster status and a log-out button;
     a sidebar of the areas that exist; and the page the hash names. -->
<script lang="ts">
  import { onMount } from "svelte";
  import type { Clients } from "../lib/api";
  import { Call, type FirstPassword, type Session } from "../lib/call.svelte";
  import { clusterHealth } from "../lib/health";
  import { setGuardLeaving, type LeaveGuard } from "../lib/leaving";
  import { parseRoute } from "../lib/route";
  import OpenBanner from "./OpenBanner.svelte";
  import type { ClusterStore } from "../lib/state.svelte";
  import type { WorkloadsStore } from "../lib/workloads.svelte";
  import Doctor from "../routes/Doctor.svelte";
  import Image from "../routes/Image.svelte";
  import Images from "../routes/Images.svelte";
  import NodeDetail from "../routes/NodeDetail.svelte";
  import NewWorkload from "../routes/NewWorkload.svelte";
  import Nodes from "../routes/Nodes.svelte";
  import Overview from "../routes/Overview.svelte";
  import Settings from "../routes/Settings.svelte";
  import Storage from "../routes/Storage.svelte";
  import Workload from "../routes/Workload.svelte";
  import Workloads from "../routes/Workloads.svelte";

  let {
    clients,
    store,
    workloads,
    open,
    firstPassword,
    session,
  }: {
    clients: Clients;
    // Has had its first snapshot: App shows the Frame only once it has, so
    // no page reads the nodes before they arrive.
    store: ClusterStore;
    workloads: WorkloadsStore;
    // No admin password is set: every call is allowed with no session.
    open: boolean;
    firstPassword: FirstPassword;
    session: Session;
  } = $props();

  let hash = $state(location.hash);
  // The guard of the page showing, if it holds work that leaving would lose
  // (lib/leaving.ts).
  let guard: LeaveGuard | null = null;
  setGuardLeaving((g) => {
    guard = g;
    return () => {
      if (guard === g) guard = null;
    };
  });
  onMount(() => {
    // A hashchange fires after the change, so the hash may be back already,
    // or have moved on to what Frame follows: then there is nothing to ask.
    // When the page's guard says to stay, the hash that names the page comes
    // back, with no new entry in the history.
    const follow = (): void => {
      if (location.hash === hash) return;
      if (guard !== null && !guard()) {
        history.replaceState(history.state, "", hash);
        return;
      }
      hash = location.hash;
    };
    addEventListener("hashchange", follow);
    return () => removeEventListener("hashchange", follow);
  });

  const route = $derived(parseRoute(hash));
  // The Containers area: the list, a container's page, and the new
  // container's.
  const inWorkloads = $derived(
    route.page === "workloads" || route.page === "workload" || route.page === "workload-new",
  );
  const health = $derived(clusterHealth(store, workloads.view));

  const logoutCall = new Call();

  // App shows Login once the session ends (Session.end).
  function logout(): void {
    void logoutCall.run(
      () => session.end("You are logged out.", () => clients.auth.logout({})),
      () => {},
    );
  }
</script>

<div class="frame">
  {#if open}
    <div class="open">
      <OpenBanner setup={clients.setup} {firstPassword} />
    </div>
  {/if}
  <header class="top">
    <span class="brand">Homestead</span>
    <span class="status" class:healthy={health.healthy} role="status" aria-label="Cluster status">
      <span class="dot" aria-hidden="true"></span>{health.text}
    </span>
    {#if !open}
      <button type="button" class="logout" disabled={logoutCall.running || session.ending} onclick={logout}>Log out</button>
    {/if}
  </header>

  <nav class="side" aria-label="Areas">
    <a href="#/" aria-current={route.page === "overview" ? "page" : undefined}>Overview</a>
    <a href="#/nodes" aria-current={route.page === "nodes" || route.page === "node" ? "page" : undefined}>Nodes</a>
    <a href="#/containers" aria-current={inWorkloads ? "page" : undefined}>Containers</a>
    <a href="#/images" aria-current={route.page === "images" || route.page === "image" ? "page" : undefined}>Images</a>
    <a href="#/storage" aria-current={route.page === "storage" ? "page" : undefined}>Storage</a>
    <a href="#/doctor" aria-current={route.page === "doctor" ? "page" : undefined}>Doctor</a>
    <a href="#/settings" aria-current={route.page === "settings" ? "page" : undefined}>Settings</a>
  </nav>

  <main class="page">
    {#if !store.live}<p class="notice">Live updates paused; reconnecting…</p>{/if}
    <!-- Before the first view, the container screens say they are loading. -->
    {#if workloads.view !== undefined && !workloads.live}
      <p class="notice">Live updates of containers paused; reconnecting…</p>
    {/if}
    {#if store.error}<p class="error" role="alert"><bdi>{store.error}</bdi></p>{/if}
    {#if workloads.error}<p class="error" role="alert"><bdi>{workloads.error}</bdi></p>{/if}
    {#if logoutCall.error}<p class="error" role="alert"><bdi>{logoutCall.error}</bdi></p>{/if}

    {#if route.page === "overview"}
      <Overview {store} nodes={clients.nodes} view={workloads.view} />
    {:else if route.page === "nodes"}
      <Nodes {store} />
    {:else if route.page === "node"}
      {#key route.id}
        <NodeDetail {store} nodes={clients.nodes} id={route.id} />
      {/key}
    {:else if route.page === "workloads"}
      <Workloads view={workloads.view} />
    {:else if route.page === "workload"}
      {#key route.name}
        <Workload view={workloads.view} workloads={clients.workloads} secrets={clients.secrets} {store} name={route.name} />
      {/key}
    {:else if route.page === "workload-new"}
      <NewWorkload view={workloads.view} workloads={clients.workloads} secrets={clients.secrets} {store} />
    {:else if route.page === "images"}
      <Images images={clients.images} />
    {:else if route.page === "image"}
      {#key route.repository}
        <Image images={clients.images} recipes={clients.recipes} repository={route.repository} />
      {/key}
    {:else if route.page === "storage"}
      <Storage view={workloads.view} {store} networkFolders={clients.networkFolders} />
    {:else if route.page === "doctor"}
      <Doctor {store} images={clients.images} />
    {:else if route.page === "settings"}
      <Settings {clients} {open} {session} />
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
    grid-template-rows: auto auto 1fr;
    grid-template-areas:
      "open open"
      "top top"
      "side page";
    min-height: 100vh;
  }

  .open {
    grid-area: open;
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
      grid-template-rows: auto auto auto 1fr;
      grid-template-areas:
        "open"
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
