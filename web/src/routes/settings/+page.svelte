<script lang="ts">
	import { onMount } from 'svelte';
	import { SvelteMap } from 'svelte/reactivity';
	import {
		adminAddWorkspaceMember,
		createToken,
		createWorkspace,
		createWorkspaceInvite,
		deleteTelegramLink,
		deleteWorkspace,
		getAISettings,
		getMe,
		listAdminWorkspaces,
		listTelegramLinks,
		listTokens,
		listWorkspaceMembers,
		redeemWorkspaceInvite,
		removeWorkspaceMember,
		renameWorkspace,
		resetAISettings,
		revokeToken,
		testAIConnection,
		updateAISettings,
		upsertTelegramLink
	} from '$lib/api/client';
	import type {
		AdminUser,
		AdminWorkspace,
		ApiToken,
		CurrentUser,
		TelegramLink,
		TestAIConnectionResult,
		TokenScope,
		WorkspaceAISettings,
		WorkspaceInvite,
		WorkspaceMember
	} from '$lib/api/types';
	import PageHeader from '$lib/components/PageHeader.svelte';
	import { formatDate } from '$lib/format';
	import { getWorkspaces, loadWorkspaces, setActiveWorkspace } from '$lib/workspace.svelte';
	import { getActiveWorkspaceId } from '$lib/activeWorkspace';

	const allScopes: { value: TokenScope; label: string }[] = [
		{ value: 'read', label: 'Read' },
		{ value: 'write', label: 'Write' },
		{ value: 'mcp', label: 'MCP' }
	];

	// User & active workspace state
	let me = $state<CurrentUser | null>(null);
	const workspaces = $derived(getWorkspaces());
	const activeId = $derived(getActiveWorkspaceId());
	const activeWorkspace = $derived(
		workspaces.find((w) => w.id === activeId) ?? workspaces[0] ?? null
	);
	const isOwner = $derived(activeWorkspace?.role === 'owner');
	const canEditAI = $derived(isOwner || Boolean(me?.is_admin));

	// AI settings state
	const aiPresets = [
		{
			label: 'OpenAI',
			baseUrl: 'https://api.openai.com/v1',
			model: 'gpt-4o-mini',
			visionModel: 'gpt-4o-mini',
			local: false
		},
		{
			label: 'OpenRouter',
			baseUrl: 'https://openrouter.ai/api/v1',
			model: 'openai/gpt-4o-mini',
			visionModel: 'openai/gpt-4o-mini',
			local: false
		},
		{
			label: 'Ollama (local)',
			baseUrl: 'http://127.0.0.1:11434/v1',
			model: 'qwen2.5:7b',
			visionModel: '',
			local: true
		},
		{
			label: 'LM Studio (local)',
			baseUrl: 'http://127.0.0.1:1234/v1',
			model: 'local-model',
			visionModel: '',
			local: true
		}
	];
	let aiSettings = $state<WorkspaceAISettings | null>(null);
	let aiLoading = $state(true);
	let aiEnabledInput = $state(false);
	let aiBaseUrlInput = $state('');
	let aiApiKeyInput = $state('');
	let aiClearApiKey = $state(false);
	let aiModelInput = $state('');
	let aiVisionModelInput = $state('');
	let aiTimeoutInput = $state(30);
	let aiBusy = $state(false);
	let aiTesting = $state(false);
	let aiError = $state<string | null>(null);
	let aiNotice = $state<string | null>(null);
	let aiTestResult = $state<TestAIConnectionResult | null>(null);

	// Workspace management state
	let renameInput = $state('');
	let newWorkspaceName = $state('');
	let inviteTokenInput = $state('');
	let members = $state<WorkspaceMember[]>([]);
	let wsError = $state<string | null>(null);
	let wsNotice = $state<string | null>(null);
	let wsBusy = $state(false);
	let createdInvite = $state<WorkspaceInvite | null>(null);
	let inviteCopied = $state(false);

	// Admin state
	let adminWorkspaces = $state<AdminWorkspace[]>([]);
	let adminUsers = $state<AdminUser[]>([]);
	let telegramLinks = $state<TelegramLink[]>([]);
	let adminError = $state<string | null>(null);
	let adminNotice = $state<string | null>(null);
	let adminBusy = $state(false);
	let tgIdInput = $state('');
	let tgLoginInput = $state('');
	let tgLabelInput = $state('');
	const memberEmailByWs = new SvelteMap<string, string>();

	// Token state
	let tokens = $state<ApiToken[]>([]);
	let tokensLoading = $state(true);
	let tokenError = $state<string | null>(null);
	let tokenName = $state('');
	let selectedScopes = $state<TokenScope[]>(['read', 'write', 'mcp']);
	let creatingToken = $state(false);
	let tokenFormError = $state<string | null>(null);
	let createdPlaintext = $state<string | null>(null);
	let createdTokenName = $state('');
	let tokenCopied = $state(false);
	let revokingId = $state<string | null>(null);

	async function loadMembers(wsId: string) {
		try {
			members = await listWorkspaceMembers(wsId);
		} catch {
			members = [];
		}
	}

	async function loadAdmin() {
		if (!me?.is_admin) return;
		adminError = null;
		try {
			const [wsRes, links] = await Promise.all([listAdminWorkspaces(), listTelegramLinks()]);
			adminWorkspaces = wsRes.workspaces;
			adminUsers = wsRes.users;
			telegramLinks = links;
		} catch (cause) {
			adminError = cause instanceof Error ? cause.message : 'Admin data could not be loaded.';
		}
	}

	async function loadTokens() {
		tokensLoading = true;
		tokenError = null;
		try {
			tokens = await listTokens();
		} catch (cause) {
			tokenError = cause instanceof Error ? cause.message : 'API tokens could not be loaded.';
		} finally {
			tokensLoading = false;
		}
	}

	function applyAISettingsToForm(settings: WorkspaceAISettings) {
		aiSettings = settings;
		aiEnabledInput = settings.enabled;
		aiBaseUrlInput = settings.base_url;
		aiModelInput = settings.model;
		aiVisionModelInput = settings.vision_model;
		aiTimeoutInput = settings.timeout_seconds || 30;
		aiApiKeyInput = '';
		aiClearApiKey = false;
	}

	async function loadAISettings() {
		aiLoading = true;
		aiError = null;
		try {
			applyAISettingsToForm(await getAISettings());
		} catch (cause) {
			aiError = cause instanceof Error ? cause.message : 'AI settings could not be loaded.';
		} finally {
			aiLoading = false;
		}
	}

	function applyAIPreset(preset: (typeof aiPresets)[number]) {
		aiEnabledInput = true;
		aiBaseUrlInput = preset.baseUrl;
		aiModelInput = preset.model;
		aiVisionModelInput = preset.visionModel;
		if (preset.local) {
			aiApiKeyInput = '';
			aiClearApiKey = Boolean(aiSettings?.has_api_key);
		} else {
			aiClearApiKey = false;
		}
		aiTestResult = null;
		aiNotice = null;
		aiError = null;
	}

	async function handleSaveAISettings(event: SubmitEvent) {
		event.preventDefault();
		aiBusy = true;
		aiError = null;
		aiNotice = null;
		aiTestResult = null;
		try {
			const updated = await updateAISettings({
				enabled: aiEnabledInput,
				base_url: aiBaseUrlInput.trim(),
				api_key: aiClearApiKey ? undefined : aiApiKeyInput.trim() || undefined,
				clear_api_key: aiClearApiKey || undefined,
				model: aiModelInput.trim(),
				vision_model: aiVisionModelInput.trim(),
				timeout_seconds: Number(aiTimeoutInput) || 30
			});
			applyAISettingsToForm(updated);
			aiNotice = 'AI settings saved.';
		} catch (cause) {
			aiError = cause instanceof Error ? cause.message : 'Could not save AI settings.';
		} finally {
			aiBusy = false;
		}
	}

	async function handleTestAIConnection() {
		aiTesting = true;
		aiError = null;
		aiNotice = null;
		aiTestResult = null;
		try {
			aiTestResult = await testAIConnection({
				base_url: aiBaseUrlInput.trim() || undefined,
				api_key: aiClearApiKey ? undefined : aiApiKeyInput.trim() || undefined,
				clear_api_key: aiClearApiKey || undefined,
				model: aiModelInput.trim() || undefined,
				timeout_seconds: Number(aiTimeoutInput) || 30
			});
		} catch (cause) {
			aiError = cause instanceof Error ? cause.message : 'Connection test failed.';
		} finally {
			aiTesting = false;
		}
	}

	async function handleResetAISettings() {
		if (!activeWorkspace) return;
		if (
			!window.confirm(
				`Reset AI settings for "${activeWorkspace.name}" to the server default? Any workspace-specific API key will be deleted.`
			)
		)
			return;
		aiBusy = true;
		aiError = null;
		aiNotice = null;
		aiTestResult = null;
		try {
			applyAISettingsToForm(await resetAISettings());
			aiNotice = 'AI settings reset to server default.';
		} catch (cause) {
			aiError = cause instanceof Error ? cause.message : 'Could not reset AI settings.';
		} finally {
			aiBusy = false;
		}
	}

	async function init() {
		await loadWorkspaces();
		try {
			me = await getMe();
		} catch {
			me = null;
		}
		if (activeWorkspace) {
			renameInput = activeWorkspace.name;
			await loadMembers(activeWorkspace.id);
		}
		await Promise.all([loadTokens(), loadAISettings(), loadAdmin()]);
	}

	async function handleRename(event: SubmitEvent) {
		event.preventDefault();
		if (!activeWorkspace || renameInput.trim() === '') return;
		wsBusy = true;
		wsError = null;
		wsNotice = null;
		try {
			await renameWorkspace(activeWorkspace.id, renameInput.trim());
			await loadWorkspaces();
			await loadAdmin();
			wsNotice = 'Workspace renamed.';
		} catch (cause) {
			wsError = cause instanceof Error ? cause.message : 'Could not rename workspace.';
		} finally {
			wsBusy = false;
		}
	}

	async function handleCreateWorkspace(event: SubmitEvent) {
		event.preventDefault();
		if (newWorkspaceName.trim() === '') {
			wsError = 'Enter a workspace name.';
			return;
		}
		wsBusy = true;
		wsError = null;
		wsNotice = null;
		try {
			const created = await createWorkspace(newWorkspaceName.trim());
			newWorkspaceName = '';
			setActiveWorkspace(created.id);
			if (typeof window !== 'undefined') window.location.reload();
		} catch (cause) {
			wsError = cause instanceof Error ? cause.message : 'Could not create workspace.';
			wsBusy = false;
		}
	}

	async function handleDeleteWorkspace() {
		if (!activeWorkspace) return;
		if (
			!window.confirm(
				`Delete workspace "${activeWorkspace.name}" and ALL its accounts, transactions, and budgets? This cannot be undone.`
			)
		)
			return;
		wsBusy = true;
		wsError = null;
		try {
			await deleteWorkspace(activeWorkspace.id);
			await loadWorkspaces();
			if (typeof window !== 'undefined') window.location.reload();
		} catch (cause) {
			wsError = cause instanceof Error ? cause.message : 'Could not delete workspace.';
			wsBusy = false;
		}
	}

	async function handleCreateInvite() {
		if (!activeWorkspace) return;
		wsBusy = true;
		wsError = null;
		wsNotice = null;
		try {
			createdInvite = await createWorkspaceInvite(activeWorkspace.id);
			inviteCopied = false;
		} catch (cause) {
			wsError = cause instanceof Error ? cause.message : 'Could not create invite.';
		} finally {
			wsBusy = false;
		}
	}

	async function copyInvite() {
		if (!createdInvite) return;
		try {
			await navigator.clipboard.writeText(createdInvite.token);
			inviteCopied = true;
		} catch {
			inviteCopied = false;
		}
	}

	async function handleRedeemInvite(event: SubmitEvent) {
		event.preventDefault();
		if (inviteTokenInput.trim() === '') return;
		wsBusy = true;
		wsError = null;
		wsNotice = null;
		try {
			const joined = await redeemWorkspaceInvite(inviteTokenInput.trim());
			inviteTokenInput = '';
			setActiveWorkspace(joined.workspace_id);
			if (typeof window !== 'undefined') window.location.reload();
		} catch (cause) {
			wsError = cause instanceof Error ? cause.message : 'Invalid or expired invite token.';
			wsBusy = false;
		}
	}

	async function handleRemoveMember(member: WorkspaceMember) {
		if (!activeWorkspace) return;
		const self = member.user_id === me?.user_id;
		const prompt = self
			? `Leave workspace "${activeWorkspace.name}"?`
			: `Remove ${member.login || member.display_name} from "${activeWorkspace.name}"?`;
		if (!window.confirm(prompt)) return;
		wsBusy = true;
		wsError = null;
		try {
			await removeWorkspaceMember(activeWorkspace.id, member.user_id);
			if (self) {
				await loadWorkspaces();
				if (typeof window !== 'undefined') window.location.reload();
				return;
			}
			await loadMembers(activeWorkspace.id);
			await loadAdmin();
		} catch (cause) {
			wsError = cause instanceof Error ? cause.message : 'Could not remove member.';
		} finally {
			wsBusy = false;
		}
	}

	// Admin handlers
	async function handleSaveTelegramLink(event: SubmitEvent) {
		event.preventDefault();
		adminError = null;
		adminNotice = null;
		const parsedId = Number(tgIdInput.trim());
		if (!Number.isInteger(parsedId) || parsedId <= 0) {
			adminError = 'Enter a valid numeric Telegram user ID.';
			return;
		}
		if (tgLoginInput.trim() === '') {
			adminError = 'Enter a Tailscale login email.';
			return;
		}
		adminBusy = true;
		try {
			await upsertTelegramLink({
				telegram_user_id: parsedId,
				tailscale_login: tgLoginInput.trim(),
				label: tgLabelInput.trim()
			});
			tgIdInput = '';
			tgLoginInput = '';
			tgLabelInput = '';
			await loadAdmin();
			adminNotice = 'Telegram mapping saved.';
		} catch (cause) {
			adminError = cause instanceof Error ? cause.message : 'Could not save Telegram mapping.';
		} finally {
			adminBusy = false;
		}
	}

	async function handleLinkWorkspaceChange(link: TelegramLink, workspaceId: string) {
		adminError = null;
		adminNotice = null;
		try {
			await upsertTelegramLink({
				telegram_user_id: link.telegram_user_id,
				tailscale_login: link.tailscale_login,
				active_workspace_id: workspaceId,
				label: link.label
			});
			await loadAdmin();
			adminNotice = `Updated active workspace for ${link.tailscale_login}.`;
		} catch (cause) {
			adminError = cause instanceof Error ? cause.message : 'Could not update active workspace.';
		}
	}

	async function handleDeleteTelegramLink(link: TelegramLink) {
		if (
			!window.confirm(
				`Remove Telegram mapping for ${link.telegram_user_id} (${link.tailscale_login})?`
			)
		)
			return;
		adminError = null;
		try {
			await deleteTelegramLink(link.telegram_user_id);
			await loadAdmin();
		} catch (cause) {
			adminError = cause instanceof Error ? cause.message : 'Could not delete Telegram mapping.';
		}
	}

	async function handleAdminAddMember(wsId: string) {
		const login = (memberEmailByWs.get(wsId) ?? '').trim();
		if (login === '') return;
		adminError = null;
		adminNotice = null;
		adminBusy = true;
		try {
			await adminAddWorkspaceMember(wsId, login, 'member');
			memberEmailByWs.set(wsId, '');
			await loadAdmin();
			if (activeWorkspace?.id === wsId) {
				await loadMembers(wsId);
			}
			adminNotice = `Added ${login} to workspace.`;
		} catch (cause) {
			adminError = cause instanceof Error ? cause.message : 'Could not add member.';
		} finally {
			adminBusy = false;
		}
	}

	// Token handlers
	function toggleScope(scope: TokenScope) {
		if (selectedScopes.includes(scope)) {
			selectedScopes = selectedScopes.filter((s) => s !== scope);
		} else {
			selectedScopes = [...selectedScopes, scope];
		}
	}

	async function handleCreateToken(event: SubmitEvent) {
		event.preventDefault();
		tokenFormError = null;
		if (tokenName.trim() === '') {
			tokenFormError = 'Enter a name for this token.';
			return;
		}
		if (selectedScopes.length === 0) {
			tokenFormError = 'Select at least one scope.';
			return;
		}
		creatingToken = true;
		try {
			const res = await createToken({ name: tokenName.trim(), scopes: selectedScopes });
			createdPlaintext = res.plaintext;
			createdTokenName = res.token.name;
			tokenCopied = false;
			tokenName = '';
			selectedScopes = ['read', 'write', 'mcp'];
			tokens = [res.token, ...tokens];
		} catch (cause) {
			tokenFormError = cause instanceof Error ? cause.message : 'The token could not be created.';
		} finally {
			creatingToken = false;
		}
	}

	async function copyToken() {
		if (!createdPlaintext) return;
		try {
			await navigator.clipboard.writeText(createdPlaintext);
			tokenCopied = true;
		} catch {
			tokenCopied = false;
		}
	}

	async function handleRevokeToken(token: ApiToken) {
		if (
			!window.confirm(`Revoke "${token.name}"? Any client using it will lose access immediately.`)
		)
			return;
		revokingId = token.id;
		tokenError = null;
		try {
			await revokeToken(token.id);
			await loadTokens();
		} catch (cause) {
			tokenError = cause instanceof Error ? cause.message : 'The token could not be revoked.';
		} finally {
			revokingId = null;
		}
	}

	onMount(() => void init());
