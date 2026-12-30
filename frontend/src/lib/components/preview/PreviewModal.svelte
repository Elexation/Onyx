<script lang="ts">
	import type { FileInfo } from "#lib/types.ts";
	import { getPreviewType, isPreviewTooLarge, getPreviewUrl } from "#lib/preview.js";
	import { getDownloadUrl } from "#lib/api/files.js";
	import { formatFileSize } from "#lib/utils/format.js";
	import { Button } from "#lib/components/ui/button/index.js";
	import { viewport } from "#lib/stores/viewport.svelte.js";
	import XIcon from "@lucide/svelte/icons/x";
	import DownloadIcon from "@lucide/svelte/icons/download";

	const previewLoaders = {
		text: () => import("./TextPreview.svelte"),
		markdown: () => import("./MarkdownPreview.svelte"),
		image: () => import("./ImagePreview.svelte"),
		video: () => import("./VideoPreview.svelte"),
		pdf: () => import("./PdfPreview.svelte"),
	};

	let {
		file = $bindable(),
		items,
		onclose,
		url,
		downloadUrl,
		streamBase,
	}: {
		file: FileInfo;
		items: FileInfo[];
		onclose: () => void;
		url?: string;
		downloadUrl?: string;
		streamBase?: string;
	} = $props();

	let dialogEl = $state<HTMLDialogElement | null>(null);

	const type = $derived(getPreviewType(file));
	// The PDF viewer brings its own toolbar, but only once the file is open
	let pdfReady = $state(false);
	const ownToolbar = $derived(type === "pdf" && pdfReady);
	const tooLarge = $derived(isPreviewTooLarge(file));

	const imageSiblings = $derived(
		items.filter((i) => !i.isDir && getPreviewType(i) === "image")
	);

	function closeModal() {
		dialogEl?.close();
		onclose();
	}

	function handleBackdropClick(e: MouseEvent) {
		const target = e.target as HTMLElement;
		if (!target.isConnected) return;
		if (target.closest("[data-preview-content]")) return;
		if (target.closest('[data-slot="dropdown-menu-content"]')) return;
		closeModal();
	}

	function handleDownload() {
		const a = document.createElement("a");
		a.href = downloadUrl ?? getDownloadUrl(file.path);
		a.download = file.name;
		a.target = "_blank";
		document.body.appendChild(a);
		a.click();
		document.body.removeChild(a);
	}

	$effect(() => {
		dialogEl?.showModal();
		(document.activeElement as HTMLElement)?.blur();
	});
</script>

<dialog
	bind:this={dialogEl}
	aria-labelledby={ownToolbar ? undefined : "preview-modal-title"}
	aria-label={ownToolbar ? file.name : undefined}
	class="fixed inset-0 z-50 m-0 flex h-full max-h-full w-full max-w-full flex-col overflow-hidden border-none bg-black/80 p-0"
	oncancel={(e) => { e.preventDefault(); closeModal(); }}
	onclick={handleBackdropClick}
>
	{#if !ownToolbar}
		<!-- svelte-ignore a11y_no_static_element_interactions, a11y_click_events_have_key_events -->
		<div class="flex items-center justify-between border-b border-border bg-background/90 px-4 py-3 backdrop-blur-sm" onclick={(e) => e.stopPropagation()}>
			{#if type !== "video"}
				<h2 id="preview-modal-title" class="min-w-0 flex-1 truncate text-[15px] font-medium" title={file.name}>{file.name}</h2>
			{:else}
				<h2 id="preview-modal-title" class="sr-only">{file.name}</h2>
				<div class="flex-1"></div>
			{/if}
			<div class="flex items-center gap-1">
				<Button variant="ghost" size="icon-touch" class={type === "video" ? "text-white hover:bg-white/10" : "text-muted-foreground"}
					onclick={handleDownload}
					title="Download"
					aria-label="Download"
				>
					<DownloadIcon class={type === "video" ? "size-5" : "size-4"} />
				</Button>
				<Button variant="ghost" size="icon-touch" class={type === "video" ? "text-white hover:bg-white/10" : "text-muted-foreground"}
					onclick={closeModal}
					title="Close"
					aria-label="Close preview"
				>
					<XIcon class={type === "video" ? "size-5" : "size-4"} />
				</Button>
			</div>
		</div>
	{/if}

	<div class="flex min-h-0 flex-1 flex-col" class:p-4={type !== "video" && type !== "pdf"}>
		{#snippet previewLoading()}
			<div class="flex flex-1 items-center justify-center text-muted-foreground">
				<p class="text-[15px]">Loading…</p>
			</div>
		{/snippet}
		{#snippet previewError()}
			<div class="flex flex-1 items-center justify-center text-destructive">
				<p class="text-[15px]">Failed to load preview</p>
			</div>
		{/snippet}

		{#if tooLarge}
			<div class="flex flex-1 flex-col items-center justify-center gap-4 text-muted-foreground">
				<p class="text-[15px]">File too large to preview (<span class="text-meta tabular-nums">{formatFileSize(file.size)}</span>)</p>
				<Button onclick={handleDownload}>
					<DownloadIcon class="mr-2 size-4" />
					Download
				</Button>
			</div>
		{:else if type === "text"}
			{#await previewLoaders.text()}
				{@render previewLoading()}
			{:then mod}
				{@const TextPreview = mod.default}
				<TextPreview path={file.path} name={file.name} {url} />
			{:catch}
				{@render previewError()}
			{/await}
		{:else if type === "markdown"}
			{#await previewLoaders.markdown()}
				{@render previewLoading()}
			{:then mod}
				{@const MarkdownPreview = mod.default}
				<MarkdownPreview path={file.path} {url} />
			{:catch}
				{@render previewError()}
			{/await}
		{:else if type === "image"}
			{#await previewLoaders.image()}
				{@render previewLoading()}
			{:then mod}
				{@const ImagePreview = mod.default}
				<ImagePreview
					{file}
					siblings={imageSiblings}
					onnavigate={(f) => { file = f; }}
					{url}
				/>
			{:catch}
				{@render previewError()}
			{/await}
		{:else if type === "video"}
			{#await previewLoaders.video()}
				{@render previewLoading()}
			{:then mod}
				{@const VideoPreview = mod.default}
				<VideoPreview {file} onclose={closeModal} ondownload={handleDownload} {url} {streamBase} portalTarget={dialogEl} />
			{:catch}
				{@render previewError()}
			{/await}
		{:else if type === "audio"}
			<!-- Share pages land here; the app's own audio plays in AudioDock -->
			<div class="flex flex-1 items-center justify-center">
				<!-- svelte-ignore a11y_media_has_caption -->
				<audio class="w-full max-w-md" controls preload="metadata" src={url ?? getPreviewUrl(file.path)} data-preview-content></audio>
			</div>
		{:else if type === "pdf"}
			{#await previewLoaders.pdf()}
				{@render previewLoading()}
			{:then mod}
				{@const PdfPreview = mod.default}
				<PdfPreview path={file.path} {url} name={file.name} ondownload={handleDownload} onclose={closeModal} onready={() => (pdfReady = true)} />
			{:catch}
				{@render previewError()}
			{/await}
		{/if}
	</div>
</dialog>

<style>
	dialog::backdrop {
		background: transparent;
	}
</style>
