<script lang="ts">
	import { onMount } from 'svelte';
	import { createToken, listTokens, revokeToken } from '$lib/api/client';
	import type { ApiToken, TokenScope } from '$lib/api/types';
	import PageHeader from '$lib/components/PageHeader.svelte';
	import { formatDate } from '$lib/format';

	const allScopes: { value: TokenScope; label: string }[] = [
		{ value: 'read', label: 'Read' },
		{ value: 'write', label: 'Write' },
		{ value: 'mcp', label: 'MCP' }
	];

	let tokens = $state<ApiToken[]>([]);
	let loading = $state(true);
	let error = $state<string | null>(null);

	let name = $state('');
	let selectedScopes = $state<TokenScope[]>(['read', 'write', 'mcp']);
	let creating = $state(false);
	let formError = $state<string | null>(null);

	let createdPlaintext = $state<string | null>(null);
	let createdName = $state('');
	let copied = $state(false);
	let revokingId = $state<string | null>(null);

	async function load() {
		loading = true;
		error = null;
		try {
			tokens = await listTokens();
		} catch (cause) {
			error = cause instanceof Error ? cause.message : 'API tokens could not be loaded.';
		} finally {
			loading = false;
		}
	}

	function toggleScope(scope: TokenScope) {
		if (selectedScopes.includes(scope)) {
			selectedScopes = selectedScopes.filter((s) => s !== scope);
		} else {
			selectedScopes = [...selectedScopes, scope];
		}
	}

	async function submit(event: SubmitEvent) {
		event.preventDefault();
		formError = null;
		if (name.trim() === '') {
			formError = 'Enter a name for this token.';
			return;
		}
		if (selectedScopes.length === 0) {
			formError = 'Select at least one scope.';
			return;
		}
		creating = true;
		try {
			const res = await createToken({ name: name.trim(), scopes: selectedScopes });
			createdPlaintext = res.plaintext;
			createdName = res.token.name;
			copied = false;
			name = '';
			selectedScopes = ['read', 'write', 'mcp'];
			tokens = [res.token, ...tokens];
		} catch (cause) {
			formError = cause instanceof Error ? cause.message : 'The token could not be created.';
		} finally {
			creating = false;
		}
	}

	async function copyToken() {
		if (!createdPlaintext) return;
		try {
			await navigator.clipboard.writeText(createdPlaintext);
			copied = true;
		} catch {
			copied = false;
		}
	}

	async function revoke(token: ApiToken) {
		if (
			!window.confirm(`Revoke "${token.name}"? Any client using it will lose access immediately.`)
		)
			return;
		revokingId = token.id;
		error = null;
		try {
			await revokeToken(token.id);
			await load();
		} catch (cause) {
			error = cause instanceof Error ? cause.message : 'The token could not be revoked.';
		} finally {
			revokingId = null;
		}
	}

	onMount(() => void load());
</script>

<PageHeader
	title="Settings"
	description="Manage API bearer tokens for scripts, CLI tools, and MCP clients."
/>