</script>

<PageHeader
	title="Settings"
	description="Manage workspaces, sharing, AI assistant settings, Telegram user mappings, and API tokens."
/>

<!-- Workspaces & Sharing -->
<section
	class="mt-6 rounded-card border border-line bg-surface p-4 shadow-card sm:p-5"
	aria-labelledby="workspaces-heading"
>
	<div class="flex flex-wrap items-center justify-between gap-2">
		<div>
			<h2 id="workspaces-heading" class="text-base font-semibold tracking-tight">
				Workspaces &amp; Sharing
			</h2>
			{#if activeWorkspace}
				<p class="mt-0.5 text-xs text-ink-muted">
					Active: <strong>{activeWorkspace.name}</strong> ({activeWorkspace.role})
					{#if me?.login}
						· Signed in as {me.login}
					{/if}
				</p>
			{/if}
		</div>
	</div>

	{#if wsError}
		<div
			role="alert"
			class="mt-3 rounded-xl border border-negative/40 bg-negative/5 p-3 text-sm text-negative"
		>
			{wsError}
		</div>
	{/if}
	{#if wsNotice}
		<div
			role="status"
			class="mt-3 rounded-xl border border-positive/40 bg-positive/5 p-3 text-sm text-positive"
		>
			{wsNotice}
		</div>
	{/if}

	<div class="mt-4 grid gap-4 md:grid-cols-2">
		{#if activeWorkspace && isOwner}
			<form class="space-y-2" onsubmit={handleRename}>
				<label for="ws-rename" class="text-sm font-medium">Rename active workspace</label>
				<div class="flex gap-2">
					<input
						id="ws-rename"
						type="text"
						maxlength="80"
						class="min-h-10 min-w-0 flex-1 rounded-xl border border-line bg-surface px-3 text-sm outline-none focus:border-accent"
						bind:value={renameInput}
					/>
					<button
						type="submit"
						class="inline-flex min-h-10 items-center justify-center rounded-xl border border-line bg-surface px-4 text-sm font-semibold text-ink transition-colors hover:bg-surface-muted disabled:opacity-60"
						disabled={wsBusy}
					>
						Save
					</button>
				</div>
			</form>
		{/if}

		<form class="space-y-2" onsubmit={handleCreateWorkspace}>
			<label for="ws-new" class="text-sm font-medium">Create new workspace</label>
			<div class="flex gap-2">
				<input
					id="ws-new"
					type="text"
					maxlength="80"
					class="min-h-10 min-w-0 flex-1 rounded-xl border border-line bg-surface px-3 text-sm outline-none placeholder:text-ink-muted focus:border-accent"
					placeholder="e.g. Household"
					bind:value={newWorkspaceName}
				/>
				<button
					type="submit"
					class="inline-flex min-h-10 items-center justify-center rounded-xl bg-accent px-4 text-sm font-semibold text-on-accent transition-colors hover:bg-accent-strong disabled:opacity-60"
					disabled={wsBusy}
				>
					Create
				</button>
			</div>
		</form>
	</div>

	{#if activeWorkspace}
		<div class="mt-5 border-t border-line pt-4">
			<div class="flex flex-wrap items-center justify-between gap-2">
				<h3 class="text-sm font-semibold">Members ({members.length})</h3>
				<div class="flex flex-wrap gap-2">
					{#if isOwner}
						<button
							type="button"
							class="inline-flex min-h-9 items-center justify-center rounded-xl border border-line bg-surface px-3 text-xs font-semibold text-ink transition-colors hover:bg-surface-muted disabled:opacity-60"
							disabled={wsBusy}
							onclick={() => void handleCreateInvite()}
						>
							Create invite
						</button>
					{/if}
					{#if isOwner && workspaces.length > 1}
						<button
							type="button"
							class="inline-flex min-h-9 items-center justify-center rounded-xl border border-negative/40 bg-surface px-3 text-xs font-semibold text-negative transition-colors hover:bg-negative/5 disabled:opacity-60"
							disabled={wsBusy}
							onclick={() => void handleDeleteWorkspace()}
						>
							Delete workspace
						</button>
					{/if}
				</div>
			</div>

			{#if createdInvite}
				<div role="status" class="mt-3 rounded-xl border border-accent/40 bg-accent/5 p-3">
					<p class="text-xs text-ink-muted">
						Single-use invite token (expires {formatDate(createdInvite.expires_at)}):
					</p>
					<div class="mt-2 flex flex-col gap-2 sm:flex-row">
						<code
							class="block min-w-0 flex-1 overflow-x-auto rounded-lg border border-line bg-surface px-2.5 py-2 font-mono text-xs break-all select-all"
						>
							{createdInvite.token}
						</code>
						<button
							type="button"
							class="inline-flex min-h-9 shrink-0 items-center justify-center rounded-lg bg-accent px-3 text-xs font-semibold text-on-accent"
							onclick={() => void copyInvite()}
						>
							{inviteCopied ? 'Copied' : 'Copy'}
						</button>
					</div>
				</div>
			{/if}

			{#if members.length > 0}
				<ul class="mt-3 divide-y divide-line rounded-xl border border-line">
					{#each members as member (member.user_id)}
						<li class="flex flex-wrap items-center justify-between gap-2 px-3 py-2.5 text-sm">
							<div class="min-w-0">
								<span class="font-medium">{member.login || member.display_name}</span>
								<span
									class="ml-2 rounded-full bg-surface-muted px-2 py-0.5 text-[0.65rem] font-medium tracking-wide text-ink-muted uppercase"
								>
									{member.role}
								</span>
							</div>
							{#if member.role !== 'owner' && (isOwner || member.user_id === me?.user_id)}
								<button
									type="button"
									class="text-xs font-semibold text-negative hover:underline disabled:opacity-60"
									disabled={wsBusy}
									onclick={() => void handleRemoveMember(member)}
								>
									{member.user_id === me?.user_id ? 'Leave' : 'Remove'}
								</button>
							{/if}
						</li>
					{/each}
				</ul>
			{/if}
		</div>
	{/if}

	<form class="mt-4 border-t border-line pt-4" onsubmit={handleRedeemInvite}>
		<label for="ws-invite" class="text-sm font-medium">Join workspace with invite token</label>
		<div class="mt-2 flex gap-2">
			<input
				id="ws-invite"
				type="text"
				autocomplete="off"
				class="min-h-10 min-w-0 flex-1 rounded-xl border border-line bg-surface px-3 font-mono text-xs outline-none placeholder:text-ink-muted focus:border-accent"
				placeholder="Paste invite token"
				bind:value={inviteTokenInput}
			/>
			<button
				type="submit"
				class="inline-flex min-h-10 items-center justify-center rounded-xl border border-line bg-surface px-4 text-sm font-semibold text-ink transition-colors hover:bg-surface-muted disabled:opacity-60"
				disabled={wsBusy}
			>
				Join
			</button>
		</div>
	</form>
</section>

<!-- AI Assistant -->
<section
	class="mt-6 rounded-card border border-line bg-surface p-4 shadow-card sm:p-5"
	aria-labelledby="ai-settings-heading"
>
	<div class="flex flex-wrap items-center justify-between gap-2">
		<div>
			<div class="flex flex-wrap items-center gap-2">
				<h2 id="ai-settings-heading" class="text-base font-semibold tracking-tight">
					AI Assistant
				</h2>
				{#if aiSettings}
					{#if aiSettings.source === 'workspace'}
						<span
							class="rounded-full bg-accent/15 px-2 py-0.5 text-[0.65rem] font-semibold tracking-wide text-accent uppercase"
						>
							Workspace
						</span>
					{:else if aiSettings.source === 'server'}
						<span
							class="rounded-full bg-positive/10 px-2 py-0.5 text-[0.65rem] font-semibold tracking-wide text-positive uppercase"
						>
							Server default
						</span>
					{:else}
						<span
							class="rounded-full bg-surface-muted px-2 py-0.5 text-[0.65rem] font-medium tracking-wide text-ink-muted uppercase"
						>
							Disabled
						</span>
					{/if}
				{/if}
			</div>
			<p class="mt-0.5 text-xs text-ink-muted">
				Configure an OpenAI-compatible cloud API or local model (Ollama, LM Studio) for
				{#if activeWorkspace}
					<strong>{activeWorkspace.name}</strong>.
				{:else}
					this workspace.
				{/if}
			</p>
		</div>
	</div>

	{#if aiError}
		<div
			role="alert"
			class="mt-3 rounded-xl border border-negative/40 bg-negative/5 p-3 text-sm text-negative"
		>
			{aiError}
		</div>
	{/if}
	{#if aiNotice}
		<div
			role="status"
			class="mt-3 rounded-xl border border-positive/40 bg-positive/5 p-3 text-sm text-positive"
		>
			{aiNotice}
		</div>
	{/if}
	{#if aiTestResult}
		<div
			role="status"
			class="mt-3 rounded-xl border p-3 text-sm {aiTestResult.ok
				? 'border-positive/40 bg-positive/5 text-positive'
				: 'border-negative/40 bg-negative/5 text-negative'}"
		>
			<p class="font-semibold">
				{aiTestResult.ok ? 'Connection OK' : 'Connection failed'} · {aiTestResult.latency_ms} ms
			</p>
			<p class="mt-0.5 text-xs">
				Model: <code class="font-mono">{aiTestResult.model}</code> — {aiTestResult.message}
			</p>
		</div>
	{/if}

	{#if aiLoading}
		<div class="mt-4 h-24 animate-pulse rounded-xl border border-line bg-surface-muted"></div>
	{:else}
		{#if !canEditAI}
			<p
				class="mt-3 rounded-xl border border-line bg-surface-muted px-3 py-2 text-xs text-ink-muted"
			>
				Only workspace owners or admins can edit AI provider settings.
			</p>
		{/if}

		{#if canEditAI}
			<div class="mt-4 flex flex-wrap items-center gap-2">
				<span class="text-xs font-medium text-ink-muted">Presets:</span>
				{#each aiPresets as preset (preset.label)}
					<button
						type="button"
						class="inline-flex min-h-8 items-center justify-center rounded-lg border border-line bg-surface px-2.5 text-xs font-medium text-ink transition-colors hover:bg-surface-muted"
						onclick={() => applyAIPreset(preset)}
					>
						{preset.label}
					</button>
				{/each}
			</div>
		{/if}

		<form class="mt-4 space-y-4" onsubmit={handleSaveAISettings} novalidate>
			<label class="flex min-h-9 items-center gap-2 text-sm font-medium">
				<input
					type="checkbox"
					class="size-4 accent-[var(--token-accent)]"
					bind:checked={aiEnabledInput}
					disabled={!canEditAI || aiBusy}
				/>
				Enable AI for this workspace
			</label>

			<div class="grid gap-4 sm:grid-cols-2">
				<div>
					<label for="ai-base-url" class="text-sm font-medium">API Base URL</label>
					<input
						id="ai-base-url"
						type="url"
						class="mt-1.5 min-h-10 w-full rounded-xl border border-line bg-surface px-3 text-sm outline-none placeholder:text-ink-muted focus:border-accent disabled:opacity-60"
						placeholder="https://api.openai.com/v1"
						bind:value={aiBaseUrlInput}
						disabled={!canEditAI || aiBusy}
					/>
				</div>

				<div>
					<label for="ai-api-key" class="text-sm font-medium">API Key</label>
					<input
						id="ai-api-key"
						type="password"
						autocomplete="new-password"
						class="mt-1.5 min-h-10 w-full rounded-xl border border-line bg-surface px-3 text-sm outline-none placeholder:text-ink-muted focus:border-accent disabled:opacity-60"
						placeholder={aiSettings?.has_api_key
							? 'Saved (enter a new key to replace)'
							: 'Optional for local Ollama / LM Studio'}
						bind:value={aiApiKeyInput}
						disabled={!canEditAI || aiBusy || aiClearApiKey}
					/>
					{#if canEditAI && aiSettings?.has_api_key}
						<label class="mt-1.5 flex items-center gap-2 text-xs text-ink-muted">
							<input
								type="checkbox"
								class="size-3.5 accent-[var(--token-accent)]"
								bind:checked={aiClearApiKey}
								disabled={aiBusy}
							/>
							Clear stored key
						</label>
					{/if}
				</div>

				<div>
					<label for="ai-model" class="text-sm font-medium">Chat Model</label>
					<input
						id="ai-model"
						type="text"
						class="mt-1.5 min-h-10 w-full rounded-xl border border-line bg-surface px-3 text-sm outline-none placeholder:text-ink-muted focus:border-accent disabled:opacity-60"
						placeholder="gpt-4o-mini"
						bind:value={aiModelInput}
						disabled={!canEditAI || aiBusy}
					/>
				</div>

				<div>
					<label for="ai-vision-model" class="text-sm font-medium"
						>Vision Model <span class="text-xs font-normal text-ink-muted">(optional)</span></label
					>
					<input
						id="ai-vision-model"
						type="text"
						class="mt-1.5 min-h-10 w-full rounded-xl border border-line bg-surface px-3 text-sm outline-none placeholder:text-ink-muted focus:border-accent disabled:opacity-60"
						placeholder="Defaults to chat model"
						bind:value={aiVisionModelInput}
						disabled={!canEditAI || aiBusy}
					/>
				</div>

				<div>
					<label for="ai-timeout" class="text-sm font-medium">Timeout (seconds)</label>
					<input
						id="ai-timeout"
						type="number"
						min="5"
						max="120"
						class="mt-1.5 min-h-10 w-full rounded-xl border border-line bg-surface px-3 text-sm outline-none focus:border-accent disabled:opacity-60"
						bind:value={aiTimeoutInput}
						disabled={!canEditAI || aiBusy}
					/>
				</div>
			</div>

			{#if canEditAI}
				<div class="flex flex-wrap gap-2">
					<button
						type="submit"
						class="inline-flex min-h-10 items-center justify-center rounded-xl bg-accent px-4 text-sm font-semibold text-on-accent transition-colors hover:bg-accent-strong disabled:opacity-60"
						disabled={aiBusy || aiTesting}
					>
						{aiBusy ? 'Saving…' : 'Save AI settings'}
					</button>
					<button
						type="button"
						class="inline-flex min-h-10 items-center justify-center rounded-xl border border-line bg-surface px-4 text-sm font-semibold text-ink transition-colors hover:bg-surface-muted disabled:opacity-60"
						disabled={aiBusy || aiTesting}
						onclick={() => void handleTestAIConnection()}
					>
						{aiTesting ? 'Testing…' : 'Test connection'}
					</button>
					{#if aiSettings?.source === 'workspace'}
						<button
							type="button"
							class="inline-flex min-h-10 items-center justify-center rounded-xl border border-negative/40 bg-surface px-4 text-sm font-semibold text-negative transition-colors hover:bg-negative/5 disabled:opacity-60"
							disabled={aiBusy || aiTesting}
							onclick={() => void handleResetAISettings()}
						>
							Reset to server default
						</button>
					{/if}
				</div>
			{/if}

			<p class="text-xs text-ink-muted">
				API keys are encrypted at rest with AES-256-GCM (derived from <code
					class="rounded bg-surface-muted px-1 py-0.5 font-mono">TOKEN_PEPPER</code
				>) and never returned after saving. Receipt images are sent to the configured AI provider
				only when you explicitly request AI processing.
			</p>
		</form>
	{/if}
</section>

<!-- Admin Panel -->
{#if me?.is_admin}
	<section
		class="mt-6 rounded-card border border-line bg-surface p-4 shadow-card sm:p-5"
		aria-labelledby="admin-heading"
	>
		<div class="flex items-center gap-2">
			<h2 id="admin-heading" class="text-base font-semibold tracking-tight">Admin</h2>
			<span
				class="rounded-full bg-accent/15 px-2 py-0.5 text-[0.65rem] font-semibold tracking-wide text-accent uppercase"
			>
				Admin
			</span>
		</div>
		<p class="mt-1 text-xs text-ink-muted">
			Map Telegram user IDs to Tailscale emails and manage workspace memberships without editing
			environment variables.
		</p>

		{#if adminError}
			<div
				role="alert"
				class="mt-3 rounded-xl border border-negative/40 bg-negative/5 p-3 text-sm text-negative"
			>
				{adminError}
			</div>
		{/if}
		{#if adminNotice}
			<div
				role="status"
				class="mt-3 rounded-xl border border-positive/40 bg-positive/5 p-3 text-sm text-positive"
			>
				{adminNotice}
			</div>
		{/if}

		<!-- Telegram User Mappings -->
		<div class="mt-4">
			<h3 class="text-sm font-semibold">Telegram User Mappings</h3>
			<form class="mt-3 grid gap-3 sm:grid-cols-3" onsubmit={handleSaveTelegramLink} novalidate>
				<input
					type="text"
					inputmode="numeric"
					class="min-h-10 rounded-xl border border-line bg-surface px-3 text-sm outline-none placeholder:text-ink-muted focus:border-accent"
					placeholder="Telegram User ID"
					bind:value={tgIdInput}
					required
				/>
				<input
					type="email"
					list="known-tailscale-users"
					class="min-h-10 rounded-xl border border-line bg-surface px-3 text-sm outline-none placeholder:text-ink-muted focus:border-accent"
					placeholder="Tailscale email"
					bind:value={tgLoginInput}
					required
				/>
				<div class="flex gap-2">
					<input
						type="text"
						class="min-h-10 min-w-0 flex-1 rounded-xl border border-line bg-surface px-3 text-sm outline-none placeholder:text-ink-muted focus:border-accent"
						placeholder="Label (optional)"
						bind:value={tgLabelInput}
					/>
					<button
						type="submit"
						class="inline-flex min-h-10 shrink-0 items-center justify-center rounded-xl bg-accent px-4 text-sm font-semibold text-on-accent transition-colors hover:bg-accent-strong disabled:opacity-60"
						disabled={adminBusy}
					>
						Save
					</button>
				</div>
			</form>

			<datalist id="known-tailscale-users">
				{#each adminUsers as user (user.id)}
					{#if user.login}
						<option value={user.login}></option>
					{/if}
				{/each}
			</datalist>

			{#if telegramLinks.length === 0}
				<p class="mt-3 text-xs text-ink-muted">No Telegram mappings configured yet.</p>
			{:else}
				<ul class="mt-3 space-y-2">
					{#each telegramLinks as link (link.telegram_user_id)}
						<li
							class="flex flex-col gap-2 rounded-xl border border-line p-3 sm:flex-row sm:items-center sm:justify-between"
						>
							<div class="min-w-0">
								<p class="text-sm font-medium">
									{link.tailscale_login}
									{#if link.label}
										<span class="text-xs text-ink-muted">({link.label})</span>
									{/if}
								</p>
								<p class="font-mono text-xs text-ink-muted">ID: {link.telegram_user_id}</p>
							</div>
							<div class="flex items-center gap-2">
								<select
									aria-label="Active workspace for {link.tailscale_login}"
									class="min-h-9 rounded-lg border border-line bg-surface px-2 text-xs outline-none focus:border-accent"
									value={link.active_workspace_id}
									onchange={(event) =>
										void handleLinkWorkspaceChange(
											link,
											(event.currentTarget as HTMLSelectElement).value
										)}
								>
									{#each link.workspaces as ws (ws.id)}
										<option value={ws.id}>{ws.name}</option>
									{/each}
								</select>
								<button
									type="button"
									class="inline-flex min-h-9 items-center justify-center rounded-lg border border-negative/40 bg-surface px-3 text-xs font-semibold text-negative hover:bg-negative/5"
									onclick={() => void handleDeleteTelegramLink(link)}
								>
									Remove
								</button>
							</div>
						</li>
					{/each}
				</ul>
			{/if}
		</div>

		<!-- All Workspaces (Admin) -->
		<div class="mt-5 border-t border-line pt-4">
			<h3 class="text-sm font-semibold">All Workspaces ({adminWorkspaces.length})</h3>
			<ul class="mt-3 space-y-2">
				{#each adminWorkspaces as ws (ws.id)}
					<li class="rounded-xl border border-line p-3">
						<div class="flex flex-wrap items-center justify-between gap-2">
							<div class="min-w-0">
								<p class="text-sm font-medium">{ws.name}</p>
								<p class="text-xs text-ink-muted">
									Owner: {ws.owner_login || ws.owner_user_id} · {ws.member_count}
									{ws.member_count === 1 ? 'member' : 'members'}
								</p>
							</div>
							<div class="flex gap-2">
								<input
									type="email"
									list="known-tailscale-users"
									class="min-h-9 w-44 rounded-lg border border-line bg-surface px-2.5 text-xs outline-none placeholder:text-ink-muted focus:border-accent"
									placeholder="Add member email"
									value={memberEmailByWs.get(ws.id) ?? ''}
									oninput={(event) =>
										memberEmailByWs.set(ws.id, (event.currentTarget as HTMLInputElement).value)}
								/>
								<button
									type="button"
									class="inline-flex min-h-9 items-center justify-center rounded-lg border border-line bg-surface px-3 text-xs font-semibold text-ink hover:bg-surface-muted disabled:opacity-60"
									disabled={adminBusy}
									onclick={() => void handleAdminAddMember(ws.id)}
								>
									Add
								</button>
							</div>
						</div>
					</li>
				{/each}
			</ul>
		</div>
	</section>
{/if}

<!-- API Tokens -->
{#if createdPlaintext}
	<section
		role="status"
		class="mt-6 rounded-card border border-accent/40 bg-accent/5 p-4 shadow-card sm:p-5"
	>
		<div class="flex flex-wrap items-start justify-between gap-3">
			<div class="min-w-0">
				<h2 class="text-sm font-semibold">Token created: {createdTokenName}</h2>
				<p class="mt-1 text-xs text-ink-muted">
					Copy this token now — for security, it will not be shown again.
				</p>
			</div>
			<button
				type="button"
				class="inline-flex min-h-9 items-center justify-center rounded-xl border border-line bg-surface px-3 text-xs font-semibold text-ink transition-colors hover:bg-surface-muted"
				onclick={() => {
					createdPlaintext = null;
					tokenCopied = false;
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
				{tokenCopied ? 'Copied' : 'Copy'}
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

	<form class="mt-4 space-y-4" onsubmit={handleCreateToken} novalidate>
		{#if tokenFormError}
			<div
				role="alert"
				class="rounded-xl border border-negative/40 bg-negative/5 p-3 text-sm text-negative"
			>
				{tokenFormError}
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
				bind:value={tokenName}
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
			disabled={creatingToken}
		>
			{creatingToken ? 'Creating…' : 'Create token'}
		</button>
	</form>
</section>

<section class="mt-6" aria-labelledby="tokens-heading">
	<h2 id="tokens-heading" class="mb-3 text-base font-semibold tracking-tight">API tokens</h2>

	{#if tokenError}
		<div role="alert" class="mb-4 rounded-card border border-negative/40 bg-negative/5 p-4">
			<p class="text-sm font-semibold text-negative">Token error</p>
			<p class="mt-1 text-sm text-ink-muted">{tokenError}</p>
		</div>
	{/if}

	{#if tokensLoading}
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
								onclick={() => void handleRevokeToken(token)}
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
		Send tokens as
		<code class="rounded bg-surface-muted px-1.5 py-0.5 font-mono"
			>Authorization: Bearer &lt;token&gt;</code
		>
		to <code class="rounded bg-surface-muted px-1.5 py-0.5 font-mono">/api/v1/*</code> or
		<code class="rounded bg-surface-muted px-1.5 py-0.5 font-mono">/mcp</code>.
	</p>
</section>
