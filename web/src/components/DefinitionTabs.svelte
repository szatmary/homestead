<!-- A container's definition on Form and File tabs, over one panel: read-only
     on the container's page, and editable in the editor. The parent shows
     the selected tab's content, and decides what a switch does. -->
<script module lang="ts">
  // A definition's two tabs.
  export type Tab = "form" | "file";
</script>

<script lang="ts">
  import type { Snippet } from "svelte";

  let { selected, onselect, children }: { selected: Tab; onselect: (tab: Tab) => void; children: Snippet } = $props();

  const uid = $props.id();
</script>

<div role="tablist" aria-label="Definition">
  <button
    type="button"
    role="tab"
    id="{uid}-form"
    aria-selected={selected === "form"}
    aria-controls="{uid}-panel"
    onclick={() => onselect("form")}>Form</button
  >
  <button
    type="button"
    role="tab"
    id="{uid}-file"
    aria-selected={selected === "file"}
    aria-controls="{uid}-panel"
    onclick={() => onselect("file")}>File</button
  >
</div>
<div role="tabpanel" id="{uid}-panel" aria-labelledby="{uid}-{selected}">
  {@render children()}
</div>

<style>
  [role="tablist"] {
    display: flex;
    gap: 0.25rem;
    margin-bottom: 0.5rem;
  }

  [role="tab"][aria-selected="true"] {
    background: var(--hover);
    font-weight: 600;
  }
</style>
