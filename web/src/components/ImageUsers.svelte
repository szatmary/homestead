<!-- The containers that use an image, on the Images tab: those whose image
     stands the same together, with how, and an Update for each that has a
     newer image. -->
<script lang="ts">
  import { ImageCheck_State } from "../gen/homestead/v1/records_pb";
  import { checkedLines, downloading, updateAvailable, type Line } from "../lib/imageupdates";
  import { workloadHref } from "../lib/route";
  import type { HeldView, HeldWorkload } from "../lib/workloads.svelte";

  let {
    image,
    names,
    older,
    checked,
    view,
    onupdate,
  }: {
    image: string;
    names: readonly string[]; // of the containers
    // Those of names on an older tag than image's: the check is of their own
    // tag, and "Up to date" beside a later one would mislead.
    older: readonly string[];
    // The tab's own check has answered. What an earlier one found may not be
    // so now, but for an update.
    checked: boolean;
    view: HeldView | undefined;
    onupdate: (name: string) => void;
  } = $props();

  interface Group {
    names: string[];
    lines: Line[];
    updates: string[]; // the containers with an update
  }

  function linesOf(w: HeldWorkload): Line[] {
    const { CURRENT, UNKNOWN } = ImageCheck_State;
    if (!checked) return checkedLines(w, [CURRENT, UNKNOWN]);
    return checkedLines(w, older.includes(w.name) ? [CURRENT] : []);
  }

  const groups = $derived.by((): Group[] => {
    const byLines = new Map<string, Group>();
    for (const name of names) {
      const w = view?.workloads.find((w) => w.name === name);
      const lines = w === undefined ? [] : linesOf(w);
      const key = JSON.stringify(lines);
      let group = byLines.get(key);
      if (group === undefined) {
        group = { names: [], lines, updates: [] };
        byLines.set(key, group);
      }
      group.names.push(name);
      if (w !== undefined && updateAvailable(w) && !downloading(w)) group.updates.push(name);
    }
    return [...byLines.values()];
  });
</script>

{#if groups.length > 0}
  <ul aria-label="{image} is used by">
    {#each groups as group (group.names[0])}
      <li>
        {#each group.names as name, i (name)}{#if i > 0}{", "}{/if}<a href={workloadHref(name)}>{name}</a>{/each}
        {#each group.lines as line}
          <p class:warn={line.warn}><bdi>{line.text}</bdi></p>
        {/each}
        {#if group.updates.length > 0}
          <div class="buttons">
            {#each group.updates as name (name)}
              <button type="button" onclick={() => onupdate(name)}>Update <bdi>{name}</bdi></button>
            {/each}
          </div>
        {/if}
      </li>
    {/each}
  </ul>
{/if}

<style>
  ul {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  li + li {
    margin-top: 0.5rem;
  }

  p {
    margin: 0.125rem 0;
    font-size: 0.875rem;
    color: var(--muted);
  }

  p.warn {
    color: var(--warn-text);
  }

  .buttons {
    display: flex;
    flex-wrap: wrap;
    gap: 0.25rem 0.5rem;
    margin: 0.25rem 0;
  }

  button {
    padding: 0.2rem 0.6rem;
    font-size: 0.875rem;
  }

  @media (max-width: 700px) {
    button {
      padding: 0.2rem 0.3rem;
    }
  }
</style>
