<script lang="ts">
	import { onDestroy, untrack } from "svelte";
	import { page } from "$app/state";
	import { goto, replaceState } from "$app/navigation";
	import { listDirectory, getDownloadUrl, move, mkdir } from "#lib/api/files.js";
	import { downloadZip, startDownload } from "#lib/download.ts";
	import { paced } from "#lib/api.ts";
	import { basename, filesRoute } from "#lib/utils.ts";
	import { checkConflicts, type ConflictInfo } from "#lib/api/upload.js";
	import type { DirectoryListing, FileInfo } from "#lib/types.ts";
	import type { SortField, SortDir, ViewMode } from "#lib/stores/preferences.svelte.js";
	import { preferences } from "#lib/stores/preferences.svelte.js";
	import { selection } from "#lib/stores/selection.svelte.js";
	import { clipboard } from "#lib/stores/clipboard.svelte.js";

	import { trashCount } from "#lib/stores/trashCount.svelte.js";
	import { trashEnabled } from "#lib/stores/trashEnabled.svelte.js";
	import { sharesEnabled } from "#lib/stores/sharesEnabled.svelte.js";
	import { sharedPaths } from "#lib/stores/sharedPaths.svelte.js";
	import { viewport } from "#lib/stores/viewport.svelte.js";
	import { addFiles, startUpload } from "#lib/upload/uppy.js";
	import { changes } from "#lib/changes.ts";
	import { shortcuts, type ShortcutMap } from "#lib/actions/keyboard.js";
	import { toast } from "svelte-sonner";
	import Breadcrumbs from "#lib/components/Breadcrumbs.svelte";
	import LoadingState from "#lib/components/LoadingState.svelte";
	import FileList from "#lib/components/FileList.svelte";
	import FileGrid from "#lib/components/FileGrid.svelte";
	import FileToolbar from "#lib/components/FileToolbar.svelte";
	import ViewControls from "#lib/components/ViewControls.svelte";
	import UploadZone from "#lib/components/UploadZone.svelte";
	import MobileFAB from "#lib/components/MobileFAB.svelte";
	import RenameDialog from "#lib/components/dialogs/RenameDialog.svelte";
	import NewFolderDialog from "#lib/components/dialogs/NewFolderDialog.svelte";
	import DeleteDialog from "#lib/components/dialogs/DeleteDialog.svelte";
	import MoveDialog from "#lib/components/dialogs/MoveDialog.svelte";
	import ConflictDialog, { type ConflictPair } from "#lib/components/dialogs/ConflictDialog.svelte";
	import FolderConflictDialog, {
		type FolderConflictPair,
		type FolderResolution,
	} from "#lib/components/dialogs/FolderConflictDialog.svelte";
	import LargeUploadDialog from "#lib/components/dialogs/LargeUploadDialog.svelte";
	import { uploadState } from "#lib/stores/upload.svelte.js";
	import VersionHistoryDialog from "#lib/components/dialogs/VersionHistoryDialog.svelte";
	import ShareDialog from "#lib/components/dialogs/ShareDialog.svelte";
	import PreviewModal from "#lib/components/preview/PreviewModal.svelte";
	import { canPreview, getPreviewType } from "#lib/preview.js";
	import { audioPlayer } from "#lib/stores/audioPlayer.svelte.js";

	const path = $derived(page.params.path ?? "");

	// Raw: only ever replaced whole, and proxies make large folders slow
	let listing = $state.raw<DirectoryListing | null>(null);
	let error = $state<string | null>(null);
	let loading = $state(true);
	let showLoading = $state(false);
	let refreshing = $state(false);

	// Search-highlight state
	let highlightName = $state<string | null>(null);
	let highlightTimer: ReturnType<typeof setTimeout> | undefined;

	// Dialog state
	let renameOpen = $state(false);
	let renameTarget = $state<FileInfo | null>(null);
	let newFolderOpen = $state(false);
	let deleteOpen = $state(false);
	let deletePaths = $state<string[]>([]);
	let moveOpen = $state(false);
	let movePaths = $state<string[]>([]);
	let moveMode = $state<"move" | "copy">("move");
	let versionHistoryOpen = $state(false);
	let versionHistoryPath = $state("");
	let previewOpen = $state(false);
	let previewFile = $state<FileInfo | null>(null);
	let shareOpen = $state(false);
	let shareTarget = $state<FileInfo | null>(null);

	// Background context menu state
	let bgMenuOpen = $state(false);
	let bgMenuPos = $state({ x: 0, y: 0 });
	let bgMenuEl = $state<HTMLDivElement | null>(null);

	function handleBgContextMenu(e: MouseEvent) {
		if (e.defaultPrevented) return;
		e.preventDefault();
		if (viewport.isMobile) return;
		bgMenuPos = { x: e.clientX, y: e.clientY };
		bgMenuOpen = true;
	}

	$effect(() => {
		if (bgMenuOpen && bgMenuEl) {
			requestAnimationFrame(() => {
				bgMenuEl?.querySelector<HTMLButtonElement>("button")?.focus();
			});
		}
	});

	let destroyed = false;
	onDestroy(() => { destroyed = true; });
	// A folder scan or name check can outlive the page, and then no prompt can open
	function abandoned() {
		if (destroyed) toast.error("Upload not started, because it needed an answer on the Files page");
		return destroyed;
	}

	// Upload state
	let conflictOpen = $state(false);
	let conflictPairs = $state<ConflictPair[]>([]);
	let folderConflictOpen = $state(false);
	let folderConflictPairs = $state<FolderConflictPair[]>([]);
	let pendingUploadFiles = $state<File[]>([]);
	let pendingEmptyDirs = $state<string[]>([]);
	// Folder the pending drop targets; the live path may change before it resolves
	let pendingTargetDir = "/";
	// Mixed-drop chaining: folder-level decisions land first, then the loose
	// subset's ConflictDialog; upload starts only when both are resolved.
	let pendingLoosePairs: ConflictPair[] | null = null;
	let pendingFolderCtx: {
		strategyByTop: Record<string, string>;
		folderRenames: Record<string, string>;
		skip: Set<string>;
	} | null = null;
	// Warn before uploading folders with very large file counts: holding/uploading
	// tens of thousands of files at once is slow and memory-heavy in the browser.
	const LARGE_UPLOAD_THRESHOLD = 5000;
	let largeUploadOpen = $state(false);
	let largeUploadCount = $state(0);
	let largeUploadBytes = $state(0);

	function handleShareSelected() {
		if (selection.count !== 1) return;
		const p = [...selection.items][0];
		const item = sorted.find((i) => i.path === p);
		if (item) handleShare(item);
	}

	async function load(
		dirPath: string,
		opts: { isRefresh?: boolean; isCancelled?: () => boolean } = {},
	) {
		const { isRefresh = false, isCancelled } = opts;
		if (!isRefresh) {
			loading = true;
			error = null;
		}
		try {
			const result = await listDirectory(dirPath);
			if (isCancelled?.()) return;
			if (!result.items) {
				// The address is a file, so open its folder with the file highlighted
				const at = dirPath.lastIndexOf("/");
				goto(filesRoute(at > 0 ? dirPath.slice(0, at) : ""), { replace: true, state: { highlight: dirPath.slice(at + 1) } });
				return;
			}
			// Opened through a link? Go to the real folder
			if (result.path !== normalizeDir(dirPath)) {
				goto(filesRoute(result.path), { replace: true, state: page.state });
				return;
			}
			listing = result;
			// Items deleted, moved or renamed elsewhere must not stay selected
			selection.retain(new Set(result.items.map((i) => i.path)));
			if (isRefresh) error = null;
		} catch (e) {
			if (isCancelled?.()) return;
			const msg = e instanceof Error ? e.message : "Failed to load directory";
			if (isRefresh) {
				toast.error(msg);
			} else {
				error = msg;
				listing = null;
			}
		} finally {
			if (!isCancelled?.() && !isRefresh) loading = false;
		}
	}

	// Delay-gate the Loading… UI so fast loads don't flash.
	$effect(() => {
		if (!loading) {
			showLoading = false;
			return;
		}
		const t = setTimeout(() => {
			showLoading = true;
		}, 250);
		return () => clearTimeout(t);
	});

	let navGen = 0;
	$effect(() => {
		const myGen = ++navGen;
		load(path, { isCancelled: () => myGen !== navGen });
		if (untrack(() => sharesEnabled.enabled)) sharedPaths.refresh();
	});

	// Clear selection + highlight on navigation
	$effect(() => {
		path;
		selection.clear();
		highlightName = null;
		clearTimeout(highlightTimer);
		return () => clearTimeout(highlightTimer);
	});

	// Consume search-highlight state after listing loads
	$effect(() => {
		if (loading || !listing) return;
		const h = (page.state as { highlight?: string })?.highlight;
		if (!h) return;

		highlightName = h;
		replaceState(page.url.href, {});

		clearTimeout(highlightTimer);
		highlightTimer = setTimeout(() => { highlightName = null; }, 2400);
	});

	// Hoisted Intl.Collator: per-call localeCompare loads locale data each
	// invocation; one shared collator is materially faster across an
	// O(n log n) sort on large directories (sort re-runs on every listing
	// refresh).
	const sortCollator = new Intl.Collator();

	function compareItems(a: FileInfo, b: FileInfo, field: SortField, dir: SortDir): number {
		let cmp = 0;
		switch (field) {
			case "name":
				cmp = sortCollator.compare(a.name, b.name);
				break;
			case "size":
				cmp = a.size - b.size;
				break;
			case "modified":
				cmp = a.modTime - b.modTime;
				break;
			case "type":
				cmp = sortCollator.compare(a.mimeType ?? "", b.mimeType ?? "");
				break;
		}
		return dir === "asc" ? cmp : -cmp;
	}

	const parentEntry = $derived.by((): FileInfo | null => {
		if (!path) return null;
		const parts = path.split("/").filter(Boolean);
		return {
			name: "..",
			path: "/" + parts.slice(0, -1).join("/"),
			isDir: true,
			size: 0,
			modTime: 0,
		};
	});

	const sorted = $derived.by(() => {
		// While a folder loads, listing still holds the last one
		if (!listing || loading) return [];
		const dirs = listing.items.filter((f) => f.isDir);
		const files = listing.items.filter((f) => !f.isDir);
		const { sortField, sortDir } = preferences;
		dirs.sort((a, b) => compareItems(a, b, sortField, sortDir));
		files.sort((a, b) => compareItems(a, b, sortField, sortDir));
		const result = [...dirs, ...files];
		if (parentEntry) result.unshift(parentEntry);
		return result;
	});

	const allPaths = $derived(sorted.filter((i) => i.name !== "..").map((i) => i.path));

	const activeView = $derived(preferences.viewMode);

	function handleViewChange(mode: ViewMode) {
		preferences.viewMode = mode;
	}

	// One listing at a time: overlapping ones pile up, and an older reply could land last
	interface Refetch { gen: number; again: boolean; done: Promise<void> }
	let refetching: Refetch | null = null;
	function refetch(): Promise<void> {
		// One for a folder left behind doesn't count
		if (refetching?.gen === navGen) {
			refetching.again = true;
			return refetching.done;
		}
		const run: Refetch = { gen: navGen, again: false, done: Promise.resolve() };
		refetching = run;
		run.done = (async () => {
			do {
				run.again = false;
				await load(path, { isRefresh: true, isCancelled: () => run.gen !== navGen });
			} while (run.again && run.gen === navGen && !destroyed);
		})().finally(() => { if (refetching === run) refetching = null; });
		return run.done;
	}

	async function refresh() {
		refreshing = true;
		try {
			await Promise.all([
				refetch(),
				new Promise((r) => setTimeout(r, 400)),
			]);
		} finally {
			refreshing = false;
		}
	}

	// Actions
	function handleOpen(item: FileInfo) {
		if (item.isDir) {
			goto(filesRoute(item.path));
		} else if (getPreviewType(item) === "audio") {
			audioPlayer.load(item.path, item.name);
		} else if (canPreview(item)) {
			previewFile = item;
			previewOpen = true;
		} else {
			startDownload(getDownloadUrl(item.path), item.name);
		}
	}

	function handleDownload() {
		const paths = selection.count > 0 ? [...selection.items] : [];
		if (paths.length === 0) return;

		if (paths.length === 1) {
			const item = sorted.find((i) => i.path === paths[0]);
			if (item && !item.isDir) {
				startDownload(getDownloadUrl(item.path), item.name);
				return;
			}
		}

		downloadZip(paths);
	}

	function handleRename(item: FileInfo) {
		renameTarget = item;
		renameOpen = true;
	}

	function handleDelete(paths: string[]) {
		deletePaths = paths;
		deleteOpen = true;
	}

	function handleMoveTo(paths: string[]) {
		movePaths = paths;
		moveMode = "move";
		moveOpen = true;
	}

	function handleCopyTo(paths: string[]) {
		movePaths = paths;
		moveMode = "copy";
		moveOpen = true;
	}

	function handleVersions(item: FileInfo) {
		versionHistoryPath = item.path;
		versionHistoryOpen = true;
	}

	function handleShare(item: FileInfo) {
		if (!sharesEnabled.enabled) return;
		shareTarget = item;
		shareOpen = true;
	}

	async function handlePaste() {
		if (clipboard.pasting) {
			toast.info("Still pasting the previous items");
			return;
		}
		if (!clipboard.hasItems) return;
		try {
			const results = await clipboard.paste(path || "/");
			const failed = results.filter((r) => !r.success);
			if (failed.length === 0) {
				toast.success(results.length === 1 ? "Pasted item" : `Pasted ${results.length} items`);
			} else {
				const names = failed.slice(0, 3).map((r) => basename(r.path)).join(", ");
				toast.error(`${failed.length} item(s) failed: ${names}${failed.length > 3 ? ", …" : ""}`, {
					description: `${failed[0].error ?? "Paste failed"}. Failed items stay on the clipboard.`,
				});
			}
			selection.clear();
			refresh();
		} catch (e) {
			toast.error(e instanceof Error ? e.message : "Paste failed");
		}
	}

	function handleCopy() {
		const paths = selection.count > 0 ? [...selection.items] : [];
		if (paths.length === 0) return;
		clipboard.copy(paths);
		toast.success(paths.length === 1 ? "Copied to clipboard" : `Copied ${paths.length} items`);
	}

	function handleCut() {
		const paths = selection.count > 0 ? [...selection.items] : [];
		if (paths.length === 0) return;
		clipboard.cut(paths);
		toast.success(paths.length === 1 ? "Cut to clipboard" : `Cut ${paths.length} items`);
	}

	function handleDeleteSuccess() {
		selection.clear();
		refresh();
		trashCount.refresh();
	}

	function handleRenameSuccess() {
		selection.clear();
		refresh();
	}

	function handleMoveSuccess() {
		selection.clear();
		refresh();
	}

	async function handleDrop(paths: string[], destination: string) {
		try {
			const dest = destination || "/";
			const { results } = await move(paths, dest);
			const failed = results.filter((r) => !r.success);
			if (failed.length === 0) {
				toast.success(
					results.length === 1
						? `Moved item to ${dest}`
						: `Moved ${results.length} items to ${dest}`,
				);
			} else {
				toast.error(`${failed.length} item(s) failed to move`);
			}
			selection.clear();
			refresh();
		} catch (e) {
			toast.error(e instanceof Error ? e.message : "Move failed");
		}
	}

	// Upload handling
	const relOf = (f: File) =>
		(f as any).webkitRelativePath || (f as any).relativePath || f.name;
	const topOf = (rel: string) => {
		const i = rel.indexOf("/");
		return i === -1 ? rel : rel.slice(0, i);
	};

	// Recreate empty (and empty nested) folders that the file walk discards.
	// Expands each to its full ancestor chain so single-level mkdir can build
	// nested empties in order; already-existing dirs are a harmless no-op.
	async function createEmptyDirs(targetDir: string, emptyDirs: string[]) {
		const toCreate = new Set<string>();
		for (const d of emptyDirs) {
			const segs = d.split("/");
			for (let i = 1; i <= segs.length; i++) toCreate.add(segs.slice(0, i).join("/"));
		}
		// Same-depth dirs are independent (their parents all exist from the
		// previous level), so each level runs through a small pool instead of
		// one awaited mkdir per dir (500 dirs at 50ms RTT was ~25s serial).
		const byDepth = new Map<number, string[]>();
		for (const rel of toCreate) {
			const depth = rel.split("/").length;
			let level = byDepth.get(depth);
			if (!level) byDepth.set(depth, (level = []));
			level.push(rel);
		}
		let failed = 0;
		const POOL = 6;
		for (const depth of [...byDepth.keys()].sort((a, b) => a - b)) {
			const level = byDepth.get(depth)!;
			let next = 0;
			const worker = async () => {
				while (next < level.length) {
					const rel = level[next++];
					const full = targetDir === "/" ? `/${rel}` : `${targetDir}/${rel}`;
					try {
						await paced(() => mkdir(full));
					} catch (e) {
						// Fine if a sibling's upload or an earlier drop made it
						if ((e as Error).message !== "a folder with this name already exists") failed++;
					}
				}
			};
			await Promise.all(Array.from({ length: Math.min(POOL, level.length) }, worker));
		}
		if (failed > 0) toast.error(`${failed} empty folder${failed === 1 ? "" : "s"} couldn't be created`);
	}

	// taken holds lowercased names the same drop already uses
	async function uniqueFolderName(targetDir: string, base: string, taken: Set<string>): Promise<string> {
		for (let n = 1; n < 1000; n++) {
			const candidate = `${base} (${n})`;
			if (taken.has(candidate.toLowerCase())) continue;
			const { conflicts } = await checkConflicts(targetDir, [candidate]);
			if (conflicts.length === 0) return candidate;
		}
		return `${base} (${Date.now()})`;
	}

	// Shared folder-upload path: create (renamed) empty dirs and enqueue files,
	// honoring per-folder skip/merge/keep-both decisions.
	async function applyFolderUpload(
		targetDir: string,
		files: File[],
		emptyDirs: string[],
		strategyByTop: Record<string, string>,
		folderRenames: Record<string, string>,
		skip: Set<string>,
		resolutions?: Record<string, "replace" | "keepBoth" | "skip">,
		cancelled: () => boolean = () => false,
	) {
		const dirsToCreate: string[] = [];
		for (const d of emptyDirs) {
			const top = topOf(d);
			if (skip.has(top)) continue;
			const newTop = folderRenames[top] ?? top;
			dirsToCreate.push(newTop !== top ? newTop + d.slice(top.length) : d);
		}
		if (dirsToCreate.length > 0) await createEmptyDirs(targetDir, dirsToCreate);
		if (cancelled()) return;

		const toUpload = files.filter((f) => {
			const rel = relOf(f);
			const top = rel.includes("/") ? topOf(rel) : null;
			return !(top && skip.has(top));
		});
		if (toUpload.length > 0) {
			await addFiles(toUpload, targetDir, { strategyByTop, folderRenames, resolutions });
			startUpload().catch(() => {});
		}
	}

	function toConflictPairs(conflicts: ConflictInfo[], candidates: File[]): ConflictPair[] {
		const incomingByPath = new Map<string, File>();
		for (const f of candidates) incomingByPath.set(relOf(f), f);
		return conflicts.map((c) => {
			const f = incomingByPath.get(c.path);
			return {
				path: c.path,
				// A folder's inode size is meaningless here (0 on NTFS, 4096
				// on ext4) and the server does not walk it.
				existing: { size: c.isDir ? null : c.size, modTime: c.modTime, isDir: c.isDir },
				incoming: {
					size: f?.size ?? 0,
					modTime: Math.floor((f?.lastModified ?? 0) / 1000),
					isDir: false,
				},
			};
		});
	}

	async function handleUpload(
		files: File[],
		emptyDirs: string[] = [],
		opts: { confirmedLarge?: boolean; targetDir?: string } = {},
	) {
		// Capture before any await, since the page survives navigation
		const targetDir = opts.targetDir ?? (path || "/");
		if (conflictOpen || folderConflictOpen || largeUploadOpen) {
			// Not covered by UploadZone's scanning/preparing toast, so without
			// this the drop vanishes with no trace.
			toast.info("Finish the open upload prompt first");
			return;
		}
		if (uploadState.preparing || uploadState.scanning) {
			toast.info("Hang on, still preparing the previous drop");
			return;
		}

		// Gate very large drops behind a confirmation before any heavy work.
		if (!opts.confirmedLarge && files.length > LARGE_UPLOAD_THRESHOLD) {
			if (abandoned()) return;
			pendingUploadFiles = files;
			pendingEmptyDirs = emptyDirs;
			pendingTargetDir = targetDir;
			largeUploadCount = files.length;
			largeUploadBytes = files.reduce((sum, f) => sum + f.size, 0);
			largeUploadOpen = true;
			return;
		}

		uploadState.preparing = true;
		// Stop upload (cancelAll) bumps scanGen; re-check after every await
		const gen = uploadState.scanGen;
		const cancelled = () => uploadState.scanGen !== gen;
		try {

			// Top-level folder names across both files and empty dirs.
			const topCounts = new Map<string, number>();
			for (const f of files) {
				const rel = relOf(f);
				if (rel.includes("/")) {
					const t = topOf(rel);
					topCounts.set(t, (topCounts.get(t) ?? 0) + 1);
				}
			}
			for (const d of emptyDirs) {
				const t = topOf(d);
				if (!topCounts.has(t)) topCounts.set(t, 0);
			}

			// Folder drop → resolve conflicts at the folder level (one prompt per
			// top-level folder). Avoids the 500-path cap on per-file checks.
			if (topCounts.size > 0) {
				// Never upload blind: an unresolved collision fails at finalize and retries forever
				let conflicts: ConflictInfo[];
				let looseConflicts: ConflictInfo[] = [];
				// Loose files beside folders get no folder prompt, so check them per file
				const looseFiles = files.filter((f) => !relOf(f).includes("/"));
				try {
					conflicts = (await checkConflicts(targetDir, [...topCounts.keys()])).conflicts;
					if (looseFiles.length > 0) {
						looseConflicts = (await checkConflicts(targetDir, looseFiles.map(relOf))).conflicts;
					}
				} catch {
					if (!cancelled()) toast.error("Couldn't check for existing files. Upload not started");
					return;
				}
				if (cancelled()) return;
				if (conflicts.length === 0 && looseConflicts.length === 0) {
					await applyFolderUpload(targetDir, files, emptyDirs, {}, {}, new Set(), undefined, cancelled);
					return;
				}
				if (abandoned()) return;
				pendingUploadFiles = files;
				pendingEmptyDirs = emptyDirs;
				pendingTargetDir = targetDir;
				pendingLoosePairs =
					looseConflicts.length > 0 ? toConflictPairs(looseConflicts, looseFiles) : null;
				if (conflicts.length > 0) {
					folderConflictPairs = conflicts.map((c) => ({
						name: c.path,
						existing: { modTime: c.modTime, isDir: c.isDir },
						incoming: { fileCount: topCounts.get(c.path) ?? 0 },
					}));
					folderConflictOpen = true;
				} else {
					// Only the loose subset conflicts; the folder part proceeds as-is
					// once the loose dialog resolves.
					pendingFolderCtx = { strategyByTop: {}, folderRenames: {}, skip: new Set() };
					conflictPairs = pendingLoosePairs!;
					pendingLoosePairs = null;
					conflictOpen = true;
				}
				return;
			}

			// Loose files only → existing per-file conflict flow.
			if (files.length === 0) return;
			const relativePaths = files.map(relOf);
			let conflicts: ConflictInfo[];
			try {
				conflicts = (await checkConflicts(targetDir, relativePaths)).conflicts;
			} catch {
				if (!cancelled()) toast.error("Couldn't check for existing files. Upload not started");
				return;
			}
			if (cancelled()) return;
			if (conflicts.length > 0) {
				if (abandoned()) return;
				pendingUploadFiles = files;
				pendingTargetDir = targetDir;
				conflictPairs = toConflictPairs(conflicts, files);
				conflictOpen = true;
			} else {
				await addFiles(files, targetDir);
				startUpload().catch(() => {});
			}
		} finally {
			// A cancelled prepare must not drop the lock a newer upload now holds
			if (!cancelled()) uploadState.preparing = false;
		}
	}

	function handleLargeUploadConfirm() {
		largeUploadOpen = false;
		const files = pendingUploadFiles;
		const emptyDirs = pendingEmptyDirs;
		pendingUploadFiles = [];
		pendingEmptyDirs = [];
		handleUpload(files, emptyDirs, { confirmedLarge: true, targetDir: pendingTargetDir });
	}

	function handleLargeUploadCancel() {
		largeUploadOpen = false;
		pendingUploadFiles = [];
		pendingEmptyDirs = [];
	}

	// Abort the whole drop from either conflict prompt; nothing has been enqueued yet
	function handleConflictCancel() {
		conflictOpen = false;
		folderConflictOpen = false;
		pendingUploadFiles = [];
		pendingEmptyDirs = [];
		pendingLoosePairs = null;
		pendingFolderCtx = null;
	}

	async function handleConflictResolve(resolutions: Record<string, "replace" | "keepBoth" | "skip">) {
		conflictOpen = false;
		const targetDir = pendingTargetDir;
		const filesToUpload = pendingUploadFiles;
		const emptyDirs = pendingEmptyDirs;
		const folderCtx = pendingFolderCtx;
		pendingUploadFiles = [];
		pendingEmptyDirs = [];
		pendingFolderCtx = null;
		uploadState.preparing = true;
		const gen = uploadState.scanGen;
		const cancelled = () => uploadState.scanGen !== gen;
		try {
			if (folderCtx) {
				// Mixed drop: folder decisions were made first; the loose
				// resolutions complete the set.
				await applyFolderUpload(
					targetDir,
					filesToUpload,
					emptyDirs,
					folderCtx.strategyByTop,
					folderCtx.folderRenames,
					folderCtx.skip,
					resolutions,
					cancelled,
				);
			} else {
				await addFiles(filesToUpload, targetDir, { resolutions });
				startUpload().catch(() => {});
			}
		} finally {
			if (!cancelled()) uploadState.preparing = false;
		}
	}

	async function handleFolderConflictResolve(resolutions: Record<string, FolderResolution>) {
		folderConflictOpen = false;
		const targetDir = pendingTargetDir;

		uploadState.preparing = true;
		const gen = uploadState.scanGen;
		const cancelled = () => uploadState.scanGen !== gen;
		try {
			const strategyByTop: Record<string, string> = {};
			const folderRenames: Record<string, string> = {};
			const skip = new Set<string>();
			const taken = new Set([...pendingUploadFiles.map(relOf), ...pendingEmptyDirs].map((rel) => topOf(rel).toLowerCase()));
			try {
				for (const [name, res] of Object.entries(resolutions)) {
					if (res === "skip") skip.add(name);
					else if (res === "merge") strategyByTop[name] = "replace";
					else if (res === "keepBoth") {
						folderRenames[name] = await uniqueFolderName(targetDir, name, taken);
						taken.add(folderRenames[name].toLowerCase());
					}
					if (cancelled()) return;
				}
			} catch {
				// Never upload blind, as in handleUpload
				if (!cancelled()) {
					toast.error("Couldn't check for existing files. Upload not started");
					handleConflictCancel();
				}
				return;
			}
			if (pendingLoosePairs) {
				if (abandoned()) {
					handleConflictCancel();
					return;
				}
				// Chain to the loose subset's dialog; the upload starts when it
				// resolves (pending files stay put until then).
				pendingFolderCtx = { strategyByTop, folderRenames, skip };
				conflictPairs = pendingLoosePairs;
				pendingLoosePairs = null;
				conflictOpen = true;
				return;
			}
			const files = pendingUploadFiles;
			const emptyDirs = pendingEmptyDirs;
			pendingUploadFiles = [];
			pendingEmptyDirs = [];
			await applyFolderUpload(targetDir, files, emptyDirs, strategyByTop, folderRenames, skip, undefined, cancelled);
		} finally {
			if (!cancelled()) uploadState.preparing = false;
		}
	}

	// Refetch on change-feed events, throttled (300ms, 2.5s while uploading)
	$effect(() => {
		const dir = normalizeDir(path);
		const isInDir = (parent: string) => parent === dir;
		let refetchTimer: ReturnType<typeof setTimeout> | null = null;
		const scheduleRefetch = () => {
			if (refetchTimer) return;
			// While uploads are active every finalize emits file.changed, and each
			// refetch makes the server ReadDir every subdirectory for ItemCount;
			// stretch the trailing throttle so listing churn stops competing with
			// upload bandwidth (O(N²) aggregate work on big folder drops).
			const wait = uploadState.activeCount > 0 ? 2500 : 300;
			refetchTimer = setTimeout(() => {
				refetchTimer = null;
				refetch();
			}, wait);
		};

		const offFile = changes.on("file.changed", (p) => {
			if (isInDir(p.parentPath)) {
				scheduleRefetch();
				return;
			}
			// Something here moved to another folder
			if (p.oldPath && isInDir(p.oldPath.slice(0, p.oldPath.lastIndexOf("/")) || "/")) {
				scheduleRefetch();
				return;
			}
			// Folder uploads finalize files into a subdirectory (e.g. /Dir/sub),
			// so their parentPath is never this dir, but a new top-level entry
			// still appears here. Refetch on any create anywhere in our subtree.
			if (p.kind === "create" && typeof p.parentPath === "string") {
				const prefix = dir === "/" ? "/" : dir + "/";
				if (p.parentPath.startsWith(prefix)) {
					scheduleRefetch();
					return;
				}
			}
			const affected = (p.kind === "move" || p.kind === "rename") ? p.oldPath : p.path;
			if (affected && (affected === dir || dir.startsWith(affected + "/"))) {
				if (p.kind === "delete") {
					const parent = affected.slice(0, affected.lastIndexOf("/")) || "/";
					toast.info("This folder was deleted");
					goto(filesRoute(parent));
				} else if (p.kind === "move" || p.kind === "rename") {
					const newDir = p.path + dir.slice(affected.length);
					toast.info(p.kind === "rename" ? "This folder was renamed" : "This folder was moved");
					goto(filesRoute(newDir));
				}
			}
		});
		const offBehind = changes.onBehind(scheduleRefetch);
		return () => {
			if (refetchTimer) clearTimeout(refetchTimer);
			offFile();
			offBehind();
		};
	});

	// Convert SvelteKit's path param ("foo/bar" or "") into the server-side
	// form ("/foo/bar" or "/") used in event payloads' parentPath.
	function normalizeDir(d: string): string {
		if (!d) return "/";
		const n = d.startsWith("/") ? d : "/" + d;
		if (n.length > 1 && n.endsWith("/")) return n.slice(0, -1);
		return n;
	}

	// Keyboard shortcuts
	const shortcutMap: ShortcutMap = {
		"delete": () => {
			if (selection.count > 0) handleDelete([...selection.items]);
		},
		"f2": () => {
			if (selection.count === 1) {
				const p = [...selection.items][0];
				const item = sorted.find((i) => i.path === p);
				if (item) handleRename(item);
			}
		},
		"ctrl+c": () => handleCopy(),
		"ctrl+x": () => handleCut(),
		"ctrl+v": () => handlePaste(),
		"ctrl+a": () => selection.selectAll(allPaths),
		"enter": () => {
			if (selection.count === 1) {
				const p = [...selection.items][0];
				const item = sorted.find((i) => i.path === p);
				if (item) handleOpen(item);
			}
		},
		"escape": () => {
			if (previewOpen) {
				previewOpen = false;
				previewFile = null;
				return;
			}
			selection.clear();
		},
		"backspace": () => {
			const parts = path.split("/").filter(Boolean);
			if (parts.length > 0) {
				goto(filesRoute(parts.slice(0, -1).join("/")));
			} else {
				goto("/files");
			}
		},
	};
