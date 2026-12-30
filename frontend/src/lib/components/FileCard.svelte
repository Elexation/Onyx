<script lang="ts">
	import type { FileInfo } from "#lib/types.ts";
	import { formatFileSize } from "#lib/utils/format.js";
	import { selection } from "#lib/stores/selection.svelte.js";
	import { clipboard } from "#lib/stores/clipboard.svelte.js";
	import FileIcon from "./FileIcon.svelte";
	import ThumbnailImage from "./ThumbnailImage.svelte";
	import FileContextMenu from "./FileContextMenu.svelte";
	import FileDropdownMenu from "./FileDropdownMenu.svelte";
	import MoreVerticalIcon from "@lucide/svelte/icons/more-vertical";
	import Link2Icon from "@lucide/svelte/icons/link-2";
	import CheckIcon from "@lucide/svelte/icons/check";
	import { sharedPaths } from "#lib/stores/sharedPaths.svelte.js";
	import { viewport } from "#lib/stores/viewport.svelte.js";
	import { longpress } from "#lib/actions/longpress.js";
	import { draggable } from "#lib/actions/draggable.js";
	import { droppable } from "#lib/actions/droppable.js";

	let {
		item,
		allPaths,
		onopen,
		onrename,
		ondelete,
		onpaste,
		onmoveto,
		oncopyto,
		onversions,
		onshare,
		ondrop,
	}: {
		item: FileInfo;
		allPaths: string[];
		onopen: (item: FileInfo) => void;
		onrename: (item: FileInfo) => void;
		ondelete: (paths: string[]) => void;
		onpaste: () => void;
		onmoveto: (paths: string[]) => void;
		oncopyto: (paths: string[]) => void;
		onversions: (item: FileInfo) => void;
		onshare: (item: FileInfo) => void;
		ondrop: (paths: string[], destination: string) => void;
	} = $props();

	const isSelected = $derived(selection.has(item.path));
	const isCut = $derived(clipboard.isCut(item.path));
	const hasThumbnail = $derived(
		!item.isDir &&
			(item.mimeType?.startsWith("image/") || item.mimeType?.startsWith("video/")),
	);
	const lastDot = $derived(item.name.lastIndexOf("."));
	const ext = $derived(
		!item.isDir && lastDot > 0 ? item.name.slice(lastDot + 1, lastDot + 5).toUpperCase() : null,
	);

	function handleClick(e: MouseEvent) {
		e.stopPropagation();
		if (viewport.isMobile) {
			if (selection.isActive) {
				selection.toggle(item.path);
			} else {
				onopen(item);
			}
			return;
		}
		if (e.shiftKey) {
			e.preventDefault();
			selection.selectRange(item.path, allPaths);
		} else if (e.ctrlKey || e.metaKey) {
			e.preventDefault();
			selection.toggle(item.path);
		} else {
			selection.select(item.path);
		}
	}

	function handleKeydown(e: KeyboardEvent) {
		// Keys pressed on the card's menu button are its own
		if (e.target !== e.currentTarget) return;
		if (e.key === "Enter") {
			e.preventDefault();
			onopen(item);
		} else if (e.key === " ") {
			e.preventDefault();
			selection.toggle(item.path);
		}
	}

	function getContextPaths(): string[] {
		return selection.has(item.path) && selection.count > 1 ? [...selection.items] : [item.path];
	}
</script>

