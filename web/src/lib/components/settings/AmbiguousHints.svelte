<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<!-- Under a choice of devices: the services several phones have, and what makes them available. -->
<script lang="ts">
  import type { CandidateDevice } from '../../api/types.ts';
  import { m } from '../../i18n.ts';
  import { isolate } from '../../untrusted.ts';

  let { devices }: { devices: readonly CandidateDevice[] } = $props();
</script>

{#if devices.length > 0}
  <ul role="list">
    {#each devices as device (device.service)}<li>{m.set_device_candidate_ambiguous({ service: isolate(device.service) })}</li>{/each}
  </ul>
{/if}

<style>
  ul {
    display: flex;
    flex-direction: column;
    gap: var(--hm-space-1);
    margin: 0;
    padding: 0;
    list-style: none;
    font-size: var(--hm-font-size-xs);
    color: var(--hm-color-text-muted);
    overflow-wrap: anywhere;
  }
</style>
