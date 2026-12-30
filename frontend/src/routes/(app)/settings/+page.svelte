<script lang="ts">
	import { onDestroy, onMount } from "svelte";
	import { toast } from "svelte-sonner";
	import {
		getSettings,
		updateSettings,
		changePassword,
		type SettingsMeta,
	} from "#lib/api/settings.ts";
	import { shareCount } from "#lib/api/shares.ts";
	import { versionCount } from "#lib/api/versions.ts";
	import { listTokens, revokeToken } from "#lib/api/tokens.ts";
	import { sharesEnabled } from "#lib/stores/sharesEnabled.svelte.js";
	import { trashEnabled } from "#lib/stores/trashEnabled.svelte.js";
	import { versioningEnabled } from "#lib/stores/versioningEnabled.svelte.js";
	import { Switch } from "#lib/components/ui/switch/index.js";
	import { Input } from "#lib/components/ui/input/index.js";
	import { Label } from "#lib/components/ui/label/index.js";
	import { Button } from "#lib/components/ui/button/index.js";
	import * as Select from "#lib/components/ui/select/index.js";
	import * as AlertDialog from "#lib/components/ui/alert-dialog/index.js";
	import { Checkbox } from "#lib/components/ui/checkbox/index.js";
	import TokenCreateDialog from "#lib/components/dialogs/TokenCreateDialog.svelte";
	import type { PersonalAccessToken, TokenScope } from "#lib/types.js";
	import HistoryIcon from "@lucide/svelte/icons/history";
	import Trash2Icon from "@lucide/svelte/icons/trash-2";
	import Link2Icon from "@lucide/svelte/icons/link-2";
	import UploadIcon from "@lucide/svelte/icons/upload";
	import PlayIcon from "@lucide/svelte/icons/play";
	import ShieldIcon from "@lucide/svelte/icons/shield";
	import KeyRoundIcon from "@lucide/svelte/icons/key-round";
	import ServerIcon from "@lucide/svelte/icons/server";
	import InfoIcon from "@lucide/svelte/icons/info";
	import XIcon from "@lucide/svelte/icons/x";
	import ChevronLeftIcon from "@lucide/svelte/icons/chevron-left";
	import ChevronRightIcon from "@lucide/svelte/icons/chevron-right";
	import type { Snippet } from "svelte";
	import { changes } from "#lib/changes.ts";
	import { viewport } from "#lib/stores/viewport.svelte.js";
	import LoadingState from "#lib/components/LoadingState.svelte";
	import EmptyState from "#lib/components/EmptyState.svelte";
	import { formatAbsoluteDate } from "#lib/utils/format.js";

	type IconComponent = typeof HistoryIcon;

	const MIN_PASSWORD_LENGTH = 8;
	const numInputClass = "w-[110px] tabular-nums";

	type SectionKey =
		| "versioning"
		| "trash"
		| "sharing"
		| "uploads"
		| "playback"
		| "security"
		| "tokens"
		| "advanced"
		| "about";

	const sections: { key: SectionKey; label: string; icon: IconComponent; desc: string }[] = [
		{
			key: "versioning",
			label: "Versioning",
			icon: HistoryIcon,
			desc: "Keep previous versions of files on save.",
		},
		{
			key: "trash",
			label: "Trash",
			icon: Trash2Icon,
			desc: "Hold deleted files for recovery before permanent deletion.",
		},
		{
			key: "sharing",
			label: "Sharing",
			icon: Link2Icon,
			desc: "Allow creating public share links for files.",
		},
		{
			key: "uploads",
			label: "Uploads",
			icon: UploadIcon,
			desc: "Limits applied to incoming file uploads.",
		},
		{
			key: "playback",
			label: "Playback",
			icon: PlayIcon,
			desc: "Defaults for in-browser video playback.",
		},
		{
			key: "security",
			label: "Security",
			icon: ShieldIcon,
			desc: "Session lifetime and admin password.",
		},
		{
			key: "tokens",
			label: "Tokens",
			icon: KeyRoundIcon,
			desc: "Personal access tokens for scripts and automation.",
		},
		{
			key: "advanced",
			label: "Advanced",
			icon: ServerIcon,
			desc: "Server configuration that takes effect on restart.",
		},
		{
			key: "about",
			label: "About",
			icon: InfoIcon,
			desc: "License, copyright, and source.",
		},
	];

	const caps: Record<string, { min: number; max: number; label: string }> = {
		"versions.max_count": { min: 0, max: 100, label: "Max versions" },
		"versions.max_age": { min: 0, max: 8760, label: "Max version age" },
		"versions.max_file_size": { min: 0, max: 20480, label: "Max file size to version" },
		"versions.max_storage": { min: 0, max: 20480, label: "Max version storage" },
		"trash.purge_age": { min: 0, max: 365, label: "Trash purge age" },
		"trash.max_size": { min: 0, max: 102400, label: "Max trash size" },
		"session.lifetime": { min: 1, max: 720, label: "Session lifetime" },
		"upload.max_size": { min: 0, max: 102400, label: "Max file size" },
		"server.listen_port": { min: 1024, max: 65535, label: "Listen port" },
	};

	let section = $state<SectionKey>("versioning");
	let settings = $state<Record<string, string>>({});
	let meta = $state<SettingsMeta>({ envOverrides: {}, activeListenPort: "8080", activeTLS: false });
	let loading = $state(true);

	let currentPassword = $state("");
	let newPassword = $state("");
	let confirmPassword = $state("");
	let revokeTokensToo = $state(true);
	let changingPassword = $state(false);

	let shareDisableConfirmOpen = $state(false);
	let versionDisableConfirmOpen = $state(false);
	// True while a disable-confirm is open and undecided; Escape/outside close then reverts
	let shareDisableAsking = false;
	let versionDisableAsking = false;
	let togglingShare = false;
	let togglingVersion = false;
	let versioningChecked = $state(false);
	let sharingChecked = $state(false);
	let trashChecked = $state(false);
	let debounceTimers: Record<string, ReturnType<typeof setTimeout>> = {};

	let tokens = $state<PersonalAccessToken[]>([]);
	let tokenMax = $state(50);
	let tokensLoading = $state(false);
	let tokenCreateOpen = $state(false);
	let tokenRevokeConfirmOpen = $state(false);
	let tokenToRevoke = $state<PersonalAccessToken | null>(null);

	let navStripEl = $state<HTMLElement | null>(null);
	let mobileShowIndex = $state(true);

	const currentSection = $derived(sections.find((s) => s.key === section)!);

	function selectSection(next: SectionKey) {
		section = next;
		mobileShowIndex = false;
		if (next === "tokens" && tokens.length === 0 && !tokensLoading) loadTokens();
	}

	$effect(() => {
		const target = section;
		if (!navStripEl) return;
		const btn = navStripEl.querySelector<HTMLElement>(`[data-section="${target}"]`);
		btn?.scrollIntoView({ inline: "center", block: "nearest", behavior: "smooth" });
	});

	let loadError = $state(false);
	let tokensError = $state(false);

	async function loadSettings() {
		loading = true;
		loadError = false;
		try {
			const res = await getSettings();
			settings = res.values;
			meta = res.meta;
			versioningChecked = settings["versions.enabled"] === "true";
			sharingChecked = settings["shares.enabled"] === "true";
			trashChecked = settings["trash.enabled"] === "true";
		} catch {
			loadError = true;
		} finally {
			loading = false;
		}
	}

	onMount(() => { loadSettings(); });

	// Values typed or toggled but still inside the 500ms debounce
	const pendingValues: Record<string, string> = {};
	// Each pending key's value before the edit, to roll back a rejected save
	const pendingPrev: Record<string, string | undefined> = {};

	// Leaving the page must flush, not drop, pending saves: the stores already show the new value
	onDestroy(() => {
		for (const t of Object.values(debounceTimers)) clearTimeout(t);
		if (Object.keys(pendingValues).length > 0) {
			void persist({ ...pendingValues }, { ...pendingPrev });
		}
	});

	// Re-align the global stores with the server after a rejected optimistic save
	function syncStores() {
		sharesEnabled.set(settings["shares.enabled"] === "true");
		versioningEnabled.set(settings["versions.enabled"] === "true");
		trashEnabled.set(settings["trash.enabled"] === "true");
	}

	function syncMirrors() {
		if (!togglingVersion) versioningChecked = settings["versions.enabled"] === "true";
		if (!togglingShare) sharingChecked = settings["shares.enabled"] === "true";
		trashChecked = settings["trash.enabled"] === "true";
	}

	// True if the refresh landed
	async function refreshSettingsQuiet(): Promise<boolean> {
		try {
			const res = await getSettings();
			// Keep edits that are typed but not saved yet
			settings = { ...res.values, ...pendingValues };
			meta = res.meta;
			loadError = false;
			syncMirrors();
			return true;
		} catch {
			// silent: background refresh shouldn't toast
			return false;
		}
	}

	// Save then report; on rejection resync from the server, or roll back if it is unreachable
	async function persist(updates: Record<string, string>, prev: Record<string, string | undefined>, onSettled?: () => void) {
		let rejected = false;
		try {
			const result = await updateSettings(updates);
			if (result.errors && Object.keys(result.errors).length > 0) {
				toast.error(Object.values(result.errors)[0]);
				rejected = true;
			} else if ("server.listen_port" in updates || "server.tls_enabled" in updates) {
				toast.success("Saved. Restart server to apply");
			} else {
				// FolderConflictDialog quotes this cap; refresh so it isn't stale
				if ("versions.max_file_size" in updates) versioningEnabled.refresh();
				toast.success("Saved");
			}
		} catch {
			toast.error("Failed to save setting");
			rejected = true;
		} finally {
			onSettled?.();
		}
		if (!rejected) return;
		if (!(await refreshSettingsQuiet())) {
			for (const [k, v] of Object.entries(prev)) {
				if (v === undefined) delete settings[k];
				else settings[k] = v;
			}
			syncMirrors();
		}
		syncStores();
	}

	// Matches the server cap, which counts only unexpired tokens
	const activeTokenCount = $derived(
		tokens.filter((t) => !t.expiresAt || t.expiresAt * 1000 >= Date.now()).length,
	);

	async function refreshTokensQuiet() {
		// Skip the round trip when the tokens section has never been opened;
		// background change-feed signals shouldn't pull data the user can't see.
		if (tokens.length === 0 && section !== "tokens") return;
		try {
			const res = await listTokens();
			tokens = res.tokens ?? [];
			tokenMax = res.max;
			tokensError = false;
		} catch {
			// silent: background refresh shouldn't toast
		}
	}

	$effect(() => {
		const offSettings = changes.on("settings.changed", refreshSettingsQuiet);
		const offTokens = changes.on("token.changed", refreshTokensQuiet);
		const offBehind = changes.onBehind(() => {
			refreshSettingsQuiet();
			refreshTokensQuiet();
		});
		return () => {
			offSettings();
			offTokens();
			offBehind();
		};
	});

	function save(key: string, value: string) {
		if (!(key in pendingPrev)) pendingPrev[key] = settings[key];
		settings[key] = value;
		pendingValues[key] = value;
		if (debounceTimers[key]) clearTimeout(debounceTimers[key]);
		debounceTimers[key] = setTimeout(() => {
			const prev = pendingPrev[key];
			delete pendingValues[key];
			delete pendingPrev[key];
			void persist({ [key]: value }, { [key]: prev }, () => {
				if (key === "shares.enabled") togglingShare = false;
				if (key === "versions.enabled") togglingVersion = false;
			});
		}, 500);
	}

	function toggleBool(key: string, checked: boolean) {
		save(key, checked ? "true" : "false");
		if (key === "shares.enabled") {
			sharesEnabled.set(checked);
			sharingChecked = checked;
		}
		if (key === "versions.enabled") {
			versioningEnabled.set(checked);
			versioningChecked = checked;
		}
		if (key === "trash.enabled") {
			trashEnabled.set(checked);
			trashChecked = checked;
		}
	}

	async function handleShareToggle(checked: boolean) {
		if (checked) {
			toggleBool("shares.enabled", true);
			return;
		}
		togglingShare = true;
		try {
			const res = await shareCount();
			// Turned back on meanwhile
			if (sharingChecked) return;
			if (res.count === 0) {
				toggleBool("shares.enabled", false);
				return;
			}
		} catch {
			// Unknown count: confirm anyway rather than delete links unasked
		}
		shareDisableAsking = true;
		shareDisableConfirmOpen = true;
	}

	function confirmDisableSharing() {
		shareDisableAsking = false;
		shareDisableConfirmOpen = false;
		toggleBool("shares.enabled", false);
	}

	function cancelDisableSharing() {
		shareDisableAsking = false;
		shareDisableConfirmOpen = false;
		togglingShare = false;
		sharingChecked = true;
	}

	async function handleVersionToggle(checked: boolean) {
		if (checked) {
			toggleBool("versions.enabled", true);
			return;
		}
		togglingVersion = true;
		try {
			const res = await versionCount();
			// Turned back on meanwhile
			if (versioningChecked) return;
			if (res.count === 0) {
				toggleBool("versions.enabled", false);
				return;
			}
		} catch {
			// Unknown count: confirm anyway rather than purge versions unasked
		}
		versionDisableAsking = true;
		versionDisableConfirmOpen = true;
	}

	function confirmDisableVersioning() {
		versionDisableAsking = false;
		versionDisableConfirmOpen = false;
		toggleBool("versions.enabled", false);
	}

	function cancelDisableVersioning() {
		versionDisableAsking = false;
		versionDisableConfirmOpen = false;
		togglingVersion = false;
		versioningChecked = true;
	}

	// NaN unless raw is a whole number; parseInt would read "1e5" as 1
	function parseWhole(raw: string): number {
		const n = raw.trim() === "" ? NaN : Number(raw);
		return Number.isInteger(n) ? n : NaN;
	}

	// Limits whose next pass deletes whatever no longer fits; 0 means no limit
	const purgingLimits: Record<string, string> = {
		"versions.max_count": "Older versions beyond the new limit",
		"versions.max_age": "Versions older than the new limit",
		"versions.max_storage": "The oldest versions, until the rest fit,",
		"trash.purge_age": "Trashed items older than the new limit",
		"trash.max_size": "The oldest trashed items, until the rest fit,",
	};
	let limitToConfirm = $state<{ key: string; value: string } | null>(null);
	let limitConfirmOpen = $state(false);

	function saveLimit(key: string, value: string) {
		const from = parseInt(settings[key] ?? "0");
		const to = parseInt(value);
		if (key in purgingLimits && to > 0 && (from === 0 || to < from)) {
			limitToConfirm = { key, value };
			limitConfirmOpen = true;
			return;
		}
		save(key, value);
	}

	function confirmLimit() {
		if (limitToConfirm) save(limitToConfirm.key, limitToConfirm.value);
		limitToConfirm = null;
		limitConfirmOpen = false;
	}

	// Put the typed number back to the saved one
	function cancelLimit() {
		limitToConfirm = null;
		limitResets++;
	}
	let limitResets = $state(0);

	function validateAndSaveInt(key: string, raw: string) {
		const n = parseWhole(raw);
		const cap = caps[key];
		if (!cap) return;
		if (isNaN(n)) {
			toast.error(`${cap.label} must be a whole number`);
			return;
		}
		if (n < cap.min) {
			toast.error(`${cap.label} must be at least ${cap.min}`);
			return;
		}
		if (n > cap.max) {
			toast.error(`${cap.label} cannot exceed ${cap.max.toLocaleString()}`);
			return;
		}
		saveLimit(key, String(n));
	}

	function validateAndSaveDuration(key: string, raw: string) {
		const n = parseWhole(raw);
		const cap = caps[key];
		if (!cap) return;
		if (isNaN(n)) {
			toast.error(`${cap.label} must be a whole number`);
			return;
		}
		if (n < cap.min) {
			toast.error(`${cap.label} must be at least ${cap.min} hour`);
			return;
		}
		if (n > cap.max) {
			toast.error(`${cap.label} cannot exceed ${cap.max.toLocaleString()} hours`);
			return;
		}
		saveLimit(key, `${n}h`);
	}

	function validateAndSaveMB(key: string, raw: string) {
		const n = parseWhole(raw);
		const cap = caps[key];
		if (!cap) return;
		if (isNaN(n)) {
			toast.error(`${cap.label} must be a whole number`);
			return;
		}
		if (n < cap.min) {
			toast.error(`${cap.label} must be at least ${cap.min}`);
			return;
		}
		if (n > cap.max) {
			toast.error(`${cap.label} cannot exceed ${cap.max.toLocaleString()} MB`);
			return;
		}
		saveLimit(key, String(n * 1024 * 1024));
	}

	function durationToHours(val: string): number {
		if (!val) return 0;
		const match = val.match(/^(\d+)h$/);
		return match ? parseInt(match[1]) : 0;
	}

	function durationToDays(val: string): number {
		return Math.round(durationToHours(val) / 24);
	}

	function validateAndSaveDurationDays(key: string, raw: string) {
		const n = parseWhole(raw);
		const cap = caps[key];
		if (!cap) return;
		if (isNaN(n)) {
			toast.error(`${cap.label} must be a whole number`);
			return;
		}
		if (n < cap.min) {
			toast.error(`${cap.label} must be at least ${cap.min} days`);
			return;
		}
		if (n > cap.max) {
			toast.error(`${cap.label} cannot exceed ${cap.max.toLocaleString()} days`);
			return;
		}
		saveLimit(key, `${n * 24}h`);
	}

	function bytesToMB(val: string): number {
		const n = parseInt(val);
		if (isNaN(n) || n === 0) return 0;
		return Math.round(n / (1024 * 1024));
	}

	const qualityOptions = [
		{ value: "0", label: "Unlimited (source)" },
		{ value: "2160", label: "2160p" },
		{ value: "1440", label: "1440p" },
		{ value: "1080", label: "1080p" },
		{ value: "720", label: "720p" },
		{ value: "480", label: "480p" },
	];

	function qualityLabel(value: string): string {
		return qualityOptions.find((o) => o.value === value)?.label ?? "1080p";
	}

	async function loadTokens() {
		tokensLoading = true;
		tokensError = false;
		try {
			const res = await listTokens();
			tokens = res.tokens ?? [];
			tokenMax = res.max;
		} catch {
			tokensError = true;
		} finally {
			tokensLoading = false;
		}
	}

	function handleTokenCreated(tok: PersonalAccessToken) {
		// The change feed may have listed it already
		tokens = [tok, ...tokens.filter((t) => t.id !== tok.id)];
	}

	function askRevokeToken(tok: PersonalAccessToken) {
		tokenToRevoke = tok;
		tokenRevokeConfirmOpen = true;
	}

	async function confirmRevokeToken() {
		if (!tokenToRevoke) return;
		const id = tokenToRevoke.id;
		tokenRevokeConfirmOpen = false;
		tokenToRevoke = null;
		try {
			await revokeToken(id);
			tokens = tokens.filter((t) => t.id !== id);
			toast.success("Token revoked");
		} catch (e) {
			toast.error(e instanceof Error ? e.message : "Failed to revoke token");
		}
	}

	function scopeBadgeLabel(s: TokenScope): string {
		if (s === "read") return "Read-only";
		if (s === "upload") return "Upload + list";
		return "Full access";
	}

	function formatTokenDate(unix: number | undefined): string {
		return unix ? formatAbsoluteDate(unix) : "Never";
	}

	function formatLastUsed(unix: number | undefined): string {
		if (!unix) return "Never";
		const now = Date.now() / 1000;
		const diff = now - unix;
		if (diff < 60) return "Just now";
		if (diff < 3600) return `${Math.floor(diff / 60)}m ago`;
		if (diff < 86400) return `${Math.floor(diff / 3600)}h ago`;
		const days = Math.floor(diff / 86400);
		return `${formatAbsoluteDate(unix)} (${days}d ago)`;
	}

	async function handleChangePassword() {
		if (!currentPassword || !newPassword) {
			toast.error("All password fields are required");
			return;
		}
		if (newPassword.length < MIN_PASSWORD_LENGTH) {
			toast.error(`Password must be at least ${MIN_PASSWORD_LENGTH} characters`);
			return;
		}
		if (newPassword !== confirmPassword) {
			toast.error("New passwords do not match");
			return;
		}
		if (currentPassword === newPassword) {
			toast.error("New password must be different from current password");
			return;
		}
		changingPassword = true;
		try {
			const { tokensRevoked } = await changePassword(currentPassword, newPassword, revokeTokensToo);
			if (tokensRevoked === false) {
				toast.error("Password changed, but the access tokens couldn't be revoked. Revoke them under Tokens");
			} else {
				toast.success(revokeTokensToo ? "Password changed. Other sessions and all tokens stopped working" : "Password changed. Other sessions signed out");
			}
			revokeTokensToo = true;
			currentPassword = "";
			newPassword = "";
			confirmPassword = "";
		} catch (e: any) {
			toast.error(e.message || "Failed to change password");
		} finally {
			changingPassword = false;
		}
	}
