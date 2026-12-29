<!-- A container's whole file, folded, with a link that saves it as
     <name>.container, which `homestead workload add` takes; and the lines of
     it that Homestead ignores. -->
<script lang="ts">
  import { problemText } from "../lib/format";
  import type { HeldWorkload } from "../lib/workloads.svelte";

  let { workload }: { workload: HeldWorkload } = $props();

  const uid = $props.id();
  const fileName = $derived(`${workload.name}.container`);
  const href = $derived(`data:application/octet-stream;charset=utf-8,${encodeURIComponent(workload.file)}`);
</script>

<section class="page-section" aria-labelledby="{uid}-title">
  <div class="head">
    <h2 id="{uid}-title">File</h2>
    <a class="button" {href} download={fileName} aria-label="Download {fileName}">Download</a>
  </div>
  <details>
    <summary><bdi>{fileName}</bdi></summary>
    <pre><bdi>{workload.file}</bdi></pre>
  </details>
  {#if workload.ignored.length > 0}
    <p class="hint" id="{uid}-ignored">Homestead ignores these lines:</p>
    <ul aria-labelledby="{uid}-ignored">
      {#each workload.ignored as note}<li><bdi>{problemText(note)}</bdi></li>{/each}
    </ul>
  {/if}
</section>

<style>
  .head {
    display: flex;
    align-items: center;
    gap: 1rem;
    margin-bottom: 0.5rem;
  }

  h2 {
    margin: 0;
    font-size: 1.125rem;
  }

  summary {
    cursor: pointer;
  }

  pre {
    margin: 0.5rem 0 0;
    padding: 0.75rem;
    overflow-x: auto;
    font-family: var(--mono);
    font-size: 0.875rem;
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: var(--radius);
  }

  ul {
    margin: 0.25rem 0 0;
    padding-left: 1.25rem;
  }
</style>