{#if createdPlaintext}
	<section
		role="status"
		class="mt-6 rounded-card border border-accent/40 bg-accent/5 p-4 shadow-card sm:p-5"
	>
		<div class="flex flex-wrap items-start justify-between gap-3">
			<div class="min-w-0">
				<h2 class="text-sm font-semibold">Token created: {createdName}</h2>
				<p class="mt-1 text-xs text-ink-muted">
					Copy this token now — for security, it will not be shown again.
				</p>
			</div>
			<button
				type="button"
				class="inline-flex min-h-9 items-center justify-center rounded-xl border border-line bg-surface px-3 text-xs font-semibold text-ink transition-colors hover:bg-surface-muted"
				onclick={() => {
					createdPlaintext = null;
					copied = false;
				}}
			>
				Dismiss
			</button>
		</div>
		<div class="mt-3 flex flex-col gap-2 sm:flex-row sm:items-center">
			<code
				class="block min-w-0 flex-1 overflow-x-auto rounded-xl border border-line bg-surface px-3 py-2.5 font-mono text-xs break-all select-all"
			>
				{createdPlaintext}
			</code>
			<button
				type="button"
				class="inline-flex min-h-10 shrink-0 items-center justify-center rounded-xl bg-accent px-4 text-sm font-semibold text-on-accent transition-colors hover:bg-accent-strong"
				onclick={() => void copyToken()}
			>
				{copied ? 'Copied' : 'Copy'}
			</button>
		</div>
	</section>
{/if}

<section
	class="mt-6 rounded-card border border-line bg-surface p-4 shadow-card sm:p-5"
	aria-labelledby="create-token-heading"
>
	<h2 id="create-token-heading" class="text-base font-semibold tracking-tight">Create API token</h2>
	<p class="mt-1 text-xs text-ink-muted">
		Tokens are hashed at rest and scoped to the active workspace.
	</p>

	<form class="mt-4 space-y-4" onsubmit={submit} novalidate>
		{#if formError}
			<div
				role="alert"
				class="rounded-xl border border-negative/40 bg-negative/5 p-3 text-sm text-negative"
			>
				{formError}
			</div>
		{/if}

		<div>
			<label for="token-name" class="text-sm font-medium">Token name</label>
			<input
				id="token-name"
				type="text"
				maxlength="100"
				autocomplete="off"
				class="mt-1.5 min-h-11 w-full rounded-xl border border-line bg-surface px-3 text-sm outline-none placeholder:text-ink-muted focus:border-accent"
				placeholder="e.g. Claude Desktop MCP"
				bind:value={name}
				required
			/>
		</div>

		<fieldset>
			<legend class="text-sm font-medium">Scopes</legend>
			<div class="mt-2 flex flex-wrap gap-4">
				{#each allScopes as scope (scope.value)}
					<label class="flex min-h-9 items-center gap-2 text-sm">
						<input
							type="checkbox"
							class="size-4 accent-[var(--token-accent)]"
							checked={selectedScopes.includes(scope.value)}
							onchange={() => toggleScope(scope.value)}
						/>
						{scope.label}
					</label>
				{/each}
			</div>
		</fieldset>

		<button
			type="submit"
			class="inline-flex min-h-11 items-center justify-center rounded-xl bg-accent px-5 text-sm font-semibold text-on-accent transition-colors hover:bg-accent-strong disabled:cursor-not-allowed disabled:opacity-60"
			disabled={creating}
		>
			{creating ? 'Creating…' : 'Create token'}
		</button>
	</form>
</section>

<section class="mt-6" aria-labelledby="tokens-heading">
	<h2 id="tokens-heading" class="mb-3 text-base font-semibold tracking-tight">API tokens</h2>

	{#if error}
		<div role="alert" class="mb-4 rounded-card border border-negative/40 bg-negative/5 p-4">
			<p class="text-sm font-semibold text-negative">Token error</p>
			<p class="mt-1 text-sm text-ink-muted">{error}</p>
		</div>
	{/if}

	{#if loading}
		<div class="space-y-3" aria-hidden="true">
			<div class="h-20 animate-pulse rounded-card border border-line bg-surface"></div>
		</div>
	{:else if tokens.length === 0}
		<div class="rounded-card border border-line bg-surface p-5 text-sm text-ink-muted shadow-card">
			No API tokens yet. Create one above to connect an MCP client or script.
		</div>
	{:else}
		<ul class="space-y-3">
			{#each tokens as token (token.id)}
				<li class="rounded-card border border-line bg-surface p-4 shadow-card">
					<div class="flex flex-wrap items-start justify-between gap-3">
						<div class="min-w-0">
							<div class="flex flex-wrap items-center gap-2">
								<p class="text-sm font-semibold">{token.name}</p>
								{#if token.revoked_at}
									<span
										class="rounded-full bg-negative/10 px-2 py-0.5 text-[0.65rem] font-semibold tracking-wide text-negative uppercase"
									>
										Revoked
									</span>
								{:else}
									<span
										class="rounded-full bg-positive/10 px-2 py-0.5 text-[0.65rem] font-semibold tracking-wide text-positive uppercase"
									>
										Active
									</span>
								{/if}
							</div>
							<div class="mt-1.5 flex flex-wrap gap-1.5">
								{#each token.scopes as scope (scope)}
									<span
										class="rounded-full bg-surface-muted px-2 py-0.5 text-[0.65rem] font-medium tracking-wide text-ink-muted uppercase"
									>
										{scope}
									</span>
								{/each}
							</div>
							<p class="mt-2 text-xs text-ink-muted">
								Created {formatDate(token.created_at)} ·
								{token.last_used_at ? `Last used ${formatDate(token.last_used_at)}` : 'Never used'}
							</p>
						</div>
						{#if !token.revoked_at}
							<button
								type="button"
								class="inline-flex min-h-9 items-center justify-center rounded-xl border border-negative/40 bg-surface px-3 text-xs font-semibold text-negative transition-colors hover:bg-negative/5 disabled:cursor-wait disabled:opacity-60"
								disabled={revokingId === token.id}
								onclick={() => void revoke(token)}
							>
								{revokingId === token.id ? 'Revoking…' : 'Revoke'}
							</button>
						{/if}
					</div>
				</li>
			{/each}
		</ul>
	{/if}

	<p class="mt-4 text-xs text-ink-muted">
		Send tokens as <code class="rounded bg-surface-muted px-1.5 py-0.5 font-mono"
			>Authorization: Bearer &lt;token&gt;</code
		>
		to <code class="rounded bg-surface-muted px-1.5 py-0.5 font-mono">/api/v1/*</code> or
		<code class="rounded bg-surface-muted px-1.5 py-0.5 font-mono">/mcp</code>.
	</p>
</section>
