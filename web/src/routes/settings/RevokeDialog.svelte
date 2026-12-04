<!-- Asks before revoking an API token, which breaks whatever uses it at once
     (public.proto, TokenService.Revoke). -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import CallDialog from "../../components/CallDialog.svelte";
  import type { TokenService } from "../../gen/homestead/v1/public_pb";
  import { Call } from "../../lib/call.svelte";
  import { TOKEN_REVOKE } from "../../lib/outcomes";

  let {
    token,
    tokens,
    onclose,
    onrevoked,
  }: {
    token: { id: string; name: string };
    tokens: Client<typeof TokenService>;
    onclose: () => void;
    onrevoked: () => void;
  } = $props();

  const call = new Call(TOKEN_REVOKE);
  let frame: ReturnType<typeof CallDialog>;

  function revoke(): void {
    void call.run(
      () => tokens.revoke({ id: token.id }),
      () => {
        frame.close();
        onrevoked();
      },
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Revoke <bdi>{token.name}</bdi>?{/snippet}

  <p>A script or tool that calls the API with this token is refused from then on. This cannot be undone.</p>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="danger" disabled={call.running} onclick={revoke}>
      {call.running ? "Revoking…" : "Revoke"}
    </button>
  {/snippet}
</CallDialog>
