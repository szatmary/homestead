<!-- Sets a secret's value (public.proto, SecretsService.Set): one typed, sent
     exactly as typed, or a file's bytes. It says which containers use the
     secret, and when each gets the value: a node starts a container again as
     soon as one of its secrets has a new value, and those on its network with
     it; starts none of them while the secret has no value; and gives a stopped
     one its values as it starts. The value is nowhere but here and in the
     call, and goes with the dialog. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { SecretsService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { SET_SECRET } from "../lib/outcomes";
  import { secretValueProblem } from "../lib/rules";
  import type { HeldWorkload } from "../lib/workloads.svelte";
  import CallDialog from "./CallDialog.svelte";

  let {
    secret,
    noValue,
    users,
    starting,
    secrets,
    onclose,
    onset,
  }: {
    secret: string;
    // The secret is known to have no value yet.
    noValue: boolean;
    // The containers that use it.
    users: readonly HeldWorkload[];
    // Those the new value starts again, or lets start (startedWith).
    starting: readonly HeldWorkload[];
    secrets: Client<typeof SecretsService>;
    onclose: () => void;
    onset: () => void;
  } = $props();

  const uid = $props.id();
  const call = new Call(SET_SECRET);
  let frame: ReturnType<typeof CallDialog>;
  let fileInput: HTMLInputElement;
  // The value is the file's if one is chosen, and the typed one otherwise:
  // typing takes the file away, and choosing a file the typed value.
  let typed = $state("");
  let file = $state.raw<File | undefined>(undefined);

  const names = (of: readonly HeldWorkload[]): string => of.map((w) => w.name).join(", ");
  const stopped = $derived(names(users.filter((w) => w.stopped)));

  // Refuses text of several lines, pasted or dropped: the box would drop its
  // line breaks, and the value sent would not be the one given.
  function refuseLines(event: Event, given: DataTransfer | null): void {
    if (given === null) throw new Error(`SetSecretDialog: a ${event.type} event with no data`);
    if (!/[\r\n]/.test(given.getData("text/plain"))) return;
    event.preventDefault();
    call.error = "Several lines: choose a file";
  }

  function typing(): void {
    call.error = null;
    file = undefined;
    fileInput.value = "";
  }

  function chosen(): void {
    call.error = null;
    file = fileInput.files?.[0];
    if (file !== undefined) typed = "";
  }

  async function bytesOf(from: File): Promise<Uint8Array> {
    try {
      return new Uint8Array(await from.arrayBuffer());
    } catch (err) {
      throw new Error(`Can't read ${from.name}: ${err instanceof Error ? err.message : String(err)}`, { cause: err });
    }
  }

  function submit(event: SubmitEvent): void {
    event.preventDefault();
    const from = file;
    const value = new TextEncoder().encode(typed);
    const problem = secretValueProblem(from === undefined ? value.length : from.size);
    if (problem !== null) {
      call.error = problem;
      return;
    }
    void call.run(
      async () => secrets.set({ name: secret, value: from === undefined ? value : await bytesOf(from) }),
      () => {
        frame.close();
        onset();
      },
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Set <bdi>{secret}</bdi>{/snippet}

  {#if users.length > 1}<p>Used by <bdi>{names(users)}</bdi></p>{/if}
  {#if starting.length > 0}
    <p>{#if noValue}<bdi>{names(starting)}</bdi> can't start without it{:else}Restarts <bdi>{names(starting)}</bdi> at once{/if}</p>
  {/if}
  {#if stopped !== ""}<p><bdi>{stopped}</bdi> gets it when started</p>{/if}
  <form id="{uid}-form" onsubmit={submit} novalidate>
    <label for="{uid}-value">Value</label>
    <input
      id="{uid}-value"
      type="password"
      autocomplete="new-password"
      disabled={call.running}
      bind:value={typed}
      oninput={typing}
      onpaste={(event) => refuseLines(event, event.clipboardData)}
      ondrop={(event) => refuseLines(event, event.dataTransfer)}
    />
    <label for="{uid}-file">Or a file</label>
    <input id="{uid}-file" type="file" disabled={call.running} bind:this={fileInput} onchange={chosen} />
    <p class="hint">At most 64 KiB</p>
  </form>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="submit" form="{uid}-form" class="primary" disabled={call.running}>
      {call.running ? "Setting…" : "Set"}
    </button>
  {/snippet}
</CallDialog>