</script>

<!-- The background menu sits outside the shortcuts element, so it needs its own Escape -->
<svelte:window
	onkeydown={(e) => {
		if (bgMenuOpen && e.key === "Escape") {
			e.preventDefault();
			bgMenuOpen = false;
		}
	}}
/>

<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
<div
	class="flex h-full flex-col"
	tabindex={0}
	role="application"
	use:shortcuts={shortcutMap}
>
	<div class="border-b border-border px-4 py-3">
		<FileToolbar
			onnewfolder={() => (newFolderOpen = true)}
			onrefresh={refresh}
			{refreshing}
			ondelete={() => handleDelete([...selection.items])}
			onpaste={handlePaste}
			ondownload={handleDownload}
			onshare={handleShareSelected}
			onupload={handleUpload}
		>
			{#snippet viewControls()}
				<ViewControls viewMode={activeView} onviewchange={handleViewChange} />
			{/snippet}
		</FileToolbar>
	</div>

	<div class="border-b border-border px-4 py-3">
		<Breadcrumbs {path} ondrop={handleDrop} />
	</div>

	{#if showLoading}
		<LoadingState />
	{:else if error}
		<div class="flex items-center justify-center py-20 text-sm text-destructive">
			{error}
		</div>
	{:else if !loading}
		<UploadZone
			currentDir={path || "/"}
			onupload={(files, emptyDirs, targetDir) => handleUpload(files, emptyDirs, { targetDir })}
		>
			<!-- svelte-ignore a11y_no_static_element_interactions, a11y_click_events_have_key_events -->
			<div class="flex min-h-0 flex-1 flex-col p-4" onclick={() => { selection.clear(); bgMenuOpen = false; }} oncontextmenu={handleBgContextMenu}>
				{#if activeView === "grid"}
					<FileGrid
						items={sorted}
						{highlightName}
						onopen={handleOpen}
						onrename={handleRename}
						ondelete={handleDelete}
						onpaste={handlePaste}
						onmoveto={handleMoveTo}
						oncopyto={handleCopyTo}
						onversions={handleVersions}
						onshare={handleShare}
						ondrop={handleDrop}
					/>
				{:else}
					<FileList
						items={sorted}
						{highlightName}
						onopen={handleOpen}
						onrename={handleRename}
						ondelete={handleDelete}
						onpaste={handlePaste}
						onmoveto={handleMoveTo}
						oncopyto={handleCopyTo}
						onversions={handleVersions}
						onshare={handleShare}
						ondrop={handleDrop}
					/>
				{/if}
			</div>
		</UploadZone>
	{/if}

	<!-- Mobile-only floating UI -->
	{#if selection.count === 0}
		<MobileFAB
			onnewfolder={() => (newFolderOpen = true)}
			onfiles={handleUpload}
		/>
	{/if}
</div>

{#if bgMenuOpen}
	<!-- Backdrop: click-to-close. Keyboard equivalent is Escape (window handler above). -->
	<!-- svelte-ignore a11y_no_static_element_interactions, a11y_click_events_have_key_events -->
	<div class="fixed inset-0 z-50" onclick={() => (bgMenuOpen = false)} oncontextmenu={(e) => { e.preventDefault(); bgMenuOpen = false; }}></div>
	<div
		bind:this={bgMenuEl}
		class="fixed z-50 min-w-36 rounded-lg bg-popover p-1 text-popover-foreground ring-1 ring-foreground/10"
		style="left: {bgMenuPos.x}px; top: {bgMenuPos.y}px"
	>
		<button
			type="button"
			class="flex w-full cursor-default items-center gap-1.5 rounded-md px-1.5 py-1 text-sm select-none hover:bg-accent hover:text-accent-foreground focus:bg-accent focus:text-accent-foreground focus:outline-none"
			onclick={() => { bgMenuOpen = false; newFolderOpen = true; }}
		>
			New Folder
		</button>
		{#if clipboard.hasItems}
			<div class="my-1 h-px bg-border"></div>
			<button
				type="button"
				class="flex w-full cursor-default items-center gap-1.5 rounded-md px-1.5 py-1 text-sm select-none hover:bg-accent hover:text-accent-foreground focus:bg-accent focus:text-accent-foreground focus:outline-none"
				onclick={() => { bgMenuOpen = false; handlePaste(); }}
			>
				Paste
			</button>
		{/if}
	</div>
{/if}

{#if renameTarget}
	<RenameDialog
		bind:open={renameOpen}
		path={renameTarget.path}
		name={renameTarget.name}
		isDir={renameTarget.isDir}
		onsuccess={handleRenameSuccess}
	/>
{/if}

<NewFolderDialog
	bind:open={newFolderOpen}
	parentPath={path}
	onsuccess={refresh}
/>

<DeleteDialog
	bind:open={deleteOpen}
	paths={deletePaths}
	trashEnabled={trashEnabled.enabled}
	onsuccess={handleDeleteSuccess}
/>

<MoveDialog
	bind:open={moveOpen}
	paths={movePaths}
	mode={moveMode}
	onsuccess={handleMoveSuccess}
/>

{#if conflictOpen}
	<ConflictDialog
		conflicts={conflictPairs}
		onresolve={handleConflictResolve}
		oncancel={handleConflictCancel}
	/>
{/if}

{#if folderConflictOpen}
	<FolderConflictDialog
		conflicts={folderConflictPairs}
		onresolve={handleFolderConflictResolve}
		oncancel={handleConflictCancel}
	/>
{/if}

{#if largeUploadOpen}
	<LargeUploadDialog
		fileCount={largeUploadCount}
		totalBytes={largeUploadBytes}
		onconfirm={handleLargeUploadConfirm}
		oncancel={handleLargeUploadCancel}
	/>
{/if}

<VersionHistoryDialog
	bind:open={versionHistoryOpen}
	path={versionHistoryPath}
	onrestored={refresh}
/>

{#if shareTarget}
	<ShareDialog
		bind:open={shareOpen}
		path={shareTarget.path}
		isDir={shareTarget.isDir}
	/>
{/if}

{#if previewOpen && previewFile}
	<PreviewModal
		bind:file={previewFile}
		items={sorted}
		onclose={() => { previewOpen = false; previewFile = null; }}
	/>
{/if}
