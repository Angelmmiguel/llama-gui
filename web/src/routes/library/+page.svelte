<script lang="ts">
	import { untrack } from 'svelte';
	import { resolve } from '$app/paths';
	import {
		ApiError,
		cancelDownload,
		deleteLocalModel,
		getHardware,
		getLibraryDisk,
		getLibraryLocal,
		getLibraryRepo,
		getLibraryRepoMTP,
		getLibrarySuggestions,
		listDownloads,
		loadModel,
		searchLibrary,
		startDownload,
		unloadModel,
		type DownloadJob,
		type Hardware,
		type LibraryDisk,
		type LibraryHardware,
		type LibrarySuggestion,
		type LocalModel,
		type RepoRow
	} from '$lib/api/client';
	import Band from '$lib/components/Band.svelte';
	import Button from '$lib/components/Button.svelte';
	import Columns from '$lib/components/Columns.svelte';
	import EmptyState from '$lib/components/EmptyState.svelte';
	import Eyebrow from '$lib/components/Eyebrow.svelte';
	import Legend from '$lib/components/Legend.svelte';
	import PageHeader from '$lib/components/PageHeader.svelte';
	import ScrollX from '$lib/components/ScrollX.svelte';
	import Panel from '$lib/components/Panel.svelte';
	import SearchField from '$lib/components/SearchField.svelte';
	import SectionHeading from '$lib/components/SectionHeading.svelte';
	import Segmented from '$lib/components/Segmented.svelte';
	import Spinner from '$lib/components/Spinner.svelte';
	import StackedBar from '$lib/components/StackedBar.svelte';
	import Tag from '$lib/components/Tag.svelte';
	import TextLink from '$lib/components/TextLink.svelte';
	import ToggleChip from '$lib/components/ToggleChip.svelte';
	import { tones } from '$lib/components/tones';
	import { formatBytes } from '$lib/format';
	import { errorText, every } from '$lib/monitor/poll';
	import { playground as chat } from '$lib/state/playground.svelte';
	import DownloadsPanel from './DownloadsPanel.svelte';
	import FitBar from './FitBar.svelte';
	import JobPanel from './JobPanel.svelte';
	import ModelRow from './ModelRow.svelte';
	import {
		bestForFit,
		countFits,
		fitMatches,
		fitOptions,
		localGroups,
		matchesFit,
		noFitHint,
		contextLabel,
		CTX_OPTIONS,
		displayTags,
		downloadState,
		filterOptions,
		fitScale,
		fitTotal,
		headroomLabel,
		fitKey,
		hubKey,
		hubProblem,
		isActive,
		isHostOnly,
		jobView,
		loadView,
		localModelFor,
		trackedJob,
		KV_OPTIONS,
		localAction,
		looksLikeRepo,
		machineLabel,
		matchesFilter,
		matchesLocal,
		nativeContext,
		paramsLabel,
		repoDescription,
		repoHint,
		serverFilter,
		verdictColor,
		verdictLabel,
		type FitFilter,
		type ListFilter
	} from './view';

	const DEFAULT_CTX = 32768;
	const DEFAULT_KV = 'f16';
	const LOCAL_POLL_MS = 5000;
	const JOBS_POLL_MS = 1500;
	const FIT_DEBOUNCE_MS = 250;
	const QUERY_DEBOUNCE_MS = 400;
	const LOOKUPS_AT_ONCE = 3;
	// A quick answer just moves the bars: only a slow one earns the skeleton.
	const SKELETON_AFTER_MS = 200;
	const FRESH_MS = 4000;

	const WHY: Record<string, string> = {
		largest_dense: 'LARGEST DENSE MODEL THAT FITS',
		fast_long_context: 'FAST AT LONG CONTEXT',
		most_capable_offload: 'MOST CAPABLE WITH OFFLOAD'
	};

	let tab = $state<'local' | 'hub'>('local');
	let fitFilter = $state<FitFilter>('gpu');
	let query = $state('');
	let filter = $state<ListFilter>('all');
	let ctx = $state<number>(DEFAULT_CTX);
	let kv = $state<string>(DEFAULT_KV);

	// What requests use: these follow the controls after a pause.
	let appliedCtx = $state<number>(DEFAULT_CTX);
	let appliedKv = $state<string>(DEFAULT_KV);
	let appliedQuery = $state('');

	let detected = $state<Hardware | null>(null);
	let machine = $state<LibraryHardware | null>(null);
	let local = $state<LocalModel[] | null>(null);
	let localError = $state('');
	let suggestions = $state<LibrarySuggestion[] | null>(null);
	let suggestionsError = $state('');
	let suggestionsSlow = $state(false);
	let suggestionsFresh = $state(false);
	let tracked = $state.raw<ReadonlySet<string>>(new Set());
	let hub = $state.raw<{ source: string; results: RepoRow[]; next: string } | null>(null);
	let hubLoadingMore = $state(false);
	let filesVersion = $state(0);
	// Per repo and variant, as read from the headers.
	let mtp = $state<Record<string, Record<string, string>>>({});
	let hubError = $state('');
	let hubLoading = $state(false);
	// The search and filter the list on screen answers, to tell when it is out of date.
	let hubAnswered = $state<string | null>(null);
	// Rows of a plain search, as each one's lookup comes back.
	let lookups = $state<Record<string, RepoRow>>({});
	let lookupErrors = $state<Record<string, string>>({});
	// The fit each lookup was judged at. Only the lookups' effect reads it, untracked.
	const lookedUpAt: Record<string, string> = {};
	let jobs = $state<DownloadJob[]>([]);
	let disk = $state<LibraryDisk | null>(null);
	let diskError = $state('');

	let expanded = $state<{ hub?: string | null }>({});
	let busy = $state<Record<string, boolean>>({});
	let notice = $state<{ text: string; failed: boolean } | null>(null);
	let confirming = $state<string | null>(null);

	const scale = $derived(fitScale(machine));
	const hostOnly = $derived(isHostOnly(machine));
	const ctxLabel = $derived(contextLabel(appliedCtx).toUpperCase());
	const fitQuery = $derived({ ctx: appliedCtx, kv: appliedKv });
	const apiFilter = $derived(serverFilter(filter));
	// From the first keystroke, not just once the request goes out after the typing pause. A change
	// of context also refetches, but that only updates the fit of the rows already on screen.
	const searching = $derived(hubAnswered !== hubKey(query.trim(), apiFilter));

	const localRows = $derived((local ?? []).filter((m) => matchesLocal(m, query)));
	const typedRows = $derived(
		(hub?.results ?? []).map((r) => lookups[r.repo] ?? r).filter((r) => matchesFilter(r, filter))
	);
	const fitCounts = $derived(countFits(typedRows));
	const hubRows = $derived(typedRows.filter((r) => matchesFit(r, fitFilter)));
	const loadedCount = $derived(
		(local ?? []).filter((m) => m.status === 'loaded' || m.status === 'sleeping').length
	);
	const openHub = $derived(expanded.hub ?? null);

	const listTitle = $derived.by(() => {
		if (tab === 'hub' && searching) {
			return query.trim()
				? `HUGGING FACE · SEARCHING FOR “${query.trim().toUpperCase()}”…`
				: 'HUGGING FACE · LOADING…';
		}
		if (hub?.source === 'catalog')
			return `HUGGING FACE · STARTER CATALOG · ${hubRows.length} MODELS`;
		const n = hubRows.length;
		if (hub?.next) return `HUGGING FACE · GGUF REPOS · TOP ${n} · MORE AVAILABLE`;
		return `HUGGING FACE · GGUF REPOS · ${n} RESULT${n === 1 ? '' : 'S'}`;
	});

	const legend = $derived([
		{ label: 'Weights', color: tones.weights },
		{ label: 'KV cache', color: tones.cached },
		{ label: 'Compute', color: tones.compute },
		...(scale ? [{ label: scale.label, color: tones.primary, shape: 'marker' as const }] : [])
	]);

	const diskParts = $derived.by(() => {
		if (!disk || disk.total_bytes <= 0) return null;
		const other = Math.max(0, disk.total_bytes - disk.free_bytes - disk.gguf_bytes);
		return {
			segments: [
				{ value: (disk.gguf_bytes / disk.total_bytes) * 100, color: tones.decode },
				{ value: (other / disk.total_bytes) * 100, color: tones.compute }
			],
			items: [
				{ label: 'GGUF models', color: tones.decode, value: formatBytes(disk.gguf_bytes) },
				{ label: 'Other files', color: tones.compute, value: formatBytes(other) },
				{ label: 'Free', shape: 'plain' as const, value: formatBytes(disk.free_bytes) }
			]
		};
	});

	$effect(() => {
		const nextCtx = ctx;
		const nextKv = kv;
		const timer = setTimeout(() => {
			appliedCtx = nextCtx;
			appliedKv = nextKv;
		}, FIT_DEBOUNCE_MS);
		return () => clearTimeout(timer);
	});

	$effect(() => {
		const next = query.trim();
		const timer = setTimeout(() => (appliedQuery = next), QUERY_DEBOUNCE_MS);
		return () => clearTimeout(timer);
	});

	async function fetchLocal(params: { ctx: number; kv: string }, signal?: AbortSignal) {
		try {
			const res = await getLibraryLocal(params, signal);
			if (signal?.aborted) return;
			local = res.models;
			machine = res.hardware;
			localError = '';
		} catch (e) {
			if (!signal?.aborted) localError = errorText(e);
		}
	}

	async function fetchDisk() {
		try {
			disk = await getLibraryDisk();
			diskError = '';
		} catch (e) {
			diskError = errorText(e);
		}
	}

	$effect(() => {
		const params = fitQuery;
		return every(LOCAL_POLL_MS, (signal) => fetchLocal(params, signal));
	});

	$effect(() => {
		void getHardware().then(
			(h) => (detected = h),
			() => {}
		);
		void fetchDisk();
	});

	$effect(() => {
		if (tab !== 'hub') return;
		const params = fitQuery;
		void filesVersion;
		const controller = new AbortController();
		suggestionsError = '';
		suggestionsFresh = false;
		const slow = setTimeout(() => (suggestionsSlow = true), SKELETON_AFTER_MS);
		let fresh: ReturnType<typeof setTimeout> | undefined;
		getLibrarySuggestions(params, controller.signal).then(
			(res) => {
				clearTimeout(slow);
				suggestions = res.suggestions;
				suggestionsError = '';
				suggestionsSlow = false;
				suggestionsFresh = true;
				fresh = setTimeout(() => (suggestionsFresh = false), FRESH_MS);
			},
			(e: unknown) => {
				clearTimeout(slow);
				if (controller.signal.aborted) return;
				suggestionsSlow = false;
				suggestionsError = errorText(e);
			}
		);
		return () => {
			clearTimeout(slow);
			clearTimeout(fresh);
			controller.abort();
		};
	});

	$effect(() => {
		if (tab !== 'hub') return;
		void filesVersion;
		const params = { ...fitQuery, q: appliedQuery, filter: apiFilter };
		const key = hubKey(appliedQuery, apiFilter);
		const controller = new AbortController();
		hubLoading = true;
		searchLibrary(params, controller.signal)
			.then(
				(res) => {
					hub = { source: res.source, results: res.results, next: res.next_cursor ?? '' };
					hubError = '';
					hubAnswered = key;
				},
				(e: unknown) => {
					if (controller.signal.aborted) return;
					hub = null;
					hubError = errorText(e);
					hubAnswered = key;
				}
			)
			.finally(() => {
				if (!controller.signal.aborted) hubLoading = false;
			});
		return () => controller.abort();
	});

	async function loadMoreHub() {
		const current = hub;
		if (!current?.next) return;
		hubLoadingMore = true;
		try {
			const res = await searchLibrary({
				...fitQuery,
				q: appliedQuery,
				filter: apiFilter,
				cursor: current.next
			});
			// A new search may have replaced the list meanwhile.
			if (hub !== current) return;
			const known = new Set(current.results.map((r) => r.repo));
			hub = {
				source: res.source,
				results: [...current.results, ...res.results.filter((r) => !known.has(r.repo))],
				next: res.next_cursor ?? ''
			};
		} catch (e) {
			hubError = errorText(e);
		} finally {
			hubLoadingMore = false;
		}
	}

	// This reads each quant's header, so it waits until someone opens the row.
	$effect(() => {
		const repo = openHub;
		if (tab !== 'hub' || !repo || untrack(() => mtp[repo])) return;
		const controller = new AbortController();
		getLibraryRepoMTP(repo, controller.signal).then(
			(res) => (mtp[repo] = res.variants),
			() => {
				// Without an answer the quants simply carry no tag, and opening the row asks again.
			}
		);
		return () => controller.abort();
	});

	// A plain search knows no files or sizes. Asking for each row a few at a time keeps the list
	// quick to appear and the hub's rate limit out of reach; the server caches what comes back.
	$effect(() => {
		const rows = hub?.source === 'search' ? hub.results : [];
		const params = fitQuery;
		const fit = fitKey(params);
		const controller = new AbortController();
		// Loading more must not ask again for the rows already answered, but another context or
		// cache type must: their fits were judged at the old one. They show it until then.
		const pending = untrack(() =>
			rows.map((r) => r.repo).filter((repo) => !lookups[repo] || lookedUpAt[repo] !== fit)
		);
		const worker = async () => {
			for (let repo = pending.shift(); repo !== undefined; repo = pending.shift()) {
				try {
					const res = await getLibraryRepo(repo, params, controller.signal);
					if (controller.signal.aborted) return;
					lookups[repo] = res.repo;
					lookedUpAt[repo] = fit;
				} catch (e) {
					if (controller.signal.aborted) return;
					lookupErrors[repo] = errorText(e);
					if (e instanceof ApiError && e.status === 429) {
						hubError = e.message;
						pending.length = 0;
					}
				}
			}
		};
		for (let i = 0; i < LOOKUPS_AT_ONCE; i++) void worker();
		return () => controller.abort();
	});

	$effect(() => {
		let known: Set<string> | null = null;
		return every(JOBS_POLL_MS, async (signal) => {
			try {
				const list = await listDownloads(signal);
				if (signal.aborted) return;
				jobs = list;
				track(list);
				const done = list.filter((j) => j.state === 'done').map((j) => j.id);
				if (known && done.some((id) => !known?.has(id))) filesChanged();
				known = new Set(done);
			} catch {
				// The next tick tries again, and the list keeps its last good state meanwhile.
			}
		});
	});

	/** Follows what is running now, so finished jobs from earlier visits don't fill the page. */
	function track(list: readonly DownloadJob[]) {
		const running = list.filter((j) => isActive(j) && !tracked.has(j.id));
		if (running.length > 0) tracked = new Set([...tracked, ...running.map((j) => j.id)]);
	}

	function forget(job: DownloadJob) {
		tracked = new Set([...tracked].filter((id) => id !== job.id));
	}

	/** What is on disk changed, so the rows saying so ask again. */
	function filesChanged() {
		filesVersion++;
		lookups = {};
		refreshFiles();
	}

	function refreshFiles() {
		void fetchLocal({ ctx: appliedCtx, kv: appliedKv });
		void fetchDisk();
	}

	function onQuery(value: string) {
		if (tab === 'local' && looksLikeRepo(value)) tab = 'hub';
	}

	async function act(key: string, work: () => Promise<unknown>, done?: string) {
		busy[key] = true;
		notice = null;
		try {
			await work();
			if (done) notice = { text: done, failed: false };
		} catch (e) {
			notice = { text: errorText(e), failed: true };
		} finally {
			delete busy[key];
		}
	}

	async function download(repo: string, files: readonly string[]) {
		await act(`dl:${repo}:${files[0]}`, () => startDownload(repo, files));
		try {
			jobs = await listDownloads();
			track(jobs);
		} catch {
			// The poll catches up.
		}
	}

	function cancel(job: DownloadJob) {
		void act(`job:${job.id}`, () => cancelDownload(job.id, true));
	}

	async function routerAction(m: LocalModel, kind: 'load' | 'unload', id: string) {
		await act(`model:${m.path}`, () => (kind === 'load' ? loadModel(id) : unloadModel(id)));
		refreshFiles();
	}

	async function removeModel(m: LocalModel) {
		confirming = null;
		await act(`delete:${m.path}`, () => deleteLocalModel(m.path), `Deleted ${m.path}.`);
		filesChanged();
	}

	const toggle = (id: string, open: boolean) => {
		expanded = { hub: open ? null : id };
	};
