<!-- The old images in one place, a node or the registry, on the Doctor:
     closed until asked for, each with its size and a Delete, and one Delete
     for all. -->
<script lang="ts" module>
  import type { Timestamp } from "@bufbuild/protobuf/wkt";

  export interface OldImageRow {
    key: string; // tells it from the others
    name: string;
    sizeBytes: bigint;
    time: Timestamp | undefined;
  }
</script>

<script lang="ts">
  import { bytes, dateTime } from "../lib/format";
  import ImageName from "./ImageName.svelte";
  import DeleteOldImagesDialog from "./DeleteOldImagesDialog.svelte";

  let {
    rows,
    from,
    note,
    remove,
    onchange,
  }: {
    rows: OldImageRow[];
    from: string; // where they are
    note: string; // what deleting costs
    remove: (rows: OldImageRow[]) => Promise<unknown>;
    onchange: () => void; // some may have been deleted
  } = $props();

  let asking = $state.raw<OldImageRow[] | null>(null);
  // Images share layers, so together they take this at most.
  const total = $derived(rows.reduce((sum, r) => sum + r.sizeBytes, 0n));
</script>

<details>
  <summary>
    {rows.length} old {rows.length === 1 ? "image" : "images"}, {rows.length === 1 ? "" : "up to "}{bytes(total)}
  </summary>
  <table>
    <tbody>
      {#each rows as row (row.key)}
        <tr>
          <td><ImageName image={row.name} /></td>
          <td class="fixed">{bytes(row.sizeBytes)}</td>
          <td class="fixed hint">{#if row.time}{dateTime(row.time)}{/if}</td>
          <td class="action">
            <button type="button" class="danger" aria-label="Delete {row.name} from {from}" onclick={() => (asking = [row])}>
              Delete
            </button>
          </td>
        </tr>
      {/each}
    </tbody>
  </table>
  {#if rows.length > 1}
    <p class="action">
      <button type="button" class="danger" aria-label="Delete all old images from {from}" onclick={() => (asking = rows)}>
        Delete all
      </button>
    </p>
  {/if}
</details>

{#if asking !== null}
  {@const asked = asking}
  <DeleteOldImagesDialog
    names={asked.map((r) => r.name)}
    {from}
    {note}
    remove={() => remove(asked)}
    onclose={() => {
      asking = null;
      onchange();
    }}
  />
{/if}

<style>
  details {
    padding: 0.4rem 0;
    border-top: 1px solid var(--border);
  }

  summary {
    cursor: pointer;
  }

  table {
    width: 100%;
    border-collapse: collapse;
  }

  td {
    padding: 0.3rem 0.5rem 0.3rem 0;
    overflow-wrap: anywhere;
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

  .action {
    text-align: right;
    white-space: nowrap;
  }
</style>