{#if item.name === ".."}
	<div
		class="flex cursor-pointer flex-col items-center gap-2 rounded-xl border border-border bg-card p-2.5 transition-colors select-none outline-none hover:border-border-2 active:bg-muted focus-visible:border-border-2"
		onclick={(e) => {
			if (viewport.isMobile) {
				e.stopPropagation();
				if (!selection.isActive) {
					onopen(item);
				}
			}
		}}
		oncontextmenucapture={(e) => {
			if (viewport.isMobile) {
				e.preventDefault();
				e.stopImmediatePropagation();
			}
		}}
		ondblclick={(e) => {
			e.stopPropagation();
			if (viewport.isMobile) return;
			onopen(item);
		}}
		onkeydown={(e) => {
			if (e.key === "Enter" || e.key === " ") {
				e.preventDefault();
				onopen(item);
			}
		}}
		use:droppable={{ path: item.path, ondrop }}
		tabindex={0}
		role="gridcell"
		data-file-name={item.name}
	>
		<div class="relative mx-auto w-24">
			<div
				class="relative flex h-24 w-24 items-center justify-center overflow-hidden rounded-lg"
			>
				<FileIcon isDir={true} class="size-12 text-accent-brand" strokeWidth={1.2} />
			</div>
		</div>
		<span class="w-full truncate text-center text-sm font-medium text-foreground">..</span>
		<span
			class="w-full truncate text-center text-[11px] tabular-nums text-muted-foreground"
		>
			back
		</span>
	</div>
{:else}
	<FileContextMenu
		{item}
		onopen={() => onopen(item)}
		onrename={() => onrename(item)}
		ondelete={() => ondelete(getContextPaths())}
		{onpaste}
		onmoveto={() => onmoveto(getContextPaths())}
		oncopyto={() => oncopyto(getContextPaths())}
		onversions={() => onversions(item)}
		onshare={() => onshare(item)}
	>
		{#snippet trigger(triggerProps)}
			<div
				{...triggerProps}
				class="relative flex cursor-pointer flex-col items-center gap-2 rounded-xl border p-2.5 transition-colors select-none outline-none
					{isSelected
					? 'border-accent-brand bg-accent-brand-dim focus-visible:ring-1 focus-visible:ring-accent-brand'
					: 'border-border bg-card hover:border-border-2 active:bg-muted focus-visible:border-border-2'}
					{isCut ? 'opacity-50' : ''}"
				onclick={handleClick}
				oncontextmenucapture={(e) => {
					if (viewport.isMobile) {
						e.preventDefault();
						e.stopImmediatePropagation();
					}
				}}
				ondblclick={(e) => {
					e.stopPropagation();
					if (viewport.isMobile) return;
					onopen(item);
				}}
				onkeydown={handleKeydown}
				use:longpress={() => {
					// On tablets the menu opens next and acts on the selection, so never deselect
					if (viewport.isMobile || !selection.has(item.path)) selection.toggle(item.path);
				}}
				use:draggable={{ path: item.path, isDir: item.isDir }}
				use:droppable={{ path: item.path, ondrop, enabled: item.isDir }}
				tabindex={0}
				role="gridcell"
				data-file-name={item.name}
			>
				<div class="relative mx-auto w-24">
					<div
						class="relative flex h-24 w-24 items-center justify-center overflow-hidden rounded-lg"
					>
						{#if viewport.isMobile && isSelected}
							<div
								class="flex size-14 items-center justify-center rounded-full bg-accent-brand text-accent-brand-foreground"
							>
								<CheckIcon class="size-8" strokeWidth={3} />
							</div>
						{:else if hasThumbnail}
							<ThumbnailImage
								path={item.path}
								modTime={item.modTime}
								size="large"
								class="flex h-full w-full items-center justify-center"
							>
								{#snippet children()}
									<FileIcon
										mimeType={item.mimeType}
										name={item.name}
										isDir={false}
										class="size-10"
										strokeWidth={1.2}
									/>
								{/snippet}
							</ThumbnailImage>
						{:else}
							<FileIcon
								mimeType={item.mimeType}
								name={item.name}
								isDir={item.isDir}
								class={item.isDir ? "size-12 text-accent-brand" : "size-10 text-muted-foreground"}
								strokeWidth={1.2}
							/>
						{/if}
					</div>
					{#if !hasThumbnail && ext && !(viewport.isMobile && isSelected)}
						<span
							class="absolute -right-[2px] -bottom-[2px] rounded border border-border-2 bg-background px-[5px] py-[1px] font-mono text-[9px] font-semibold tracking-wider text-muted-foreground uppercase"
						>
							{ext}
						</span>
					{/if}
				</div>
				<span class="w-full truncate text-center text-sm font-medium text-foreground">
					{item.name}
				</span>
				<span class="w-full truncate text-center text-[11px] tabular-nums text-muted-foreground">
					{item.isDir ? `${item.itemCount ?? 0} items` : formatFileSize(item.size)}
				</span>
				{#if sharedPaths.has(item.path)}
					<span
						class="absolute top-2 left-2 flex size-5 items-center md:right-2 md:left-auto justify-center rounded-full border border-border-2 bg-background text-accent-brand"
						aria-label="Shared"
					>
						<Link2Icon class="size-[11px]" strokeWidth={2.5} />
					</span>
				{/if}
				{#if viewport.isMobile && !selection.isActive}
					<!-- The right-click menu is off on phones -->
					<div class="absolute top-0.5 right-0.5" onclick={(e) => e.stopPropagation()} role="presentation">
						<FileDropdownMenu
							{item}
							onopen={() => onopen(item)}
							onrename={() => onrename(item)}
							ondelete={() => ondelete(getContextPaths())}
							{onpaste}
							onmoveto={() => onmoveto(getContextPaths())}
							oncopyto={() => oncopyto(getContextPaths())}
							onversions={() => onversions(item)}
							onshare={() => onshare(item)}
						>
							{#snippet trigger(menuProps)}
								<button
									{...menuProps}
									class="inline-flex size-9 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
									aria-label="More actions"
								>
									<MoreVerticalIcon class="size-4" strokeWidth={2} />
								</button>
							{/snippet}
						</FileDropdownMenu>
					</div>
				{/if}
			</div>
		{/snippet}
	</FileContextMenu>
{/if}
