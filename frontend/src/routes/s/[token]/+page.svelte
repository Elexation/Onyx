<script lang="ts">
	import { page } from "$app/state";
	import * as Card from "#lib/components/ui/card/index.js";
	import { Button } from "#lib/components/ui/button/index.js";
	import { Input } from "#lib/components/ui/input/index.js";
	import { Label } from "#lib/components/ui/label/index.js";
	import { Toaster } from "#lib/components/ui/sonner/index.js";
	import FileIcon from "#lib/components/FileIcon.svelte";
	import ShareHeader from "#lib/components/share/ShareHeader.svelte";
	import DownloadIcon from "@lucide/svelte/icons/download";
	import LockIcon from "@lucide/svelte/icons/lock";
	import EyeIcon from "@lucide/svelte/icons/eye";
	import FolderIcon from "@lucide/svelte/icons/folder";
	import type { FileInfo } from "#lib/types.js";
	import { canPreview } from "#lib/preview.js";
	import { encodeFilePath, rowKey } from "#lib/utils.ts";
	import { formatFileSize } from "#lib/utils/format.js";
	import PreviewModal from "#lib/components/preview/PreviewModal.svelte";
	import EmptyState from "#lib/components/EmptyState.svelte";

	const token = $derived(page.params.token);
	const safeToken = $derived(encodeURIComponent(token ?? ""));

	let loading = $state(true);
	let error = $state("");
	let passwordRequired = $state(false);
	let password = $state("");
	let verifying = $state(false);
	let verifyError = $state("");

	let fileName = $state("");
	let isDir = $state(false);
	let mimeType = $state("");
	let fileSize = $state(0);
	let items = $state<FileInfo[]>([]);
	let expiresAt = $state(0);

	let showPreview = $state(false);
	let previewItem = $state<FileInfo>({ name: "", path: "", isDir: false, size: 0, modTime: 0, mimeType: "" });
	let previewOpen = $state(false);

	const fileInfo: FileInfo = $derived({ name: fileName, path: "", isDir: false, size: fileSize, modTime: 0, mimeType });
	const previewable = $derived(!isDir && fileName && canPreview(fileInfo));

	const lastDot = $derived(fileName.lastIndexOf("."));
	const ext = $derived(!isDir && lastDot > 0 ? fileName.slice(lastDot + 1, lastDot + 5).toUpperCase() : null);

	const totalSize = $derived(items.reduce((sum, i) => sum + (i.isDir ? 0 : i.size || 0), 0));

	function stripLeadingSlash(p: string): string {
		return p.replace(/^\/+/, "");
	}

	function rawUrl(subPath?: string) {
		if (subPath) {
			return `/api/public/s/${safeToken}/raw/${encodeFilePath(stripLeadingSlash(subPath))}`;
		}
		return `/api/public/s/${safeToken}/raw`;
	}

	function downloadUrl(subPath?: string) {
		if (subPath) {
			return `/api/public/s/${safeToken}/dl/${encodeFilePath(stripLeadingSlash(subPath))}`;
		}
		return `/api/public/s/${safeToken}/dl`;
	}

	function streamBase() {
		return `/api/public/s/${safeToken}/stream`;
	}

	function formatRelativeExpiry(ts: number): string {
		const nowSec = Date.now() / 1000;
		const diff = ts - nowSec;
		if (diff <= 0) return "soon";
		const days = diff / 86400;
		if (days >= 2) return `in ${Math.round(days)} days`;
		if (days >= 1) return "in 1 day";
		const hours = diff / 3600;
		if (hours >= 2) return `in ${Math.round(hours)} hours`;
		if (hours >= 1) return "in 1 hour";
		const minutes = diff / 60;
		if (minutes >= 1) return `in ${Math.round(minutes)} minutes`;
		return "soon";
	}

	function openItem(item: FileInfo) {
		if (item.isDir) return;
		if (canPreview(item)) {
			previewItem = item;
			previewOpen = true;
			return;
		}
		downloadItem(item);
	}

	function downloadItem(item: FileInfo) {
		const a = document.createElement("a");
		a.href = downloadUrl(item.path);
		a.download = item.name;
		a.target = "_blank";
		document.body.appendChild(a);
		a.click();
		document.body.removeChild(a);
	}

	// Navigation generation: bumped whenever the token-driven $effect fires;
	// in-flight loads check it after each await so a token change mid-load
	// can't write the old token's data onto the new token's reactive state.
	let navGen = 0;

	$effect(() => {
		if (!token) return;
		const myGen = ++navGen;
		loadShare(myGen);
	});

	async function loadShare(myGen: number) {
		loading = true;
		error = "";
		fileName = "";
		isDir = false;
		mimeType = "";
		fileSize = 0;
		items = [];
		expiresAt = 0;
		try {
			const res = await fetch(`/api/public/s/${safeToken}`);
			if (myGen !== navGen) return;
			if (!res.ok) {
				const data = await res.json().catch(() => ({ error: "Not found" }));
				if (myGen !== navGen) return;
				error = data.error || "Share not found";
				return;
			}
			const data = await res.json();
			if (myGen !== navGen) return;
			if (data.passwordRequired) {
				passwordRequired = true;
				return;
			}
			applyData(data);
		} catch {
			if (myGen !== navGen) return;
			error = "Failed to load share";
		} finally {
			if (myGen === navGen) loading = false;
		}
	}

	// An unlocked share locks again after an hour, or when the server restarts
	async function recheckAccess() {
		if (loading || error || passwordRequired || document.hidden) return;
		const myGen = navGen;
		const locked = await fetch(`/api/public/s/${safeToken}`)
			.then(async (res) => res.ok && !!(await res.json()).passwordRequired)
			.catch(() => false);
		if (!locked || myGen !== navGen) return;
		previewOpen = false;
		showPreview = false;
		passwordRequired = true;
		password = "";
		verifyError = "";
	}

	$effect(() => {
		const timer = setInterval(recheckAccess, 60_000);
		document.addEventListener("visibilitychange", recheckAccess);
		return () => {
			clearInterval(timer);
			document.removeEventListener("visibilitychange", recheckAccess);
		};
	});

	async function verifyPassword(e: SubmitEvent) {
		e.preventDefault();
		verifying = true;
		verifyError = "";
		try {
			const res = await fetch(`/api/public/s/${safeToken}/verify`, {
				method: "POST",
				headers: { "Content-Type": "application/json" },
				body: JSON.stringify({ password }),
			});
			if (!res.ok) {
				const data = await res.json().catch(() => ({ error: "Verification failed" }));
				verifyError = data.error || "Incorrect password";
				password = "";
				return;
			}
			const data = await res.json();
			passwordRequired = false;
			applyData(data);
		} catch {
			verifyError = "Verification failed";
		} finally {
			verifying = false;
		}
	}

	function applyData(data: any) {
		fileName = data.fileName;
		isDir = data.isDir;
		mimeType = data.mimeType || "";
		fileSize = data.size || 0;
		items = data.items || [];
		expiresAt = data.expiresAt || 0;
	}
