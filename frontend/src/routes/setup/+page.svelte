<script lang="ts">
	import { checkStatus } from "#lib/auth.svelte.js";
	import { request } from "#lib/api.js";
	import { Button } from "#lib/components/ui/button/index.js";
	import * as Card from "#lib/components/ui/card/index.js";
	import { Input } from "#lib/components/ui/input/index.js";
	import { Label } from "#lib/components/ui/label/index.js";

	const MIN_PASSWORD_LENGTH = 8;

	let setupCode = $state("");
	let password = $state("");
	let confirm = $state("");
	let error = $state("");
	let loading = $state(false);

	async function handleSubmit(e: SubmitEvent) {
		e.preventDefault();
		error = "";

		if (password.length < MIN_PASSWORD_LENGTH) {
			error = `Password must be at least ${MIN_PASSWORD_LENGTH} characters`;
			return;
		}
		if (password !== confirm) {
			error = "Passwords don't match";
			return;
		}

		loading = true;
		try {
			await request("POST", "/api/auth/setup", { password, setupCode });
			window.location.href = "/files";
		} catch (err) {
			error = err instanceof Error ? err.message : "Setup failed";
			loading = false;
			// Setup may be done already, in another tab or by a lost reply; then the layout moves on to sign-in
			checkStatus().catch(() => {});
		}
	}
</script>

<div class="flex min-h-screen items-center justify-center px-4 py-10">
	<Card.Root class="w-full max-w-sm">
		<Card.Header>
			<Card.Title class="flex items-center gap-2.5 text-lg font-bold tracking-[-0.01em]">
				<svg
					width="28"
					height="28"
					viewBox="0 0 24 24"
					aria-hidden="true"
					class="block shrink-0"
				>
					<defs>
						<linearGradient id="onyx-setup-mark" x1="0" y1="0" x2="1" y2="1">
							<stop offset="0%" stop-color="oklch(0.82 0.12 245)" />
							<stop offset="100%" stop-color="oklch(0.55 0.13 245)" />
						</linearGradient>
					</defs>
					<path d="M12 2 L22 12 L12 22 L2 12 Z" fill="url(#onyx-setup-mark)" />
					<path d="M12 2 L22 12 L12 12 Z" fill="oklch(1 0 0 / 0.2)" />
					<path d="M2 12 L12 12 L12 22 Z" fill="oklch(0 0 0 / 0.24)" />
				</svg>
				Onyx
			</Card.Title>
			<Card.Action class="text-muted-foreground font-mono text-[11px]">setup</Card.Action>
			<Card.Description>
				First-run configuration. These settings can be changed later from the settings.
			</Card.Description>
		</Card.Header>
		<Card.Content>
			<form onsubmit={handleSubmit} class="grid gap-4">
				<div class="grid gap-2">
					<Label for="setupCode">Setup code</Label>
					<Input
						id="setupCode"
						autocomplete="off"
						spellcheck={false}
						class="font-mono"
						placeholder="XXXX-XXXX-XXXX-…"
						bind:value={setupCode}
						required
						autofocus
					/>
					<p class="text-[11px] text-muted-foreground">
						Printed in the server log at startup. With Docker: <code class="font-mono whitespace-nowrap">docker logs onyx</code>
					</p>
				</div>
				<div class="grid gap-2">
					<Label for="username">Admin username</Label>
					<Input id="username" value="admin" autocomplete="username" disabled />
				</div>
				<div class="grid gap-2">
					<Label for="password">Password</Label>
					<Input
						id="password"
						type="password"
						autocomplete="new-password"
						placeholder="At least 8 characters"
						bind:value={password}
						required
					/>
				</div>
				<div class="grid gap-2">
					<Label for="confirm">Confirm password</Label>
					<Input id="confirm" type="password" autocomplete="new-password" bind:value={confirm} required />
				</div>
				{#if error}
					<p class="text-sm text-destructive">{error}</p>
				{/if}
				<Button type="submit" size="lg" class="w-full" loading={loading}>
					{loading ? "Creating admin…" : "Create admin"}
				</Button>
			</form>
		</Card.Content>
	</Card.Root>
</div>
