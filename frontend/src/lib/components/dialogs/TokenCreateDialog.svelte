<script lang="ts">
	import { onDestroy } from "svelte";
	import * as Dialog from "#lib/components/ui/dialog/index.js";
	import * as Select from "#lib/components/ui/select/index.js";
	import { Button } from "#lib/components/ui/button/index.js";
	import { Input } from "#lib/components/ui/input/index.js";
	import { Label } from "#lib/components/ui/label/index.js";
	import { createToken } from "#lib/api/tokens.js";
	import { toast } from "svelte-sonner";
	import CheckIcon from "@lucide/svelte/icons/check";
	import CopyIcon from "@lucide/svelte/icons/copy";
	import KeyRoundIcon from "@lucide/svelte/icons/key-round";
	import type { PersonalAccessToken, TokenScope } from "#lib/types.js";
	import { formatAbsoluteDate } from "#lib/utils/format.js";
	import { copyToClipboard } from "#lib/utils/clipboard.js";

	let {
		open = $bindable(false),
		oncreated,
	}: {
		open: boolean;
		oncreated?: (token: PersonalAccessToken) => void;
	} = $props();

	let name = $state("");
	let scope = $state<string>("full");
	let expiryOption = $state<string>("90");
	let password = $state("");
	let submitting = $state(false);
	let createdToken = $state<PersonalAccessToken | null>(null);
	let closeEnabled = $state(false);
	let copied = $state(false);
	let copiedTimer: ReturnType<typeof setTimeout>;
	let tokenInput: HTMLInputElement | null = $state(null);

	onDestroy(() => clearTimeout(copiedTimer));

	const scopeOptions: { value: TokenScope; label: string; description: string }[] = [
		{ value: "read", label: "Read-only", description: "GET requests only: listing, download, preview" },
		{ value: "upload", label: "Upload + list", description: "Upload and create folders, and read everything: list, download and preview any file" },
		{ value: "full", label: "Full access", description: "Read, upload, move, rename and trash. Can't delete permanently, create share links, or change settings and tokens" },
	];

	const expiryOptions: { value: string; label: string }[] = [
		{ value: "7", label: "7 days" },
		{ value: "30", label: "30 days" },
		{ value: "60", label: "60 days" },
		{ value: "90", label: "90 days" },
		{ value: "180", label: "180 days" },
		{ value: "365", label: "1 year" },
		{ value: "730", label: "2 years" },
		{ value: "none", label: "Never" },
	];

	const selectedScopeLabel = $derived(
		scopeOptions.find((o) => o.value === scope)?.label ?? "Full access"
	);

	const selectedExpiryLabel = $derived(
		expiryOptions.find((o) => o.value === expiryOption)?.label ?? "90 days"
	);

	$effect(() => {
		if (open) {
			name = "";
			scope = "full";
			expiryOption = "90";
			password = "";
			submitting = false;
			createdToken = null;
			closeEnabled = false;
			copied = false;
			clearTimeout(copiedTimer);
		}
	});

	$effect(() => {
		if (createdToken && tokenInput) {
			tokenInput.focus({ preventScroll: true });
			tokenInput.select();
			tokenInput.scrollLeft = 0;
			const timer = setTimeout(() => {
				closeEnabled = true;
			}, 2000);
			return () => clearTimeout(timer);
		}
	});

	async function submit() {
		const trimmed = name.trim();
		if (!trimmed) {
			toast.error("Name is required");
			return;
		}
		let expiresAt: number | null = null;
		if (expiryOption !== "none") {
			const days = parseInt(expiryOption, 10);
			expiresAt = Math.floor((Date.now() + days * 86400 * 1000) / 1000);
		}

		submitting = true;
		try {
			const tok = await createToken({ name: trimmed, scope: scope as TokenScope, expiresAt, password });
			password = "";
			createdToken = tok;
			oncreated?.(tok);
			toast.success("Token created");
		} catch (e) {
			toast.error(e instanceof Error ? e.message : "Failed to create token");
		} finally {
			submitting = false;
		}
	}

	async function copyToken() {
		if (!createdToken?.token) return;
		try {
			await copyToClipboard(createdToken.token, tokenInput ?? undefined);
			copied = true;
			clearTimeout(copiedTimer);
			copiedTimer = setTimeout(() => (copied = false), 2000);
		} catch {
			toast.error("Couldn't copy. Select the token and copy manually");
		}
	}

	function scopeLabel(s: TokenScope): string {
		return scopeOptions.find((o) => o.value === s)?.label ?? s;
	}

	function formatExpiryDisplay(): string {
		if (!createdToken?.expiresAt) return "Never";
		return formatAbsoluteDate(createdToken.expiresAt);
	}
