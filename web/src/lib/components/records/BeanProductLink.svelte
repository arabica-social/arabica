<script lang="ts">
  import Icon from "../Icon.svelte";
  import { safeWebsiteURL } from "#lib/utils/format.js";

  let { url, class: className }: { url: string; class: string } = $props();
  let href = $derived(safeWebsiteURL(url));
  let hostname = $derived(href ? new URL(href).hostname : "");
</script>

{#if href}
  <div class={className}>
    <a
      {href}
      target="_blank"
      rel="noopener noreferrer"
      class="inline-flex items-center gap-1 text-secondary hover:text-primary"
    >
      <Icon name="link" class="w-3 h-3 shrink-0 text-muted" />
      <span class="underline underline-offset-2">{hostname}</span>
    </a>
  </div>
{/if}

<style>
  a {
    max-width: 100%;
  }

  span {
    overflow-wrap: anywhere;
  }
</style>
