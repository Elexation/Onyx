<script lang="ts">
	import * as DropdownMenu from "#lib/components/ui/dropdown-menu/index.js";
	import { selection } from "#lib/stores/selection.svelte.js";
	import { clipboard } from "#lib/stores/clipboard.svelte.js";
	import { sharesEnabled } from "#lib/stores/sharesEnabled.svelte.js";
	import { versioningEnabled } from "#lib/stores/versioningEnabled.svelte.js";
	import { getDownloadUrl } from "#lib/api/files.js";
	import { downloadZip, startDownload } from "#lib/download.ts";
	import EyeIcon from "@lucide/svelte/icons/eye";
	import PencilIcon from "@lucide/svelte/icons/pencil";
	import CopyIcon from "@lucide/svelte/icons/copy";
	import ScissorsIcon from "@lucide/svelte/icons/scissors";
	import ClipboardPasteIcon from "@lucide/svelte/icons/clipboard-paste";
	import FolderInputIcon from "@lucide/svelte/icons/folder-input";
	import FolderOutputIcon from "@lucide/svelte/icons/folder-output";
	import Share2Icon from "@lucide/svelte/icons/share-2";
	import DownloadIcon from "@lucide/svelte/icons/download";
	import HistoryIcon from "@lucide/svelte/icons/history";
	import Trash2Icon from "@lucide/svelte/icons/trash-2";
	import type { Snippet } from "svelte";

	let {
		item,
		onopen,
		onrename,
		ondelete,
		onmoveto,
		oncopyto,
		onpaste,
		onversions,
		onshare,
		trigger,
	}: {
		item: { name: string; path: string; isDir: boolean } | null;
		onopen: () => void;
		onrename: () => void;
		ondelete: () => void;
		onmoveto: () => void;
		oncopyto: () => void;
		onpaste: () => void;
		onversions: () => void;
		onshare: () => void;
		trigger: Snippet<[Record<string, any>]>;
	} = $props();

	function handleCopy() {
		const paths = selection.has(item?.path ?? "") && selection.count > 1
			? [...selection.items]
			: item ? [item.path] : [];
		clipboard.copy(paths);
	}

	function handleCut() {
		const paths = selection.has(item?.path ?? "") && selection.count > 1
			? [...selection.items]
			: item ? [item.path] : [];
		clipboard.cut(paths);
	}

	const multi = $derived(!!item && selection.has(item.path) && selection.count > 1);

	function handleDownload() {
		if (!item) return;
		if (multi || item.isDir) downloadZip(multi ? [...selection.items] : [item.path]);
		else startDownload(getDownloadUrl(item.path), item.name);
	}
</script>

<DropdownMenu.Root>
	<DropdownMenu.Trigger>
		{#snippet child({ props })}
			{@render trigger(props)}
		{/snippet}
	</DropdownMenu.Trigger>
	<DropdownMenu.Content class="w-52" align="end">
		{#if item}
			<DropdownMenu.Item onclick={onopen}>
				<EyeIcon />
				Open
				<DropdownMenu.Shortcut>Enter</DropdownMenu.Shortcut>
			</DropdownMenu.Item>
			<DropdownMenu.Separator />
			{#if !(selection.has(item?.path ?? "") && selection.count > 1)}
				<DropdownMenu.Item onclick={onrename}>
					<PencilIcon />
					Rename
					<DropdownMenu.Shortcut>F2</DropdownMenu.Shortcut>
				</DropdownMenu.Item>
			{/if}
			<DropdownMenu.Item onclick={handleCopy}>
				<CopyIcon />
				Copy
				<DropdownMenu.Shortcut>Ctrl+C</DropdownMenu.Shortcut>
			</DropdownMenu.Item>
			<DropdownMenu.Item onclick={handleCut}>
				<ScissorsIcon />
				Cut
				<DropdownMenu.Shortcut>Ctrl+X</DropdownMenu.Shortcut>
			</DropdownMenu.Item>
			{#if clipboard.hasItems}
				<DropdownMenu.Separator />
			{/if}
		{/if}
		{#if clipboard.hasItems}
			<DropdownMenu.Item onclick={onpaste}>
				<ClipboardPasteIcon />
				Paste
				<DropdownMenu.Shortcut>Ctrl+V</DropdownMenu.Shortcut>
			</DropdownMenu.Item>
		{/if}
		{#if item}
			<DropdownMenu.Separator />
			<DropdownMenu.Item onclick={onmoveto}>
				<FolderInputIcon />
				Move to folder…
			</DropdownMenu.Item>
			<DropdownMenu.Item onclick={oncopyto}>
				<FolderOutputIcon />
				Copy to folder…
			</DropdownMenu.Item>
			{#if sharesEnabled.enabled}
				<DropdownMenu.Separator />
				<DropdownMenu.Item onclick={onshare}>
					<Share2Icon />
					Share
				</DropdownMenu.Item>
			{/if}
			<DropdownMenu.Separator />
			<DropdownMenu.Item onclick={handleDownload}>
				<DownloadIcon />
				Download
			</DropdownMenu.Item>
			{#if !item.isDir && !multi && versioningEnabled.enabled}
				<DropdownMenu.Item onclick={onversions}>
					<HistoryIcon />
					Version history
				</DropdownMenu.Item>
			{/if}
			<DropdownMenu.Separator />
			<DropdownMenu.Item variant="destructive" onclick={ondelete}>
				<Trash2Icon />
				Delete
				<DropdownMenu.Shortcut>Del</DropdownMenu.Shortcut>
			</DropdownMenu.Item>
		{/if}
	</DropdownMenu.Content>
</DropdownMenu.Root>
