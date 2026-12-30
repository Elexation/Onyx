<script lang="ts">
	import { getPreviewUrl } from "#lib/preview.js";
	import type { FileInfo } from "#lib/types.ts";
	import { Button } from "#lib/components/ui/button/index.js";

	let {
		file,
		siblings,
		onnavigate,
		url,
	}: {
		file: FileInfo;
		siblings: FileInfo[];
		onnavigate: (file: FileInfo) => void;
		url?: string;
	} = $props();

	let failed = $state(false);
	let loading = $state(true);

	$effect(() => {
		file.path;
		failed = false;
		loading = true;
	});

	const currentIndex = $derived(siblings.findIndex((s) => s.path === file.path));

	const hasPrev = $derived(currentIndex > 0);
	const hasNext = $derived(currentIndex >= 0 && currentIndex < siblings.length - 1);

	function prev() {
		if (hasPrev) onnavigate(siblings[currentIndex - 1]);
	}

	function next() {
		if (hasNext) onnavigate(siblings[currentIndex + 1]);
	}

	function handleKeydown(e: KeyboardEvent) {
		// Alt+arrows are the browser's Back and Forward
		if (e.ctrlKey || e.metaKey || e.altKey) return;
		if (e.key === "ArrowLeft") {
			e.preventDefault();
			prev();
		} else if (e.key === "ArrowRight") {
			e.preventDefault();
			next();
		}
	}
</script>

<svelte:window onkeydown={handleKeydown} />

<div class="flex flex-1 flex-col items-center justify-center gap-4 overflow-hidden">
	<div class="flex max-h-full max-w-full flex-1 items-center justify-center overflow-hidden">
		{#if failed}
			<p class="text-[15px] text-muted-foreground">Unable to load image</p>
		{:else}
			{#if loading}
				<p class="absolute text-[15px] text-muted-foreground">Loading…</p>
			{/if}
			<img
				src={url ?? getPreviewUrl(file.path)}
				alt={file.name}
				class="max-h-full max-w-full object-contain"
				class:invisible={loading}
				onload={() => { loading = false; }}
				onerror={() => { failed = true; loading = false; }}
				data-preview-content
			/>
		{/if}
	</div>

	{#if siblings.length > 1}
		<div class="flex items-center gap-3 text-muted-foreground" data-preview-content>
			<Button variant="ghost" class="min-h-[44px] px-2.5 text-meta"
				disabled={!hasPrev}
				onclick={prev}
			>
				&larr; Prev
			</Button>
			<span class="text-meta tabular-nums">{currentIndex >= 0 ? currentIndex + 1 : "-"} / {siblings.length}</span>
			<Button variant="ghost" class="min-h-[44px] px-2.5 text-meta"
				disabled={!hasNext}
				onclick={next}
			>
				Next &rarr;
			</Button>
		</div>
	{/if}
</div>
