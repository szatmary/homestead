<!-- The cluster's two CAs (public.proto, ClusterService.Info): the cluster
     CA's fingerprint, the cluster's identity that `homestead status` shows
     and `homestead login` asks the user to confirm; and the web CA
     certificate, which browsers trust once a user installs it. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import type { ClusterService, ClusterServiceInfoResponse } from "../../gen/homestead/v1/public_pb";
  import { errorText } from "../../lib/outcomes";

  let { cluster }: { cluster: Client<typeof ClusterService> } = $props();

  const uid = $props.id();
  let info = $state.raw<ClusterServiceInfoResponse | null>(null);
  let error = $state<string | null>(null);

  onMount(async () => {
    try {
      info = await cluster.info({});
    } catch (err) {
      error = errorText(err);
    }
  });

  function certificateHref(pem: string): string {
    return `data:application/x-x509-ca-cert;charset=utf-8,${encodeURIComponent(pem)}`;
  }
</script>

<section class="page-section" aria-labelledby="{uid}-title">
  <h2 id="{uid}-title">Certificates</h2>
  {#if error}
    <p class="error" role="alert"><bdi>{error}</bdi></p>
  {:else if info === null}
    <p class="notice">Loading…</p>
  {:else}
    <h3>Cluster CA fingerprint</h3>
    <p>
      The cluster's identity. <code>homestead status</code> shows the same, and <code>homestead login</code> asks you to
      confirm it.
    </p>
    <p class="fingerprint"><code>{info.caFingerprint}</code></p>

    <h3>Web CA certificate</h3>
    <p>
      <a href={certificateHref(info.webCaCertPem)} download="homestead-web-ca.crt">Download the web CA certificate</a>
    </p>
    <p class="hint">
      It signs the certificates that browsers see. Install it on your devices, and their browsers open the cluster's
      pages without a warning. It is not the cluster CA, so its fingerprint differs from the one above.
    </p>
  {/if}
</section>

<style>
  h3 {
    margin: 1rem 0 0.25rem;
    font-size: 1rem;
  }

  .fingerprint {
    padding: 0.5rem 0.75rem;
    background: var(--hover);
    border-radius: var(--radius);
    overflow-wrap: anywhere;
  }
</style>