</script>

{#snippet search()}
	<SearchField
		label="Search models"
		bind:value={query}
		placeholder={tab === 'hub'
			? 'Search Hugging Face or paste a repo, e.g. unsloth/Qwen3.8-27B-GGUF'
			: 'Filter your models'}
		flex="1 1 auto"
		oninput={onQuery}
	/>
{/snippet}

{#snippet downloadButton(
	repo: string,
	files: readonly string[],
	label: string,
	size: 'sm' | 'ml',
	block: boolean,
	localPath: string | undefined
)}
	{@const state = downloadState(repo, files, jobs, localPath)}
	{@const model = localModelFor(localPath, local ?? [])}
	{#if state.kind === 'on-disk' && model}
		{@const action = localAction(model)}
		{#if action.kind === 'profile'}
			<Button
				variant="ghost"
				tone="accent"
				{size}
				{block}
				href={`${resolve('/profiles')}?new=${encodeURIComponent(action.path)}`}
				title="Create a profile, which is what makes this model loadable"
			>
				Create profile
			</Button>
		{:else if action.kind === 'load'}
			<Button
				variant="ghost"
				tone="accent"
				{size}
				{block}
				disabled={busy[`model:${model.path}`]}
				onclick={() => routerAction(model, 'load', action.id)}
			>
				Load
			</Button>
		{:else if action.kind === 'busy'}
			<Button variant="ghost" {size} {block} disabled>Loading</Button>
		{:else}
			<Button variant="ghost" {size} {block} href={resolve('/playground')}>
				Loaded ✓ · open Playground
			</Button>
		{/if}
	{:else if state.kind === 'active'}
		<Button variant="ghost" {size} {block} onclick={() => cancel(state.job)}>Cancel</Button>
	{:else}
		<Button
			variant="ghost"
			tone={size === 'sm' ? 'accent' : undefined}
			{size}
			{block}
			disabled={busy[`dl:${repo}:${files[0]}`]}
			onclick={() => download(repo, files)}
		>
			{label}
		</Button>
	{/if}
{/snippet}

{#snippet progress(
	repo: string,
	files: readonly string[],
	name: string,
	cancellable: boolean,
	localPath: string | undefined
)}
	{@const job = trackedJob(repo, files, jobs, tracked)}
	{@const model = localModelFor(localPath, local ?? [])}
	{#if model?.status === 'loading'}
		<JobPanel view={loadView(model)} label="Loading {name}" />
	{:else if job}
		<JobPanel view={jobView(job)} label="Downloading {name}">
			{#snippet actions()}
				{#if isActive(job)}
					{#if cancellable}
						<Button variant="ghost" size="xs" onclick={() => cancel(job)}>Cancel</Button>
					{/if}
				{:else}
					{#if job.state === 'done' && model}
						{@const action = localAction(model)}
						{#if action.kind === 'load'}
							<Button
								variant="primary"
								size="xs"
								onclick={() => {
									forget(job);
									void routerAction(model, 'load', action.id);
								}}
							>
								Load now
							</Button>
						{:else if action.kind === 'profile'}
							<Button
								variant="primary"
								size="xs"
								href={`${resolve('/profiles')}?new=${encodeURIComponent(action.path)}`}
							>
								Create profile
							</Button>
						{/if}
					{/if}
					<Button variant="ghost" size="xs" onclick={() => forget(job)}>Dismiss</Button>
				{/if}
			{/snippet}
		</JobPanel>
	{/if}
{/snippet}

{#snippet alert(text: string)}
	<p class="alert" role="alert">{text}</p>
{/snippet}

{#snippet loading(text: string)}
	<p class="loading"><Spinner size={10} />{text}</p>
{/snippet}

{#snippet variantHeader()}
	<div class="variant variant-head" aria-hidden="true">
		<span>QUANT</span><span>FILE</span><span>MEMORY AT {ctxLabel}</span><span>VERDICT</span><span
		></span>
	</div>
{/snippet}

{#snippet localRow(m: LocalModel)}
	{@const action = localAction(m)}
	{@const up = m.status === 'loaded' || m.status === 'sleeping'}
	<div class="local-row">
		<div class="local-name">
			<span class="local-title">
				<span
					class="dot"
					style:background={up ? tones.ok : m.status === 'loading' ? tones.decode : tones.compute}
				></span>
				<span class="name ellipsis">{m.name}</span>
				{#if m.metadata?.mtp_layers}<Tag tone="soft">MTP</Tag>{/if}
				{#if m.metadata?.decision_type}<Tag tone="soft">Decision</Tag>{/if}
			</span>
			<span class="mono dim ellipsis tiny">{m.path}</span>
		</div>
		<span class="local-specs">
			<span>{m.quant || 'unknown'}</span>
			<span class="dim tiny">{formatBytes(m.size_bytes)} · {paramsLabel(m.metadata)}</span>
		</span>
		<span class="local-profile">
			{#if m.profile}
				<TextLink href={resolve('/profiles')}>{m.profile.alias}</TextLink>
			{:else}
				<span class="dim">no profile yet</span>
			{/if}
			<span class="dim tiny">{up ? m.status : m.status === 'loading' ? 'loading' : 'on disk'}</span>
		</span>
		<span class="local-actions">
			{#if m.status === 'loaded' && m.router_id}
				<Button
					variant="ghost"
					size="sm"
					tone="accent"
					href={resolve('/playground')}
					onclick={() => (chat.model = m.router_id ?? '')}
				>
					Chat
				</Button>
			{/if}
			{#if action.kind === 'profile'}
				<Button
					variant="ghost"
					tone="accent"
					size="sm"
					href={`${resolve('/profiles')}?new=${encodeURIComponent(action.path)}`}
					title="Create a profile, which is what makes this model loadable"
				>
					Load
				</Button>
			{:else if action.kind === 'busy'}
				<Button variant="ghost" size="sm" disabled>{action.label}</Button>
			{:else}
				<Button
					variant="ghost"
					tone={action.kind === 'load' ? 'accent' : 'muted'}
					size="sm"
					disabled={busy[`model:${m.path}`]}
					onclick={() => routerAction(m, action.kind === 'load' ? 'load' : 'unload', action.id)}
				>
					{action.kind === 'load' ? 'Load' : 'Unload'}
				</Button>
			{/if}
			<button
				type="button"
				class="trash"
				aria-label="Delete {m.name} from disk"
				disabled={up || m.status === 'loading'}
				title={up ? 'Unload it first' : undefined}
				onclick={() => (confirming = m.path)}
			>
				<svg
					aria-hidden="true"
					width="14"
					height="14"
					viewBox="0 0 24 24"
					fill="none"
					stroke="currentColor"
					stroke-width="2"
					stroke-linecap="round"
					stroke-linejoin="round"
					><path d="M4 7h16M10 11v6M14 11v6M6 7l1 13h10l1-13M9 7V4h6v3"></path></svg
				>
			</button>
		</span>
		{#if m.status === 'loading'}
			<JobPanel view={loadView(m)} label="Loading {m.name}" />
		{/if}
		{#if confirming === m.path}
			<div class="confirm">
				<span class="hint" role="alert">
					Delete {m.path} from disk{m.profile
						? `, leaving the profile ${m.profile.alias} without a model`
						: ''}? This can't be undone.
				</span>
				<span class="foot-actions">
					<Button
						variant="danger"
						size="sm"
						disabled={busy[`delete:${m.path}`]}
						onclick={() => removeModel(m)}
					>
						Delete model
					</Button>
					<Button variant="ghost" size="sm" onclick={() => (confirming = null)}>Keep</Button>
				</span>
			</div>
		{/if}
	</div>
{/snippet}

{#snippet hubRow(r: RepoRow)}
	{@const open = openHub === r.repo}
	{@const best = bestForFit(r, fitFilter)}
	<ModelRow
		name={r.name}
		source={r.repo}
		onDisk={r.variants?.some((v) => v.local_path)}
		tags={displayTags(r.tags, r.metadata)}
		params={paramsLabel(r.metadata)}
		context={nativeContext(r.metadata) ||
			(r.downloads ? `${r.downloads.toLocaleString('en-US')} downloads` : undefined)}
		{open}
		ontoggle={() => toggle(r.repo, open)}
	>
		{#snippet fit()}
			{#if best}
				<FitBar fit={best.fit} {scale} prefix={best.quant} />
			{:else if lookupErrors[r.repo]}
				<span class="dim small">Can't check this one</span>
			{:else if r.variants}
				<span class="dim small">No GGUF files</span>
			{:else}
				<span class="dim small"><Spinner size={10} /> Checking</span>
			{/if}
		{/snippet}
		<p class="description">{repoDescription(r)}</p>
		{#if lookupErrors[r.repo]}
			{@render alert(lookupErrors[r.repo])}
		{:else if !r.variants}
			{@render loading('Reading the repository')}
		{:else if r.variants.length === 0}
			<EmptyState title="No GGUF files in this repository" />
		{:else}
			{#if r.metadata_error}
				<p class="hint">
					Sizes only, as the file's header could not be read: {r.metadata_error}
				</p>
			{/if}
			{@render variantHeader()}
			{#each r.variants as v (v.id)}
				<div class={['variant', { unmatched: !fitMatches(v.fit, fitFilter) }]}>
					<span class="quant">
						{v.quant}{v.shards > 1 ? ` × ${v.shards}` : ''}
						{#if mtp[r.repo]?.[v.id] === 'heads'}<Tag>MTP</Tag>{/if}
						{#if mtp[r.repo]?.[v.id] === 'companion'}<Tag>MTP companion</Tag>
						{:else if v.companion}<Tag>Companion</Tag>{/if}
					</span>
					<span class="dim">{formatBytes(v.size_bytes)}</span>
					<span class="variant-bar"><FitBar fit={v.fit} {scale} bare /></span>
					<span style:color={verdictColor(v.fit)}>{verdictLabel(v.fit)} · {fitTotal(v.fit)}</span>
					<span class="variant-action">
						{@render downloadButton(r.repo, v.download_files, 'Download', 'sm', true, v.local_path)}
					</span>
					{@render progress(r.repo, v.download_files, `${r.name} ${v.quant}`, false, v.local_path)}
				</div>
			{/each}
			<span class="hint">{repoHint(r, disk?.path ?? '')}</span>
			{#if fitFilter !== 'any' && r.variants.some((v) => !fitMatches(v.fit, fitFilter))}
				<span class="hint">Dimmed quants don't match the fit filter.</span>
			{/if}
			{#if Object.values(mtp[r.repo] ?? {}).some((m) => m === 'heads' || m === 'companion')}
				<span class="hint">
					MTP speeds up generation: add --spec-type draft-mtp to a profile's extra arguments. Tags
					come from each file's header, as names often leave it out.
				</span>
			{/if}
		{/if}
	</ModelRow>
{/snippet}

<PageHeader
	title="Library"
	subtitle={tab === 'hub'
		? 'Every GGUF on Hugging Face, checked against your hardware before you download'
		: `Models stored in ${disk?.path ?? 'the models directory'} on this machine`}
/>

<div class="views" role="tablist" aria-label="Library view">
	<button
		type="button"
		role="tab"
		class={['view', { on: tab === 'local' }]}
		aria-selected={tab === 'local'}
		onclick={() => (tab = 'local')}
	>
		<span class="view-name">
			<svg
				aria-hidden="true"
				width="16"
				height="16"
				viewBox="0 0 24 24"
				fill="none"
				stroke="currentColor"
				stroke-width="1.8"
				stroke-linecap="round"
				stroke-linejoin="round"><path d="M3 5h18v11H3zM8 20h8M12 16v4"></path></svg
			>
			My machine
			{#if local}<span class="view-count">{local.length}</span>{/if}
		</span>
		<span class="view-note">
			{#if local}{loadedCount} loaded · {local.length - loadedCount} on disk{:else}Reading the
				models directory{/if}
		</span>
	</button>
	<button
		type="button"
		role="tab"
		class={['view', { on: tab === 'hub' }]}
		aria-selected={tab === 'hub'}
		onclick={() => (tab = 'hub')}
	>
		<span class="view-name">
			<svg
				aria-hidden="true"
				width="16"
				height="16"
				viewBox="0 0 24 24"
				fill="none"
				stroke="currentColor"
				stroke-width="1.8"
				stroke-linecap="round"
				stroke-linejoin="round"
				><path
					d="M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18zM3.6 9h16.8M3.6 15h16.8M12 3a14 14 0 0 1 0 18M12 3a14 14 0 0 0 0 18"
				></path></svg
			>
			Explore Hugging Face
		</span>
		<span class="view-note"
			>{hostOnly
				? 'Find GGUF models that fit your RAM'
				: 'Find GGUF models that fit your GPUs'}</span
		>
	</button>
</div>

<div class="search-row">{@render search()}</div>

{#if notice}
	<p class={['notice', { failed: notice.failed }]} role={notice.failed ? 'alert' : 'status'}>
		{notice.text}
	</p>
{/if}

{#if tab === 'local'}
	{#if localError}{@render alert(localError)}{/if}
	{#if local === null}
		{#if !localError}{@render loading('Reading the models directory')}{/if}
	{:else if local.length === 0}
		<section class="no-models rise" aria-labelledby="em-h">
			<svg
				aria-hidden="true"
				width="40"
				height="40"
				viewBox="0 0 24 24"
				fill="none"
				stroke="currentColor"
				stroke-width="1.4"
				stroke-linecap="round"
				stroke-linejoin="round"
				><path
					d="M21 16V8a2 2 0 0 0-1-1.7l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.7l7 4a2 2 0 0 0 2 0l7-4a2 2 0 0 0 1-1.7z"
				></path><path d="M3.3 7 12 12l8.7-5M12 22V12"></path></svg
			>
			<h2 id="em-h">No models on this machine yet</h2>
			<p>
				Explore Hugging Face to find a GGUF model. We'll show which ones fit, and anything you
				download lands here in <code>{disk?.path ?? 'the models directory'}</code>. You can also put
				a .gguf file there yourself.
			</p>
			<Button variant="primary" size="xl" onclick={() => (tab = 'hub')}>Explore Hugging Face</Button
			>
		</section>
	{:else}
		<Columns>
			<Panel flex="3 1 760px" gap={12} aria-label="Models on this machine">
				{#if localRows.length === 0}
					<EmptyState title={`No local model matches “${query.trim()}”`} />
				{/if}
				<ScrollX minWidth={720}>
					{#each localGroups(localRows) as group (group.title)}
						<h2 class="group-title">{group.title}</h2>
						{#each group.rows as m (m.path)}
							{@render localRow(m)}
						{/each}
					{/each}
				</ScrollX>
				<div class="explore-cta">
					<span
						>Looking for something new? Explore checks every model against your hardware first.</span
					>
					<Button variant="ghost" size="md" tone="accent" onclick={() => (tab = 'hub')}>
						Explore Hugging Face →
					</Button>
				</div>
			</Panel>
			<aside class="side">
				<Panel aria-labelledby="dk-h" gap={12}>
					<SectionHeading title={`DISK · ${disk?.path ?? 'MODELS'}`} id="dk-h" />
					{#if diskError}
						{@render alert(diskError)}
					{:else if diskParts}
						<StackedBar segments={diskParts.segments} label="Disk use" />
						<Legend items={diskParts.items} stack />
					{:else}
						{@render loading('Measuring')}
					{/if}
				</Panel>

				<DownloadsPanel {jobs} oncancel={cancel} />
			</aside>
		</Columns>
	{/if}
{:else}
	<Panel aria-label="Fit estimate settings" row padding="14px 20px" gap={12} class="fit-settings">
		<div class="machine">
			<svg
				aria-hidden="true"
				width="18"
				height="18"
				viewBox="0 0 24 24"
				fill="none"
				stroke="currentColor"
				stroke-width="1.8"
				stroke-linecap="round"
				stroke-linejoin="round"
			>
				<rect x="3" y="6" width="18" height="12" rx="2"></rect>
				<path d="M7 10h4v4H7zM15 10h2M15 14h2M7 3v3M17 3v3M7 18v3M17 18v3"></path>
			</svg>
			<div class="machine-text">
				<span>Estimating fit for <span class="mono">{machineLabel(detected, machine)}</span></span>
				<span class="dim small">
					Weights + KV cache at your context size + compute buffers. {headroomLabel(machine)}
				</span>
			</div>
		</div>
		<div class="fit-controls">
			<span class="control">
				<span class="dim small">Context</span>
				<Segmented label="Context size" surface="ground" bind:value={ctx} options={CTX_OPTIONS} />
			</span>
			<span class="control">
				<span class="dim small">KV cache</span>
				<Segmented label="KV cache type" surface="ground" bind:value={kv} options={KV_OPTIONS} />
			</span>
		</div>
	</Panel>

	<section aria-labelledby="sg-h" class="suggestions">
		<SectionHeading
			title={`SUGGESTED FOR THIS MACHINE AT ${ctxLabel} CONTEXT`}
			id="sg-h"
			align="baseline"
		>
			{#snippet actions()}
				{#if !suggestions || suggestionsSlow}
					<span class="status checking">
						<Spinner size={10} />Checking the starter catalog at {ctxLabel} · {appliedKv}…
					</span>
				{:else if suggestionsFresh}
					<span class="status fresh">Updated just now</span>
				{:else}
					<span class="dim small">Updates when you change context or KV cache type</span>
				{/if}
			{/snippet}
		</SectionHeading>
		{#if suggestionsError}
			{@render alert(hubProblem(suggestionsError))}
		{:else if !suggestions || suggestionsSlow}
			<div aria-busy="true" aria-label="Finding suggestions">
				<Band layout="grid" min={300}>
					{#each [0, 0.15, 0.3] as delay (delay)}
						<div class="card skeleton" style:--delay="{delay}s">
							<span class="shimmer" style:height="10px" style:width="52%"></span>
							<span class="shimmer" style:height="18px" style:width="72%"></span>
							<span class="shimmer" style:height="11px" style:width="44%"></span>
							<span class="shimmer" style:height="12px"></span>
							<span class="shimmer" style:height="34px"></span>
							<span class="shimmer push" style:height="38px"></span>
						</div>
					{/each}
				</Band>
			</div>
		{:else if suggestions.length === 0}
			<Panel>
				<EmptyState
					title="Nothing in the starter catalog fits at this context"
					detail="Try a shorter context or a smaller KV cache type, or search for a smaller model."
				/>
			</Panel>
		{:else}
			<Band layout="grid" min={300}>
				{#each suggestions as s, i (s.category)}
					<article class="card rise" style:animation-delay="{i * 90}ms">
						<Eyebrow color={tones.decode}>{WHY[s.category] ?? s.category.toUpperCase()}</Eyebrow>
						<div class="card-title">
							<h3>{s.name}</h3>
							<span class="mono dim">{s.quant} · {paramsLabel(s.metadata)}</span>
						</div>
						<FitBar fit={s.fit} {scale} height={12} />
						<p class="description">{s.note}</p>
						<div class="card-action">
							{@render progress(s.repo, s.download_files, s.name, true, s.local_path)}
							{#if !trackedJob(s.repo, s.download_files, jobs, tracked) && localModelFor(s.local_path, local ?? [])?.status !== 'loading'}
								{@render downloadButton(
									s.repo,
									s.download_files,
									`Download ${s.quant} · ${formatBytes(s.download_bytes)}`,
									'ml',
									true,
									s.local_path
								)}
							{/if}
						</div>
					</article>
				{/each}
			</Band>
		{/if}
	</section>

	<Columns>
		<Panel aria-labelledby="ml-h" flex="3 1 760px" gap={12}>
			<SectionHeading title={listTitle} id="ml-h">
				{#snippet actions()}
					<Legend items={legend} gap={12} />
				{/snippet}
			</SectionHeading>

			<div class="filter-row">
				<span class="control">
					<span class="dim small">Fit</span>
					<span class="fit-group" role="group" aria-label="Filter by fit">
						{#each fitOptions(hostOnly) as option (option.value)}
							<button
								type="button"
								class={['fit-option', { on: fitFilter === option.value }]}
								aria-pressed={fitFilter === option.value}
								onclick={() => (fitFilter = option.value)}
							>
								<span class="fit-dot" style:background={option.color}></span>
								{option.label}
								<span class="fit-count">{fitCounts[option.value]}</span>
							</button>
						{/each}
					</span>
				</span>
				<div class="filters">
					{#each filterOptions() as option (option.value)}
						<ToggleChip
							variant="pill"
							pressed={filter === option.value}
							onclick={() => (filter = option.value)}
						>
							{option.label}
						</ToggleChip>
					{/each}
				</div>
			</div>
			{#if hubError}
				{@render alert(hubProblem(hubError))}
			{/if}
			{#if searching}
				<div class="rows" aria-busy="true" aria-label="Searching Hugging Face">
					{#each [0, 0.15, 0.3, 0.45, 0.6] as delay (delay)}
						<div class="row-skeleton" style:--delay="{delay}s">
							<span class="stack">
								<span class="shimmer" style:height="14px" style:width="62%"></span>
								<span class="shimmer" style:height="10px" style:width="44%"></span>
							</span>
							<span class="stack">
								<span class="shimmer" style:height="11px" style:width="70%"></span>
								<span class="shimmer" style:height="10px" style:width="46%"></span>
							</span>
							<span class="stack">
								<span class="shimmer" style:height="10px"></span>
								<span class="shimmer" style:height="10px" style:width="54%"></span>
							</span>
						</div>
					{/each}
				</div>
			{:else if hubRows.length > 0}
				<div class="rows">
					{#each hubRows as r (r.repo)}
						{@render hubRow(r)}
					{/each}
				</div>
				{#if hub?.next}
					<Button
						variant="ghost"
						size="sm"
						tone="muted"
						disabled={hubLoadingMore}
						onclick={loadMoreHub}
					>
						{hubLoadingMore ? 'Loading…' : 'Load more'}
					</Button>
				{/if}
			{:else if hubLoading}
				{@render loading('Asking Hugging Face')}
			{:else if hubError}
				<EmptyState title="Nothing to show from Hugging Face right now">
					{#snippet actions()}
						<Button variant="ghost" size="sm" onclick={() => (tab = 'local')}>
							Show this machine
						</Button>
					{/snippet}
				</EmptyState>
			{:else if (hub?.results.length ?? 0) > 0}
				<EmptyState
					title="No models match these filters"
					detail={noFitHint(fitFilter, filter, ctxLabel, hostOnly)}
				/>
			{:else}
				<EmptyState
					title={appliedQuery ? `Nothing matches “${appliedQuery}”` : 'Nothing to show'}
					detail={filter === 'all'
						? 'Try other words, or paste a repository such as user/repo.'
						: 'Try another filter, or All.'}
				/>
			{/if}
		</Panel>

		<aside class="side">
			<Panel aria-labelledby="hw-h" gap={10}>
				<SectionHeading title="HOW TO READ THE VERDICTS" id="hw-h" />
				<div class="verdicts">
					{#if hostOnly}
						<span>
							<span style:color={tones.ok}>Fits in RAM</span>: everything runs from system memory on
							the CPU, with the headroom left over.
						</span>
						<span>
							<span style:color={tones.errorSoft}>Too large</span>: won't fit in RAM at this
							context.
						</span>
					{:else}
						<span>
							<span style:color={tones.ok}>Fits on GPU</span>: everything on the GPUs. Fastest.
						</span>
						<span>
							<span style:color={tones.warn}>Partial offload</span>: some layers, or MoE experts
							with
							<code>--n-cpu-moe</code>, run from system RAM. Works, but slower.
						</span>
						<span>
							<span style:color={tones.errorSoft}>Too large</span>: won't fit in VRAM and RAM
							together at this context.
						</span>
					{/if}
				</div>
			</Panel>
			<DownloadsPanel {jobs} oncancel={cancel} note="Finished downloads appear under My machine." />
		</aside>
	</Columns>
{/if}

<style>
	.search-row {
		display: flex;
	}

	.views {
		display: flex;
		flex-wrap: wrap;
		border-bottom: 1px solid var(--border-panel);
	}

	.view {
		display: flex;
		flex-direction: column;
		align-items: flex-start;
		gap: var(--space-4);
		min-height: 64px;
		padding: var(--space-10) var(--space-20) var(--space-12);
		margin-bottom: -1px;
		background: transparent;
		border: none;
		border-bottom: 2px solid transparent;
		color: var(--fg-tertiary);
		text-align: left;
		cursor: pointer;
	}

	.view.on {
		color: var(--fg-bright);
		border-bottom-color: var(--color-decode);
	}

	.view-name {
		display: flex;
		align-items: center;
		gap: var(--space-8);
		font-size: 15px;
		font-weight: 500;
	}

	.view-count {
		font-family: var(--font-mono);
		font-size: var(--fs-11);
		color: var(--fg-muted);
	}

	.view-note {
		font-size: var(--fs-12);
		font-weight: 400;
		color: var(--fg-muted);
	}

	.no-models {
		display: flex;
		flex-direction: column;
		align-items: center;
		gap: 14px;
		padding: 56px var(--space-24);
		background: var(--bg-panel);
		border: 1px dashed var(--border-ghost);
		border-radius: var(--radius-7);
		color: var(--color-compute);
		text-align: center;
	}

	.no-models h2 {
		margin: 0;
		font-size: var(--fs-20, 20px);
		font-weight: 600;
		color: var(--fg-primary);
	}

	.no-models p {
		margin: 0;
		max-width: 460px;
		font-size: var(--fs-14);
		line-height: 1.6;
		color: var(--fg-tertiary);
		overflow-wrap: anywhere;
	}

	.group-title {
		margin: 0;
		padding: var(--space-16) 0 var(--space-10);
		font-family: var(--font-mono);
		font-size: var(--fs-11);
		font-weight: 500;
		letter-spacing: var(--tracking-caps);
		color: var(--fg-muted);
	}

	.local-row {
		display: grid;
		grid-template-columns: minmax(0, 1.7fr) 130px 170px 220px;
		align-items: center;
		gap: var(--space-8) var(--space-16);
		padding: var(--space-12) 0;
		border-top: 1px solid var(--border-row);
	}

	.local-name,
	.local-specs,
	.local-profile {
		display: flex;
		flex-direction: column;
		gap: 2px;
		min-width: 0;
		font-size: var(--fs-12);
	}

	.local-name {
		gap: var(--space-4);
	}

	.local-specs {
		font-family: var(--font-mono);
	}

	.local-title {
		display: flex;
		align-items: center;
		gap: var(--space-8);
		min-width: 0;
		font-size: var(--fs-14);
	}

	.dot {
		flex: none;
		width: 8px;
		height: 8px;
		border-radius: var(--radius-round);
	}

	.name {
		font-weight: 500;
	}

	.tiny {
		font-size: var(--fs-11);
	}

	.local-actions {
		display: flex;
		justify-content: flex-end;
		align-items: center;
		gap: var(--space-6);
	}

	.trash {
		display: flex;
		align-items: center;
		justify-content: center;
		width: 32px;
		min-height: 32px;
		border: 1px solid var(--border-ghost);
		border-radius: var(--radius-4);
		background: transparent;
		color: var(--fg-muted);
		cursor: pointer;
	}

	.trash:disabled {
		opacity: 0.4;
		cursor: not-allowed;
	}

	.confirm {
		grid-column: 1 / -1;
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		justify-content: space-between;
		gap: var(--space-8);
	}

	.explore-cta {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		justify-content: space-between;
		gap: var(--space-10);
		padding: 14px var(--space-16);
		background: var(--bg-inset);
		border: 1px solid var(--border-panel);
		border-radius: var(--radius-6);
		font-size: var(--fs-13);
		color: var(--fg-tertiary);
	}

	.filter-row {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--space-10) var(--space-16);
		padding-bottom: var(--space-4);
	}

	.fit-group {
		display: flex;
		flex-wrap: wrap;
		gap: 2px;
		padding: 3px;
		background: var(--bg-ground);
		border: 1px solid var(--border-panel);
		border-radius: var(--radius-5);
	}

	.fit-option {
		display: flex;
		align-items: center;
		gap: var(--space-6);
		min-height: 30px;
		padding: 0 var(--space-10);
		border: none;
		border-radius: var(--radius-4);
		background: transparent;
		color: var(--fg-tertiary);
		font-size: var(--fs-12);
		cursor: pointer;
	}

	.fit-option.on {
		background: var(--bg-segment-on);
		color: var(--fg-bright);
	}

	.fit-dot {
		width: 7px;
		height: 7px;
		border-radius: var(--radius-round);
	}

	.fit-count {
		font-family: var(--font-mono);
		font-size: var(--fs-11);
		color: var(--fg-muted);
	}

	.unmatched {
		opacity: 0.4;
	}

	:global(.fit-settings) {
		align-items: center;
		justify-content: space-between;
	}

	.machine {
		display: flex;
		align-items: center;
		gap: var(--space-14);
		color: var(--fg-muted);
		min-width: 0;
	}

	.machine svg {
		flex: none;
	}

	.machine-text {
		display: flex;
		flex-direction: column;
		gap: var(--space-2);
		font-size: var(--fs-13);
		color: var(--fg-primary);
		min-width: 0;
	}

	.mono {
		font-family: var(--font-mono);
	}

	.dim {
		color: var(--fg-muted);
	}

	.small {
		font-size: var(--fs-12);
	}

	.fit-controls {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--space-14);
	}

	.control {
		display: flex;
		align-items: center;
		gap: var(--space-8);
	}

	.suggestions {
		display: flex;
		flex-direction: column;
		gap: var(--space-10);
	}

	.status {
		display: inline-flex;
		align-items: center;
		gap: var(--space-8);
		font-family: var(--font-mono);
		font-size: var(--fs-11);
	}

	.checking {
		color: var(--color-decode);
	}

	.fresh {
		color: var(--color-ok);
	}

	.push {
		margin-top: auto;
	}

	.row-skeleton {
		display: grid;
		grid-template-columns: minmax(0, 1.6fr) minmax(0, 1fr) minmax(160px, 1fr);
		align-items: center;
		gap: var(--space-16);
		padding: 14px var(--space-4);
		border-top: 1px solid var(--border-row);
	}

	.stack {
		display: flex;
		flex-direction: column;
		gap: var(--space-8);
		min-width: 0;
	}

	.card {
		min-height: 246px;
		box-sizing: border-box;
		background: var(--bg-panel);
		padding: var(--space-18) var(--space-20);
		display: flex;
		flex-direction: column;
		gap: var(--space-12);
		min-width: 0;
	}

	.card-title {
		display: flex;
		flex-direction: column;
		gap: var(--space-4);
		font-size: var(--fs-12);
	}

	h3 {
		margin: 0;
		font-size: var(--fs-16);
		font-weight: 600;
		overflow-wrap: anywhere;
	}

	.card-action {
		margin-top: auto;
	}

	.description {
		margin: 0;
		font-size: var(--fs-13);
		line-height: 1.5;
		color: var(--fg-tertiary);
	}

	.filters {
		display: flex;
		flex-wrap: wrap;
		gap: var(--space-6);
	}

	.rows {
		display: flex;
		flex-direction: column;
	}

	.variant {
		display: grid;
		grid-template-columns: 170px 70px minmax(0, 1fr) 230px 110px;
		align-items: center;
		gap: var(--space-14);
		font-family: var(--font-mono);
		font-size: var(--fs-12);
	}

	.quant {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--space-4) var(--space-6);
	}

	.variant-head {
		font-size: var(--fs-10);
		letter-spacing: 0.06em;
		color: var(--fg-faint);
	}

	.foot-actions {
		display: flex;
		gap: var(--space-8);
	}

	.hint {
		font-size: var(--fs-12);
		color: var(--fg-muted);
		margin: 0;
	}

	.hint :global(a) {
		font-size: var(--fs-12);
	}

	.side {
		flex: 1 1 320px;
		min-width: 0;
		display: flex;
		flex-direction: column;
		gap: var(--space-16);
	}

	.verdicts {
		display: flex;
		flex-direction: column;
		gap: var(--space-10);
		font-size: var(--fs-13);
		line-height: 1.5;
		color: var(--fg-tertiary);
	}

	code {
		font-family: var(--font-mono);
	}

	.notice {
		margin: 0;
		font-size: var(--fs-13);
		color: var(--fg-secondary);
	}

	.failed {
		color: var(--color-error-soft);
	}

	.alert {
		margin: 0;
		padding: var(--space-10) var(--space-14);
		font-size: var(--fs-13);
		line-height: 1.5;
		color: var(--color-warn);
		background: var(--tint-warn);
		border: 1px solid var(--border-panel);
		border-radius: 8px;
	}

	.loading {
		margin: 0;
		display: flex;
		align-items: center;
		gap: var(--space-8);
		font-size: var(--fs-13);
		color: var(--fg-muted);
	}

	@media (max-width: 720px) {
		.machine {
			align-items: flex-start;
		}

		.variant-head {
			display: none;
		}

		.variant {
			grid-template-columns: minmax(0, 1fr) auto;
			gap: var(--space-6) var(--space-10);
			padding-block: var(--space-6);
			border-top: 1px solid var(--border-row);
		}

		.variant-bar,
		.variant-action {
			grid-column: 1 / -1;
		}

		.variant > :nth-child(4) {
			grid-column: 1 / -1;
		}
	}
</style>
