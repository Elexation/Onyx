<script lang="ts">
	import { createVirtualizer } from "@tanstack/svelte-virtual";
	import { get } from "svelte/store";
	import type { Snippet } from "svelte";

	let {
		items,
		itemWidth = 148,
		itemHeight = 210,
		gap = 10,
		overscan = 5,
		cell,
		getKey,
		scrollEl = $bindable<HTMLDivElement | null>(null),
	}: {
		items: unknown[];
		itemWidth?: number;
		itemHeight?: number;
		gap?: number;
		overscan?: number;
		cell: Snippet<[{ item: unknown; index: number }]>;
		// Identity of the item at index, so a refresh can't hand an open card menu another item
		getKey: (index: number) => string;
		scrollEl?: HTMLDivElement | null;
	} = $props();

	let containerWidth = $state(0);

	const columns = $derived(Math.max(1, Math.floor((containerWidth + gap) / (itemWidth + gap))));
	const cellWidth = $derived(`((100% - ${gap * (columns - 1)}px) / ${columns})`);
	const rowCount = $derived(Math.ceil(items.length / columns));

	// No `lanes: columns` (masonry stacks items at y=0); create once, then setOptions
	const virtualizer = createVirtualizer({
		count: 0,
		getScrollElement: () => scrollEl,
		estimateSize: () => 1,
		overscan: 5,
	});

	$effect(() => {
		get(virtualizer).setOptions({
			count: rowCount,
			getScrollElement: () => scrollEl,
			estimateSize: () => itemHeight + gap,
			overscan,
		});
	});

	// Flat rather than per row, so a card keeps its element when it moves to another row
	function cells(rows: { index: number; start: number }[]) {
		return rows.flatMap((row) =>
			Array.from({ length: columns }, (_, col) => ({ index: row.index * columns + col, col, start: row.start })),
		).filter((c) => c.index < items.length);
	}
</script>

<div bind:this={scrollEl} bind:clientWidth={containerWidth} class="relative min-h-0 flex-1 overflow-auto">
	<div class="relative w-full" style="height: {$virtualizer.getTotalSize()}px;">
		{#each cells($virtualizer.getVirtualItems()) as c (getKey(c.index))}
			<div
				class="absolute top-0"
				style="height: {itemHeight}px; width: calc{cellWidth}; left: calc(({cellWidth} + {gap}px) * {c.col}); transform: translateY({c.start}px);"
			>
				{@render cell({ item: items[c.index], index: c.index })}
			</div>
		{/each}
	</div>
</div>