</script>

<Dialog.Root bind:open>
	<Dialog.Content
		class="sm:max-w-md"
		escapeKeydownBehavior={createdToken || submitting ? "ignore" : "close"}
		interactOutsideBehavior={createdToken || submitting ? "ignore" : "close"}
		showCloseButton={!createdToken && !submitting}
		onInteractOutside={(e: Event) => { if (createdToken || submitting) e.preventDefault(); }}
	>
		{#if createdToken}
			<Dialog.Header>
				<Dialog.Title class="flex items-center gap-2">
					<KeyRoundIcon class="size-4" />
					Token Created
				</Dialog.Title>
				<Dialog.Description>
					Copy this token now. It will not be shown again.
				</Dialog.Description>
			</Dialog.Header>

			<div class="flex flex-col gap-4">
				<div class="flex gap-2">
					<Input
						bind:ref={tokenInput}
						value={createdToken.token ?? ""}
						readonly
						class="font-mono"
					/>
					<Button variant="outline" size="icon" onclick={copyToken} class="shrink-0" aria-label={copied ? "Copied" : "Copy token"}>
						{#if copied}
							<CheckIcon class="size-4" />
						{:else}
							<CopyIcon class="size-4" />
						{/if}
					</Button>
				</div>

				<div class="rounded-lg border border-border bg-background p-3 space-y-2 text-sm">
					<div class="flex justify-between gap-3">
						<span class="text-muted-foreground">Name</span>
						<span class="truncate text-right">{createdToken.name}</span>
					</div>
					<div class="flex justify-between gap-3">
						<span class="text-muted-foreground">Scope</span>
						<span class="text-meta">{scopeLabel(createdToken.scope)}</span>
					</div>
					<div class="flex justify-between gap-3">
						<span class="text-muted-foreground">Expires</span>
						<span class="text-meta tabular-nums">{formatExpiryDisplay()}</span>
					</div>
				</div>
			</div>

			<Dialog.Footer>
				<Button onclick={() => (open = false)} disabled={!closeEnabled}>
					Close
				</Button>
			</Dialog.Footer>
		{:else}
			<Dialog.Header>
				<Dialog.Title class="flex items-center gap-2">
					<KeyRoundIcon class="size-4" />
					Create Personal Access Token
				</Dialog.Title>
				<Dialog.Description>
					For authenticating scripts and automation against the Onyx API.
				</Dialog.Description>
			</Dialog.Header>

			<div class="flex flex-col gap-4">
				<div class="space-y-2">
					<Label for="token-name">Name</Label>
					<Input
						id="token-name"
						bind:value={name}
						placeholder="e.g. Backup script"
						maxlength={100}
					/>
				</div>

				<div class="space-y-2">
					<Label>Scope</Label>
					<Select.Root type="single" bind:value={scope}>
						<Select.Trigger>{selectedScopeLabel}</Select.Trigger>
						<Select.Content>
							{#each scopeOptions as opt}
								<Select.Item value={opt.value}>{opt.label}</Select.Item>
							{/each}
						</Select.Content>
					</Select.Root>
					<p class="text-xs text-muted-foreground">
						{scopeOptions.find((o) => o.value === scope)?.description}
					</p>
				</div>

				<div class="space-y-2">
					<Label>Expiration</Label>
					<Select.Root type="single" bind:value={expiryOption}>
						<Select.Trigger>{selectedExpiryLabel}</Select.Trigger>
						<Select.Content>
							{#each expiryOptions as opt}
								<Select.Item value={opt.value}>{opt.label}</Select.Item>
							{/each}
						</Select.Content>
					</Select.Root>
				</div>

				<div class="space-y-2">
					<Label for="token-password">Your password</Label>
					<Input
						id="token-password"
						type="password"
						autocomplete="current-password"
						bind:value={password}
					/>
				</div>
			</div>

			<Dialog.Footer>
				<Button variant="outline" onclick={() => (open = false)} disabled={submitting}>
					Cancel
				</Button>
				<Button onclick={submit} loading={submitting} disabled={!name.trim() || !password}>
					{submitting ? "Creating…" : "Create Token"}
				</Button>
			</Dialog.Footer>
		{/if}
	</Dialog.Content>
</Dialog.Root>
