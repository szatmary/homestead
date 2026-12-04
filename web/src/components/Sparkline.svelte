<!-- A small line of recent values, from 0 to max, the oldest at the left. -->
<script lang="ts">
  let {
    values,
    max = 100,
    height = 24,
    label,
  }: { values: readonly number[]; max?: number; height?: number; label: string } = $props();

  const WIDTH = 100;

  const points = $derived.by(() => {
    if (!(max > 0)) throw new Error(`Sparkline "${label}": max is ${max}; it must be above 0`);
    const step = WIDTH / Math.max(values.length - 1, 1);
    return values.map((v, i) => `${(i * step).toFixed(2)},${(height - (v / max) * height).toFixed(2)}`).join(" ");
  });
</script>

<svg
  class="sparkline"
  viewBox="0 0 {WIDTH} {height}"
  preserveAspectRatio="none"
  style:height="{height}px"
  role="img"
  aria-label={label}
>
  <polyline {points} />
</svg>

<style>
  .sparkline {
    display: block;
    width: 100%;
    overflow: visible;
  }

  polyline {
    fill: none;
    stroke: var(--accent);
    stroke-width: 1.5;
    stroke-linejoin: round;
    vector-effect: non-scaling-stroke;
  }
</style>
