<script lang="ts">
	import { server } from '$lib/state/server.svelte';
	import ExternalBuild from './ExternalBuild.svelte';
	import ManagedBuilds from './ManagedBuilds.svelte';
</script>

<!-- The server says which it is, also before an external build has been probed. Until it
     answers nothing is shown, so that an external build never asks GitHub for releases. -->
{#if server.status?.external_build}
	<ExternalBuild />
{:else if server.status || server.unreachable}
	<ManagedBuilds />
{/if}
