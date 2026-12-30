<script lang="ts" module>
	export type FolderConflictPair = {
		name: string;
		existing: { modTime: number; isDir: boolean };
		incoming: { fileCount: number };
	};
	export type FolderResolution = "merge" | "keepBoth" | "skip";
</script>

<script lang="ts">
	import { onMount } from "svelte";
	import * as AlertDialog from "#lib/components/ui/alert-dialog/index.js";
	import { Button } from "#lib/components/ui/button/index.js";
	import { Checkbox } from "#lib/components/ui/checkbox/index.js";
	import FolderIcon from "@lucide/svelte/icons/folder";
	import FileIcon from "@lucide/svelte/icons/file";
	import { formatDate, formatFileSize } from "#lib/utils/format.ts";
	import { versioningEnabled } from "#lib/stores/versioningEnabled.svelte.js";
	import DialogCallout from "./DialogCallout.svelte";

	let {
		conflicts,
		onresolve,
		oncancel,
	}: {
		conflicts: FolderConflictPair[];
		onresolve: (resolutions: Record<string, FolderResolution>) => void;
		oncancel?: () => void;
	} = $props();

	let index = $state(0);
	let applyToAll = $state(false);
	const resolutions: Record<string, FolderResolution> = {};

	onMount(() => { versioningEnabled.refresh(); });

	const current = $derived(conflicts[index]);
	const total = $derived(conflicts.length);
	const remaining = $derived(total - index);
	const hasMany = $derived(total > 1);

	const existingIsFile = $derived(!!current && !current.existing.isDir);

	// Merging into a file cannot work: every file in the folder would fail
	// finalize with a blocked path. Only rename or skip are left.
	const blockedByFile = $derived.by(() => {
		if (applyToAll) return conflicts.slice(index).some((c) => !c.existing.isDir);
		return existingIsFile;
	});

	// Merge's recovery promise must match reality: CreateVersion silently skips
	// when versioning is off or the file exceeds the size cap, and replaced
	// content does not go to trash.
	const versionNote = $derived.by(() => {
		if (!versioningEnabled.enabled) return "";
		const max = versioningEnabled.maxFileSize;
		return max > 0
			? ` (older versions of files up to ${formatFileSize(max)} are kept)`
			: " (older versions are kept)";
	});

	function choose(action: FolderResolution) {
		if (applyToAll) {
			for (let i = index; i < conflicts.length; i++) {
				resolutions[conflicts[i].name] = action;
			}
			onresolve({ ...resolutions });
			return;
		}
		resolutions[current.name] = action;
		if (index + 1 >= total) {
			onresolve({ ...resolutions });
		} else {
			index++;
		}
	}
</script>

<AlertDialog.Root open={true}>
	<AlertDialog.Content escapeKeydownBehavior="ignore" interactOutsideBehavior="ignore">
		<AlertDialog.Header>
			<AlertDialog.Title>
				{existingIsFile
					? "A file with this name already exists"
					: "A folder with this name already exists"}
			</AlertDialog.Title>
			<AlertDialog.Description>
				{#if hasMany}
					Folder conflict {index + 1} of {total}. Choose how to resolve, or apply to all.
				{:else if existingIsFile}
					A file is using this name, so the folder cannot be merged into it.
				{:else}
					Choose how to upload into the existing folder.
				{/if}
			</AlertDialog.Description>
		</AlertDialog.Header>

		{#if current}
			<DialogCallout icon={existingIsFile ? FileIcon : FolderIcon}>
				<div class="truncate text-meta font-medium">{current.name}{existingIsFile ? "" : "/"}</div>
				<div class="text-meta text-muted-foreground">
					existing {existingIsFile ? "file" : "folder"} · modified {formatDate(
						current.existing.modTime,
					)} · uploading {current.incoming.fileCount}
					{current.incoming.fileCount === 1 ? "file" : "files"}
				</div>
			</DialogCallout>

			<ul class="mt-1 space-y-1 text-xs text-muted-foreground">
				{#if !blockedByFile}
					<li><span class="font-medium text-foreground">Merge</span>: add into the existing folder, overwriting files with the same name{versionNote}.</li>
				{/if}
				<li><span class="font-medium text-foreground">Keep both</span>: upload as a new folder, e.g. "{current.name} (1)".</li>
				<li><span class="font-medium text-foreground">Skip</span>: don't upload this folder.</li>
			</ul>
		{/if}

		{#if hasMany}
			<label class="mt-3 flex cursor-pointer items-center gap-2 text-meta text-muted-foreground">
				<Checkbox bind:checked={applyToAll} />
				Apply to all {remaining} folder conflicts
			</label>
		{/if}

		<AlertDialog.Footer>
			{#if oncancel}
				<Button variant="ghost" size="sm" class="sm:mr-auto" onclick={oncancel}>Cancel upload</Button>
			{/if}
			<Button variant="outline" size="sm" onclick={() => choose("skip")}>Skip</Button>
			<Button variant="outline" size="sm" onclick={() => choose("keepBoth")}>Keep both</Button>
			{#if !blockedByFile}
				<Button size="sm" onclick={() => choose("merge")}>Merge</Button>
			{/if}
		</AlertDialog.Footer>
	</AlertDialog.Content>
</AlertDialog.Root>