</script>

{#if passwordRequired}
	<div class="flex min-h-screen flex-col">
		<ShareHeader token={token ?? ""} />
		<main class="flex flex-1 items-center justify-center px-4 py-10">
			<Card.Root class="w-full max-w-sm">
				<Card.Header>
					<Card.Title class="flex items-center gap-2.5 text-[15px] font-semibold tracking-[-0.01em]">
						<span class="grid size-7 place-items-center rounded-lg bg-muted text-accent-brand">
							<LockIcon class="size-3.5" />
						</span>
						Password Required
					</Card.Title>
					<Card.Description>Enter the password you were given. If it isn't accepted or you have none, the link may have expired or been revoked.</Card.Description>
				</Card.Header>
				<Card.Content>
					<form onsubmit={verifyPassword} class="grid gap-4">
						<div class="grid gap-2">
							<Label for="share-pw">Password</Label>
							<Input
								id="share-pw"
								type="password"
								bind:value={password}
								required
								autofocus
							/>
						</div>
						{#if verifyError}
							<p class="text-sm text-destructive">{verifyError}</p>
						{/if}
						<Button type="submit" size="lg" class="w-full" disabled={verifying}>
							{verifying ? "Verifying…" : "Unlock"}
						</Button>
					</form>
				</Card.Content>
			</Card.Root>
		</main>
	</div>
{:else if isDir}
	<div class="flex min-h-screen flex-col">
		<ShareHeader token={token ?? ""} />
		<main class="flex flex-1 flex-col items-center gap-4 px-4 py-10">
			<div class="flex w-full max-w-3xl flex-col gap-4">
				<div class="flex flex-col gap-3 rounded-xl border border-border bg-card p-[14px] md:flex-row md:items-center md:justify-between">
					<div class="flex min-w-0 items-center gap-3">
						<FolderIcon class="size-5 shrink-0 text-accent-brand" strokeWidth={2} />
						<div class="min-w-0">
							<div class="truncate text-[15px] font-medium" title={fileName}>{fileName}</div>
							<div class="text-meta tabular-nums text-muted-foreground">
								{items.length} item{items.length !== 1 ? "s" : ""} · {formatFileSize(totalSize)}
							</div>
						</div>
					</div>
					<Button href={`/api/public/s/${safeToken}/zip`} download class="w-full shrink-0 md:w-auto">
						<DownloadIcon class="mr-2 size-4" />
						Download All
					</Button>
				</div>

				{#if items.length === 0}
					<div class="rounded-xl border border-border bg-card">
						<EmptyState title="This folder is empty" />
					</div>
				{:else}
					<div class="flex flex-col overflow-hidden rounded-xl border border-border bg-card">
						<div class="hidden border-b border-border px-[14px] py-2.5 text-[11px] font-semibold tracking-wider text-muted-foreground uppercase md:grid md:grid-cols-[minmax(0,1fr)_100px_40px] md:gap-3">
							<div>Name</div>
							<div class="text-right">Size</div>
							<div></div>
						</div>
						{#each items as item, i (rowKey(item.path, i))}
							{@const itemLastDot = item.name.lastIndexOf(".")}
							{@const itemExt = !item.isDir && itemLastDot > 0 ? item.name.slice(itemLastDot + 1, itemLastDot + 5).toUpperCase() : null}
							{#if item.isDir}
								<div class="grid grid-cols-[1fr_auto] items-center gap-3 border-b border-border px-[14px] py-3.5 text-muted-foreground last:border-b-0 md:grid-cols-[minmax(0,1fr)_100px_40px] md:py-[11px]">
									<div class="flex min-w-0 items-center gap-3">
										<FileIcon
											isDir={true}
											class="size-6 shrink-0 text-accent-brand md:size-5"
											strokeWidth={1.4}
										/>
										<span class="truncate text-[15px]" title={item.name}>{item.name}</span>
									</div>
									<div class="hidden text-right text-meta tabular-nums md:block">·</div>
									<div class="hidden md:block"></div>
								</div>
							{:else}
								<div class="grid w-full grid-cols-[1fr_auto] items-center border-b border-border transition-colors last:border-b-0 hover:bg-muted md:grid-cols-[minmax(0,1fr)_40px] md:pr-[14px]">
								<button
									type="button"
									onclick={() => openItem(item)}
									class="grid min-w-0 grid-cols-[1fr_auto] items-center gap-3 px-[14px] py-3.5 text-left md:grid-cols-[minmax(0,1fr)_100px] md:py-[11px] md:pr-3"
								>
									<div class="flex min-w-0 items-center gap-3">
										<FileIcon
											mimeType={item.mimeType}
											name={item.name}
											class="size-6 shrink-0 text-muted-foreground md:size-5"
											strokeWidth={1.4}
										/>
										<span class="truncate text-[15px] font-medium" title={item.name}>{item.name}</span>
										{#if itemExt}
											<span class="shrink-0 rounded-[5px] bg-muted px-1.5 py-0.5 font-mono text-[11px] font-medium tracking-[0.02em] text-muted-foreground">
												{itemExt}
											</span>
										{/if}
									</div>
									<div class="hidden text-right text-meta tabular-nums text-muted-foreground md:block">
										{formatFileSize(item.size)}
									</div>
								</button>
								<div class="hidden items-center justify-end md:flex">
									<button
										type="button"
										title="Download"
										aria-label="Download {item.name}"
										onclick={() => downloadItem(item)}
										class="cursor-pointer rounded-md p-1.5 text-muted-foreground outline-none transition-colors hover:bg-background hover:text-foreground focus-visible:ring-1 focus-visible:ring-ring"
									>
										<DownloadIcon class="size-4" />
									</button>
								</div>
								</div>
							{/if}
						{/each}
					</div>
				{/if}

				{#if expiresAt > 0}
					<div class="mt-2 text-center text-meta tabular-nums text-muted-foreground">
						Expires {formatRelativeExpiry(expiresAt)}
					</div>
				{/if}
			</div>
		</main>
	</div>
{:else}
	<div class="flex min-h-screen flex-col">
		<ShareHeader token={token ?? ""} />
		<main class="flex flex-1 items-center justify-center px-4 py-10">
			<div class="flex w-full max-w-sm flex-col gap-4">
				{#if loading}
					<Card.Root>
						<Card.Content class="py-10 text-center text-[15px] text-muted-foreground">
							Loading…
						</Card.Content>
					</Card.Root>
				{:else if error}
					<Card.Root>
						<Card.Content class="flex flex-col items-center gap-2 py-10 text-center">
							<h1 class="text-lg font-bold tracking-[-0.01em]">Couldn't load this share</h1>
							<p class="text-meta text-muted-foreground">
								{error}. This is usually temporary.
							</p>
							<Button variant="outline" size="sm" class="mt-2" onclick={() => loadShare(++navGen)}>Retry</Button>
						</Card.Content>
					</Card.Root>
				{:else}
					<Card.Root>
						<Card.Content class="flex flex-col gap-5 py-6">
							<div class="flex flex-col items-center gap-3 text-center">
								<div class="flex size-16 items-center justify-center rounded-xl bg-muted text-muted-foreground">
									<FileIcon {mimeType} name={fileName} class="size-8" strokeWidth={1.2} />
								</div>
								<div class="flex min-w-0 flex-col items-center gap-1">
									<div class="w-full truncate text-[15px] font-medium" title={fileName}>{fileName}</div>
									<div class="flex items-center gap-2 text-meta tabular-nums text-muted-foreground">
										{#if ext}
											<span class="rounded-[5px] bg-muted px-1.5 py-0.5 font-mono text-[11px] font-medium tracking-[0.02em]">
												{ext}
											</span>
										{/if}
										<span>{formatFileSize(fileSize)}</span>
									</div>
								</div>
							</div>
							<div class="flex flex-col gap-2">
								{#if previewable}
									<Button size="lg" class="w-full" onclick={() => showPreview = true}>
										<EyeIcon class="mr-2 size-4" />
										Preview
									</Button>
								{/if}
								<Button href={downloadUrl()} download variant={previewable ? "outline" : "default"} size="lg" class="w-full">
									<DownloadIcon class="mr-2 size-4" />
									Download
								</Button>
							</div>
						</Card.Content>
					</Card.Root>
					{#if expiresAt > 0}
						<div class="mt-2 text-center text-meta tabular-nums text-muted-foreground">
							Expires {formatRelativeExpiry(expiresAt)}
						</div>
					{/if}
				{/if}
			</div>
		</main>
	</div>
{/if}

{#if previewOpen}
	<PreviewModal
		bind:file={previewItem}
		items={items.filter((i) => !i.isDir)}
		onclose={() => previewOpen = false}
		url={rawUrl(previewItem.path)}
		downloadUrl={downloadUrl(previewItem.path)}
		streamBase={streamBase()}
	/>
{:else if showPreview}
	<PreviewModal
		file={fileInfo}
		items={[]}
		onclose={() => showPreview = false}
		url={rawUrl()}
		downloadUrl={downloadUrl()}
		streamBase={streamBase()}
	/>
{/if}
<Toaster />
