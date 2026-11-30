<script lang="ts">
	import { listBuilds, type BuildManifest } from '$lib/api/client';
	import Eyebrow from '$lib/components/Eyebrow.svelte';
	import Metric from '$lib/components/Metric.svelte';
	import PageHeader from '$lib/components/PageHeader.svelte';
	import Panel from '$lib/components/Panel.svelte';
	import SectionHeading from '$lib/components/SectionHeading.svelte';
	import Spinner from '$lib/components/Spinner.svelte';
	import { formatClock } from '$lib/format';
	import { every } from '$lib/monitor/poll';
	import { server } from '$lib/state/server.svelte';
	import { externalMeta } from './view';

	const PROBE_MS = 2000;

	let build = $state.raw<BuildManifest | null>(null);

	const issue = $derived(server.status?.install_issue);

	// The build is listed once llama-gui has probed it, which it retries until it works.
	$effect(() => {
		if (build) return;
		return every(PROBE_MS, async (signal) => {
			const out = await listBuilds().catch(() => null);
			if (out && !signal.aborted) build = out.builds[0] ?? null;
		});
	});
</script>

<PageHeader title="Builds" subtitle="Which llama.cpp you run, and where it comes from" />

<Panel padding="24px" gap={18} aria-labelledby="ext-h">
	<SectionHeading
		id="ext-h"
		title="EXTERNAL BUILD"
		subtitle="Provided outside llama-gui, such as by a Nix package"
	/>
	{#if build}
		<div class="version">
			<span class="label">Running</span>
			<Metric value={build.tag} size={40} />
			<span class="meta">{externalMeta(build, server.state)}</span>
		</div>
		<div class="field">
			<Eyebrow>DIRECTORY</Eyebrow>
			<span class="meta">{build.path}</span>
		</div>
		{#if build.probe.devices?.length}
			<div class="field">
				<Eyebrow>DEVICES</Eyebrow>
				<ul class="devices">
					{#each build.probe.devices as d (d)}<li class="meta">{d}</li>{/each}
				</ul>
			</div>
		{/if}
	{:else if issue}
		<span class="error" role="alert">
			llama-gui cannot use this build yet: {issue.error}. It tries again at
			{formatClock(issue.retry_at)}.
		</span>
	{:else}
		<span class="reading" role="status"><Spinner size={10} />Probing the build…</span>
	{/if}
	<span class="note">
		LLAMA_GUI_LLAMA_DIR points at this build, so llama-gui does not install, switch or update
		builds. Change the build where it comes from, then restart llama-gui.
	</span>
</Panel>

<style>
	.version,
	.field {
		display: flex;
		flex-direction: column;
		gap: var(--space-2);
		min-width: 0;
	}

	.field {
		gap: var(--space-6);
	}

	.label {
		font-size: var(--fs-12);
		color: var(--fg-muted);
	}

	.meta {
		font-family: var(--font-mono);
		font-size: var(--fs-11);
		color: var(--fg-muted);
		overflow-wrap: anywhere;
	}

	.devices {
		display: flex;
		flex-direction: column;
		gap: var(--space-2);
		margin: 0;
		padding: 0;
		list-style: none;
	}

	.note {
		font-size: var(--fs-12);
		color: var(--fg-muted);
	}

	.reading {
		display: inline-flex;
		align-items: center;
		gap: var(--space-8);
		font-family: var(--font-mono);
		font-size: var(--fs-11);
		color: var(--color-decode);
	}

	.error {
		font-size: var(--fs-12);
		color: var(--color-error-soft);
		overflow-wrap: anywhere;
	}
</style>