</script>

{#snippet row(label: string, desc: string, control: Snippet, controlId: string)}
	<label for={controlId} class="flex cursor-pointer items-center justify-between gap-6 border-t border-border py-4">
		<div class="min-w-0 flex-1">
			<span class="text-sm font-medium">{label}</span>
			{#if desc}
				<p class="mt-0.5 text-xs text-muted-foreground">{desc}</p>
			{/if}
		</div>
		<div class="shrink-0">{@render control()}</div>
	</label>
{/snippet}

<div class="flex h-full flex-col md:flex-row">
	<aside
		bind:this={navStripEl}
		class="hidden shrink-0 flex-col gap-0.5 border-r border-border p-3 md:flex md:w-[200px]"
	>
		{#each sections as s (s.key)}
			{@const active = section === s.key}
			<button
				type="button"
				data-section={s.key}
				onclick={() => selectSection(s.key)}
				class="flex shrink-0 cursor-pointer items-center gap-2.5 rounded-lg px-2.5 py-2 text-meta font-medium transition-colors
					{active
					? 'bg-muted text-foreground'
					: 'text-muted-foreground hover:bg-muted hover:text-foreground'}"
			>
				<s.icon size={15} strokeWidth={2} />
				{s.label}
			</button>
		{/each}
	</aside>

	{#if viewport.isMobile && mobileShowIndex}
		<div class="min-w-0 flex-1 overflow-auto">
			<div class="mx-auto max-w-[720px] p-4">
				<header class="px-2 pt-2 pb-4">
					<h1 class="text-[22px] font-bold tracking-[-0.01em]">Settings</h1>
					<p class="mt-1 text-meta text-muted-foreground">
						Server configuration and account management.
					</p>
				</header>
				<div class="overflow-hidden rounded-xl border border-border bg-card">
					{#each sections as s, i (s.key)}
						<button
							type="button"
							onclick={() => selectSection(s.key)}
							class="flex w-full cursor-pointer items-center gap-3 px-4 py-3.5 text-left transition-colors hover:bg-muted active:bg-muted {i <
							sections.length - 1
								? 'border-b border-border'
								: ''}"
						>
							<div
								class="flex size-9 shrink-0 items-center justify-center rounded-lg bg-accent-brand-dim"
							>
								<s.icon size={18} class="text-accent-brand" strokeWidth={1.6} />
							</div>
							<div class="min-w-0 flex-1 truncate text-[15px] font-medium">{s.label}</div>
							<ChevronRightIcon
								class="size-4 shrink-0 text-muted-foreground"
								strokeWidth={1.6}
							/>
						</button>
					{/each}
				</div>
			</div>
		</div>
	{:else}
	<div class="min-w-0 flex-1 overflow-auto">
		<div class="mx-auto max-w-[720px] p-6 md:px-8 md:py-7">
			{#if viewport.isMobile}
				<button
					type="button"
					onclick={() => (mobileShowIndex = true)}
					class="mb-4 inline-flex cursor-pointer items-center gap-1.5 rounded-lg border border-border-2 bg-card px-3 py-1.5 text-meta font-medium text-foreground transition-colors hover:bg-muted active:bg-muted"
				>
					<ChevronLeftIcon class="size-4" strokeWidth={2} />
					Settings
				</button>
			{/if}
			{#if loading}
				<LoadingState text="Loading settings…" />
			{:else if loadError}
				<EmptyState icon={ServerIcon} title="Failed to load settings" description="Something went wrong. Try again.">
					<Button variant="outline" size="sm" onclick={loadSettings}>Retry</Button>
				</EmptyState>
			{:else}
				<header class="mb-5 flex items-center justify-between gap-4">
					<div class="min-w-0">
						<h1 class="text-[22px] font-bold tracking-[-0.01em]">{currentSection.label}</h1>
						<p class="mt-1 text-meta text-muted-foreground">{currentSection.desc}</p>
					</div>
					{#if section === "tokens"}
						<Button
							onclick={() => (tokenCreateOpen = true)}
							disabled={activeTokenCount >= tokenMax}
						>
							Create Token
						</Button>
					{/if}
				</header>

				{#if section === "versioning"}
					{#snippet versioningSwitch()}
						<Switch
							id="versioning-enabled"
							bind:checked={versioningChecked}
							onCheckedChange={(checked: boolean) => handleVersionToggle(checked)}
						/>
					{/snippet}
					{@render row(
						"Enable file versioning",
						"",
						versioningSwitch,
						"versioning-enabled",
					)}

					{#snippet versionsMaxCount()}
						{#key limitResets}
							<Input
								id="versions-max-count"
								type="number"
								min="0"
								max="100"
								step="1"
								value={settings["versions.max_count"] ?? "10"}
								onchange={(e) => validateAndSaveInt("versions.max_count", e.currentTarget.value)}
								class={numInputClass}
							/>
						{/key}
					{/snippet}
					{@render row(
						"Maximum versions per file",
						"How many old versions to keep per file. 0 = unlimited, max 100. Default 10.",
						versionsMaxCount,
						"versions-max-count",
					)}

					{#snippet versionsMaxAge()}
						{#key limitResets}
							<Input
								id="versions-max-age"
								type="number"
								min="0"
								max="8760"
								step="1"
								value={durationToHours(settings["versions.max_age"] ?? "2160h")}
								onchange={(e) => validateAndSaveDuration("versions.max_age", e.currentTarget.value)}
								class={numInputClass}
							/>
						{/key}
					{/snippet}
					{@render row(
						"Maximum version age (hours)",
						"Discard versions older than this. 0 = never expire, max 8,760 (1 year). Default 2,160 (90 days).",
						versionsMaxAge,
						"versions-max-age",
					)}

					{#snippet versionsMaxFileSize()}
						<Input
							id="versions-max-file-size"
							type="number"
							min="0"
							max="20480"
							step="1"
							value={bytesToMB(settings["versions.max_file_size"] ?? "1073741824")}
							onchange={(e) => validateAndSaveMB("versions.max_file_size", e.currentTarget.value)}
							class={numInputClass}
						/>
					{/snippet}
					{@render row(
						"Maximum file size to version (MB)",
						"Files larger than this are not versioned. 0 = unlimited, max 20,480 (20 GB). Default 1,024 (1 GB).",
						versionsMaxFileSize,
						"versions-max-file-size",
					)}

					{#snippet versionsMaxStorage()}
						{#key limitResets}
							<Input
								id="versions-max-storage"
								type="number"
								min="0"
								max="20480"
								step="1"
								value={bytesToMB(settings["versions.max_storage"] ?? "0")}
								onchange={(e) => validateAndSaveMB("versions.max_storage", e.currentTarget.value)}
								class={numInputClass}
							/>
						{/key}
					{/snippet}
					{@render row(
						"Maximum version storage (MB)",
						"Total storage budget for versions. Oldest are purged when exceeded. 0 = unlimited, max 20,480 (20 GB). Default 0 (unlimited).",
						versionsMaxStorage,
						"versions-max-storage",
					)}
				{/if}

				{#if section === "trash"}
					{#snippet trashEnabledSwitch()}
						<Switch
							id="trash-enabled"
							bind:checked={trashChecked}
							onCheckedChange={(checked: boolean) => toggleBool("trash.enabled", checked)}
						/>
					{/snippet}
					{@render row(
						"Enable trash",
						"Move deleted files to trash instead of permanent deletion.",
						trashEnabledSwitch,
						"trash-enabled",
					)}

					{#snippet trashPurgeAge()}
						{#key limitResets}
							<Input
								id="trash-purge-age"
								type="number"
								min="0"
								max="365"
								step="1"
								value={durationToDays(settings["trash.purge_age"] ?? "720h")}
								onchange={(e) => validateAndSaveDurationDays("trash.purge_age", e.currentTarget.value)}
								class={numInputClass}
							/>
						{/key}
					{/snippet}
					{@render row(
						"Auto-purge after (days)",
						"Automatically delete trashed items after this many days. 0 = never purge, max 365. Default 30.",
						trashPurgeAge,
						"trash-purge-age",
					)}

					{#snippet trashMaxSize()}
						{#key limitResets}
							<Input
								id="trash-max-size"
								type="number"
								min="0"
								max="102400"
								step="1"
								value={bytesToMB(settings["trash.max_size"] ?? "0")}
								onchange={(e) => validateAndSaveMB("trash.max_size", e.currentTarget.value)}
								class={numInputClass}
							/>
						{/key}
					{/snippet}
					{@render row(
						"Maximum trash size (MB)",
						"Total storage budget for trash. Oldest items are purged when exceeded. 0 = unlimited, max 102,400 (100 GB). Default 0 (unlimited).",
						trashMaxSize,
						"trash-max-size",
					)}
				{/if}

				{#if section === "sharing"}
					{#snippet sharingSwitch()}
						<Switch
							id="sharing-enabled"
							bind:checked={sharingChecked}
							onCheckedChange={(checked: boolean) => handleShareToggle(checked)}
						/>
					{/snippet}
					{@render row(
						"Enable sharing",
						"",
						sharingSwitch,
						"sharing-enabled",
					)}
				{/if}

				{#if section === "uploads"}
					{#snippet uploadMaxSize()}
						<Input
							id="upload-max-size"
							type="number"
							min="0"
							max="102400"
							step="1"
							value={bytesToMB(settings["upload.max_size"] ?? "107374182400")}
							onchange={(e) => validateAndSaveMB("upload.max_size", e.currentTarget.value)}
							class={numInputClass}
						/>
					{/snippet}
					{@render row(
						"Maximum file size (MB)",
						"Reject uploads larger than this. 0 = unlimited, max 102,400 (100 GB). Default 102,400 (100 GB).",
						uploadMaxSize,
						"upload-max-size",
					)}
				{/if}

				{#if section === "playback"}
					{#snippet playbackQuality()}
						<Select.Root
							type="single"
							value={settings["playback.default_quality_ceiling"] ?? "1080"}
							onValueChange={(v) => save("playback.default_quality_ceiling", v)}
						>
							<Select.Trigger id="playback-quality" class="w-[180px]">
								{qualityLabel(settings["playback.default_quality_ceiling"] ?? "1080")}
							</Select.Trigger>
							<Select.Content>
								{#each qualityOptions as opt}
									<Select.Item value={opt.value}>{opt.label}</Select.Item>
								{/each}
							</Select.Content>
						</Select.Root>
					{/snippet}
					{@render row(
						"Default quality ceiling",
						"Caps the highest rendition produced when transcoding videos. Viewers can still pick a lower quality manually. “Unlimited” encodes up to source resolution.",
						playbackQuality,
						"playback-quality",
					)}
				{/if}

				{#if section === "security"}
					{#snippet sessionLifetime()}
						<Input
							id="session-lifetime"
							type="number"
							min="1"
							max="720"
							step="1"
							value={durationToHours(settings["session.lifetime"] ?? "720h")}
							onchange={(e) => validateAndSaveDuration("session.lifetime", e.currentTarget.value)}
							class={numInputClass}
						/>
					{/snippet}
					{@render row(
						"Session lifetime (hours)",
						"How long a sign-in stays valid. 1-720 hours (30 days). Default 720. Only affects new sessions.",
						sessionLifetime,
						"session-lifetime",
					)}

					<div class="mt-8 border-t border-border pt-6">
						<h3 class="text-sm font-medium">Change password</h3>
						<p class="mt-0.5 text-xs text-muted-foreground">
							Other sessions are signed out when the password changes. Share links keep working.
						</p>
						<div class="mt-4 max-w-xs space-y-3">
							<div class="space-y-1">
								<Label for="current-password">Current password</Label>
								<Input
									id="current-password"
									type="password"
									autocomplete="current-password"
									bind:value={currentPassword}
								/>
							</div>
							<div class="space-y-1">
								<Label for="new-password">New password</Label>
								<Input
									id="new-password"
									type="password"
									autocomplete="new-password"
									placeholder="Minimum {MIN_PASSWORD_LENGTH} characters"
									bind:value={newPassword}
								/>
							</div>
							<div class="space-y-1">
								<Label for="confirm-password">Confirm new password</Label>
								<Input
									id="confirm-password"
									type="password"
									autocomplete="new-password"
									bind:value={confirmPassword}
								/>
							</div>
							<label class="flex cursor-pointer items-center gap-2 text-sm">
								<Checkbox bind:checked={revokeTokensToo} />
								Also revoke all access tokens
							</label>
							<Button
								onclick={handleChangePassword}
								disabled={changingPassword || !currentPassword || !newPassword || !confirmPassword}
							>
								{changingPassword ? "Changing…" : "Change password"}
							</Button>
						</div>
					</div>
				{/if}

				{#if section === "tokens"}
					<div class="border-t border-border pt-4">
						{#if !tokensError}
							<p class="mb-4 text-xs text-muted-foreground">
								{activeTokenCount} of {tokenMax} used.
							</p>
						{/if}

						{#if tokensLoading}
							<p class="text-sm text-muted-foreground">Loading tokens…</p>
						{:else if tokensError}
							<EmptyState icon={KeyRoundIcon} title="Failed to load tokens" description="Something went wrong. Try again.">
								<Button variant="outline" size="sm" onclick={loadTokens}>Retry</Button>
							</EmptyState>
						{:else if tokens.length === 0}
							<p class="text-sm text-muted-foreground">
								No tokens yet. Create one to authenticate scripts against the Onyx API.
							</p>
						{:else}
							<div class="flex flex-col gap-3">
								{#each tokens as tok (tok.id)}
									<div class="rounded-xl border border-border bg-card p-[14px]">
										<div class="flex items-start justify-between gap-3">
											<div class="min-w-0 flex-1 space-y-1.5">
												<div class="flex min-w-0 items-center gap-2 text-[15px] font-medium">
													<span class="truncate">{tok.name}</span>
													<span class="shrink-0 rounded-[5px] bg-muted px-1.5 py-0.5 font-mono text-[11px] font-medium tracking-[0.02em] text-muted-foreground">
														{scopeBadgeLabel(tok.scope)}
													</span>
												</div>
												<p class="truncate font-mono text-meta text-muted-foreground">
													onyx_…{tok.tokenLast8}
												</p>
												<div class="grid grid-cols-1 gap-x-3 gap-y-0.5 text-meta tabular-nums text-muted-foreground md:grid-cols-3">
													<span class="truncate">Created {formatTokenDate(tok.createdAt)}</span>
													<span class="truncate">Last used {formatLastUsed(tok.lastUsedAt)}</span>
													<span class="truncate">Expires {formatTokenDate(tok.expiresAt)}</span>
												</div>
											</div>
											<Button
												variant="ghost"
												size="icon"
												class="shrink-0 cursor-pointer md:hidden"
												onclick={() => askRevokeToken(tok)}
												title="Revoke token"
												aria-label="Revoke token {tok.name}"
											>
												<XIcon class="size-4" strokeWidth={2} />
											</Button>
											<Button
												variant="ghost"
												size="icon-sm"
												class="hidden shrink-0 cursor-pointer md:block"
												onclick={() => askRevokeToken(tok)}
												title="Revoke token"
												aria-label="Revoke token {tok.name}"
											>
												<XIcon class="size-4" strokeWidth={2} />
											</Button>
										</div>
									</div>
								{/each}
							</div>
						{/if}
					</div>
				{/if}

				{#if section === "advanced"}
					{@const lockReason = meta.envOverrides["server.listen_port"]}
					{@const isLocked = !!lockReason}
					{@const configuredPort = settings["server.listen_port"] ?? "8080"}
					{@const activePort = meta.activeListenPort}
					{@const portRestartPending = !isLocked && configuredPort !== activePort}

					{@const tlsLockReason = meta.envOverrides["server.tls_enabled"]}
					{@const tlsLocked = !!tlsLockReason}
					{@const configuredTLS = settings["server.tls_enabled"] === "true"}
					{@const activeTLS = meta.activeTLS}
					{@const tlsRestartPending = !tlsLocked && configuredTLS !== activeTLS}

					{#if portRestartPending || tlsRestartPending}
						<div class="mb-5 rounded-lg border border-border-2 bg-muted/30 px-4 py-3 text-meta">
							<span class="font-medium text-foreground">Restart pending:</span>
							<span class="text-muted-foreground">
								{#if portRestartPending}
									currently bound to <span class="font-mono tabular-nums text-foreground">:{activePort}</span>,
									will switch to <span class="font-mono tabular-nums text-foreground">:{configuredPort}</span>
									on next restart.
								{/if}
								{#if tlsRestartPending}
									TLS {configuredTLS ? "enabled" : "disabled"} in settings, will take effect on next restart.
								{/if}
							</span>
						</div>
					{/if}

					{#snippet listenPortInput()}
						<Input
							id="listen-port"
							type="number"
							min="1024"
							max="65535"
							step="1"
							value={isLocked ? activePort : configuredPort}
							disabled={isLocked}
							onchange={(e) => validateAndSaveInt("server.listen_port", e.currentTarget.value)}
							class={numInputClass}
						/>
					{/snippet}
					{@render row(
						"Listen port",
						lockReason === "ONYX_PORT"
							? "Locked: set by ONYX_PORT environment variable. Unset and restart to use this field."
							: lockReason === "docker"
								? "Locked: running in Docker. Change the host-side port via the ONYX_PORT env var on your Docker host, then restart with docker compose up -d."
								: "Port the server binds to. Range 1024-65535. Takes effect after restart. If you get locked out, set the ONYX_PORT environment variable and restart.",
						listenPortInput,
						"listen-port",
					)}

					{#snippet tlsSwitch()}
						<Switch
							id="tls-enabled"
							checked={tlsLocked ? activeTLS : configuredTLS}
							disabled={tlsLocked}
							onCheckedChange={(checked) => save("server.tls_enabled", checked ? "true" : "false")}
						/>
					{/snippet}
					{@render row(
						"Enable TLS (HTTPS)",
						tlsLocked
							? `Locked: set by ${tlsLockReason} environment variable. Unset and restart to use this field.`
							: "Serve HTTPS directly with a self-signed certificate. Auto-generated on first enable. Takes effect after restart.",
						tlsSwitch,
						"tls-enabled",
					)}
				{/if}

				{#if section === "about"}
					<div class="space-y-5 border-t border-border pt-5 text-sm">
						<p class="leading-relaxed text-foreground-dim">
							A single-admin, self-hosted file browser. Dark mode only, shipped as a single Go binary.
						</p>
						<dl class="space-y-3">
							<div>
								<dt class="text-xs text-muted-foreground">License</dt>
								<dd class="mt-0.5 font-medium">
									GNU Affero General Public License v3.0 (AGPL-3.0-only)
								</dd>
							</div>
							<div>
								<dt class="text-xs text-muted-foreground">Copyright</dt>
								<dd class="mt-0.5 font-medium">&copy; 2026 Elexation</dd>
							</div>
							<div>
								<dt class="text-xs text-muted-foreground">Source</dt>
								<dd class="mt-0.5">
									<a
										href="https://github.com/Elexation/Onyx"
										target="_blank"
										rel="noopener noreferrer"
										class="text-accent-brand hover:underline">github.com/Elexation/Onyx</a
									>
								</dd>
							</div>
						</dl>
						<p class="text-xs leading-relaxed text-muted-foreground">
							Onyx is network-served under the AGPL. You are entitled to the complete source
							code of this instance, and any modified version deployed over a network must make
							its source available under the same license.
						</p>
					</div>
				{/if}
			{/if}
		</div>
	</div>
	{/if}
</div>

<AlertDialog.Root
	bind:open={shareDisableConfirmOpen}
	onOpenChange={(o) => { if (!o) queueMicrotask(() => { if (shareDisableAsking) cancelDisableSharing(); }); }}
>
	<AlertDialog.Content>
		<AlertDialog.Header>
			<AlertDialog.Title>Disable sharing?</AlertDialog.Title>
			<AlertDialog.Description>
				This will delete all existing share links. Anyone with a link will no longer be able to access shared files.
			</AlertDialog.Description>
		</AlertDialog.Header>
		<AlertDialog.Footer>
			<AlertDialog.Cancel onclick={cancelDisableSharing}>Cancel</AlertDialog.Cancel>
			<AlertDialog.Action variant="destructive" onclick={confirmDisableSharing}>
				Disable & Delete Links
			</AlertDialog.Action>
		</AlertDialog.Footer>
	</AlertDialog.Content>
</AlertDialog.Root>

<AlertDialog.Root
	bind:open={versionDisableConfirmOpen}
	onOpenChange={(o) => { if (!o) queueMicrotask(() => { if (versionDisableAsking) cancelDisableVersioning(); }); }}
>
	<AlertDialog.Content>
		<AlertDialog.Header>
			<AlertDialog.Title>Disable versioning?</AlertDialog.Title>
			<AlertDialog.Description>
				This will permanently delete all stored version files. You will not be able to restore previous versions of any file.
			</AlertDialog.Description>
		</AlertDialog.Header>
		<AlertDialog.Footer>
			<AlertDialog.Cancel onclick={cancelDisableVersioning}>Cancel</AlertDialog.Cancel>
			<AlertDialog.Action variant="destructive" onclick={confirmDisableVersioning}>
				Disable & Delete Versions
			</AlertDialog.Action>
		</AlertDialog.Footer>
	</AlertDialog.Content>
</AlertDialog.Root>

<AlertDialog.Root
	bind:open={limitConfirmOpen}
	onOpenChange={(o) => { if (!o) queueMicrotask(() => { if (limitToConfirm) cancelLimit(); }); }}
>
	<AlertDialog.Content>
		<AlertDialog.Header>
			<AlertDialog.Title>Lower this limit?</AlertDialog.Title>
			<AlertDialog.Description>
				{limitToConfirm ? purgingLimits[limitToConfirm.key] : ""} will be permanently deleted. This can't be undone.
			</AlertDialog.Description>
		</AlertDialog.Header>
		<AlertDialog.Footer>
			<AlertDialog.Cancel>Cancel</AlertDialog.Cancel>
			<AlertDialog.Action variant="destructive" onclick={confirmLimit}>
				Lower limit
			</AlertDialog.Action>
		</AlertDialog.Footer>
	</AlertDialog.Content>
</AlertDialog.Root>

<AlertDialog.Root bind:open={tokenRevokeConfirmOpen}>
	<AlertDialog.Content>
		<AlertDialog.Header>
			<AlertDialog.Title>Revoke token?</AlertDialog.Title>
			<AlertDialog.Description>
				{tokenToRevoke
					? `"${tokenToRevoke.name}" will stop working immediately. Any script using it will fail.`
					: ""}
			</AlertDialog.Description>
		</AlertDialog.Header>
		<AlertDialog.Footer>
			<AlertDialog.Cancel>Cancel</AlertDialog.Cancel>
			<AlertDialog.Action variant="destructive" onclick={confirmRevokeToken}>
				Revoke
			</AlertDialog.Action>
		</AlertDialog.Footer>
	</AlertDialog.Content>
</AlertDialog.Root>

<TokenCreateDialog bind:open={tokenCreateOpen} oncreated={handleTokenCreated} />
