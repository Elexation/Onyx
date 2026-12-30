<script lang="ts">
	import { uploadState } from "#lib/stores/upload.svelte.js";
	import { toast } from "svelte-sonner";
	import UploadIcon from "@lucide/svelte/icons/upload";
	import type { Snippet } from "svelte";

	let {
		currentDir,
		onupload,
		children,
	}: {
		currentDir: string;
		// targetDir is currentDir at drop time, not after the scan
		onupload: (files: File[], emptyDirs: string[], targetDir: string) => void | Promise<void>;
		children: Snippet;
	} = $props();

	let dragging = $state(false);
	let dragCounter = 0;

	function isFileDrag(event: DragEvent) {
		return (
			event.dataTransfer?.types?.includes("Files") &&
			!document.body.classList.contains("onyx-internal-drag")
		);
	}

	function handleDragEnter(event: DragEvent) {
		if (!isFileDrag(event)) return;
		event.preventDefault();
		dragCounter++;
		dragging = true;
	}

	function handleDragOver(event: DragEvent) {
		if (!isFileDrag(event)) return;
		event.preventDefault();
		event.dataTransfer!.dropEffect = "copy";
	}

	function handleDragLeave() {
		dragCounter--;
		if (dragCounter <= 0) {
			dragCounter = 0;
			dragging = false;
		}
	}

	// readEntries returns in batches and must be called until it yields an empty array
	async function readAllEntries(dir: FileSystemDirectoryEntry): Promise<FileSystemEntry[]> {
		const reader = dir.createReader();
		const all: FileSystemEntry[] = [];
		for (;;) {
			const batch = await new Promise<FileSystemEntry[]>((resolve, reject) => reader.readEntries(resolve, reject));
			if (batch.length === 0) return all;
			all.push(...batch);
		}
	}

	interface Dropped {
		files: File[];
		// Relative to the drop, no leading slash
		dirs: string[];
		unreadable: string[];
	}

	// Walk dropped entries. One unreadable file or folder is noted and skipped, never the end of its siblings.
	async function readEntryTree(entry: FileSystemEntry, prefix: string, out: Dropped, fallback: File | null = null) {
		const rel = prefix + entry.name;
		try {
			if (entry.isDirectory) {
				const children = await readAllEntries(entry as FileSystemDirectoryEntry);
				out.dirs.push(rel);
				for (const child of children) {
					await readEntryTree(child, `${rel}/`, out);
				}
			} else {
				const file = await new Promise<File>((resolve, reject) => (entry as FileSystemFileEntry).file(resolve, reject));
				// Uppy and the files page read a file's place in the folder from here
				(file as any).relativePath = prefix ? rel : null;
				out.files.push(file);
			}
		} catch {
			// Chromium can't open a dropped link through its entry, only through the item
			if (fallback && entry.isFile) out.files.push(fallback);
			else out.unreadable.push(rel);
		}
	}

	function computeEmptyDirs(allDirs: string[], files: File[]): string[] {
		// A dir is "occupied" if any file lives somewhere beneath it; those get
		// created implicitly by the file writes. The rest are the empty dirs.
		const occupied = new Set<string>();
		for (const f of files) {
			const rel = (f as any).relativePath || (f as any).webkitRelativePath || "";
			if (!rel.includes("/")) continue;
			const segs = rel.split("/");
			segs.pop(); // drop the filename
			for (let i = 1; i <= segs.length; i++) occupied.add(segs.slice(0, i).join("/"));
		}
		return allDirs.filter((d) => !occupied.has(d));
	}

	async function handleDrop(event: DragEvent) {
		if (!isFileDrag(event)) return;
		event.preventDefault();
		dragCounter = 0;
		dragging = false;

		if (uploadState.scanning || uploadState.preparing) {
			toast.info("Hang on, still preparing the previous drop");
			return;
		}

		const dropDir = currentDir || "/";
		const dt = event.dataTransfer!;
		// Entries must be taken before any await, while the DataTransfer is still live
		const items = Array.from(dt.items, (i) => ({ entry: i.webkitGetAsEntry(), file: i.getAsFile() }));

		uploadState.scanning = true;
		// Per-drop generation token: cancel (clear()) or a newer drop bumps
		// scanGen, so a stale drop abandons its post-await work instead of racing
		// the shared boolean (cancelled drop resurrecting, next drop discarded).
		const gen = ++uploadState.scanGen;
		const dropped: Dropped = { files: [], dirs: [], unreadable: [] };
		for (const { entry, file } of items) {
			if (entry) await readEntryTree(entry, "", dropped, file);
			else if (file) dropped.files.push(file);
			if (uploadState.scanGen !== gen) return;
		}
		uploadState.scanning = false;
		const { files, unreadable } = dropped;
		const emptyDirs = computeEmptyDirs(dropped.dirs, files);
		if (unreadable.length > 0) {
			const names = unreadable.slice(0, 3).join(", ") + (unreadable.length > 3 ? ", …" : "");
			toast.error(`${unreadable.length} dropped item${unreadable.length === 1 ? "" : "s"} couldn't be read and won't be uploaded`, {
				description: names,
				duration: Infinity,
				closeButton: true,
			});
		}

		if (files.length > 0 || emptyDirs.length > 0) {
			try {
				await onupload(files, emptyDirs, dropDir);
			} catch {
				toast.error("Upload failed to start");
			}
		}
	}
</script>

<!-- svelte-ignore a11y_no_static_element_interactions -->
<div
	class="relative flex min-h-0 flex-1 flex-col"
	ondragenter={handleDragEnter}
	ondragover={handleDragOver}
	ondragleave={handleDragLeave}
	ondrop={handleDrop}
>
	{@render children()}

	{#if dragging}
		<div
			class="pointer-events-none absolute inset-0 z-50 flex items-center justify-center rounded-xl border-2 border-dashed border-accent-brand bg-accent-brand-dim backdrop-blur-sm"
		>
			<div class="flex flex-col items-center gap-2 text-accent-brand">
				<UploadIcon class="size-10" strokeWidth={1.5} />
				<span class="text-sm font-medium">
					Drop files to upload to {currentDir || "/"}
				</span>
			</div>
		</div>
	{/if}
</div>
