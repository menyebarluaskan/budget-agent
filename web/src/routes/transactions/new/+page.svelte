<script lang="ts">
	import { goto } from '$app/navigation';
	import { resolve } from '$app/paths';
	import { page } from '$app/state';
	import { onMount } from 'svelte';
	import {
		createTransaction,
		createTransfer,
		listAccounts,
		listTags,
		uploadReceipt,
		updateReceiptTransaction
	} from '$lib/api/client';
	import type { Account, Tag, TransactionInput, TransferInput } from '$lib/api/types';
	import TransferForm from '$lib/components/accounts/TransferForm.svelte';
	import ButtonLink from '$lib/components/ButtonLink.svelte';
	import EmptyState from '$lib/components/EmptyState.svelte';
	import PageHeader from '$lib/components/PageHeader.svelte';
	import TransactionForm from '$lib/components/transactions/TransactionForm.svelte';

	let mode = $state<'transaction' | 'transfer'>('transaction');
	let accounts = $state<Account[]>([]);
	let tags = $state<Tag[]>([]);
	let loading = $state(true);
	let saving = $state(false);
	let error = $state<string | null>(null);
	let receiptFiles = $state<FileList | null>(null);

	const canTransfer = $derived(
		accounts.some(
			(a, i) =>
				!a.archived && accounts.slice(i + 1).some((b) => !b.archived && b.currency === a.currency)
		)
	);

	async function load() {
		loading = true;
		error = null;
		try {
			const [accountList, tagList] = await Promise.all([listAccounts(), listTags()]);
			accounts = accountList;
			tags = tagList;
		} catch (cause) {
			error = cause instanceof Error ? cause.message : 'Accounts and tags could not be loaded.';
		} finally {
			loading = false;
		}
	}

	async function save(input: TransactionInput) {
		saving = true;
		error = null;
		try {
			const created = await createTransaction(input);
			// Upload receipt if selected and link to transaction
			if (receiptFiles && receiptFiles.length > 0) {
				const receipt = await uploadReceipt(receiptFiles[0]);
				await updateReceiptTransaction(receipt.receipt_id, created.id);
			}
			await goto(resolve('/transactions/[id]', { id: created.id }));
		} catch (cause) {
			error = cause instanceof Error ? cause.message : 'The transaction could not be saved.';
		} finally {
			saving = false;
		}
	}

	async function saveTransfer(input: TransferInput) {
		saving = true;
		error = null;
		try {
			await createTransfer(input);
			// eslint-disable-next-line svelte/no-navigation-without-resolve
			await goto(`${resolve('/transactions')}?transfers=1`);
		} catch (cause) {
			error = cause instanceof Error ? cause.message : 'The transfer could not be saved.';
		} finally {
			saving = false;
		}
	}

	function handleReceiptChange(files: FileList | null) {
		receiptFiles = files;
	}

	onMount(() => {
		if (page.url.searchParams.get('type') === 'transfer') {
			mode = 'transfer';
		}
		void load();
	});
</script>

<PageHeader
	title={mode === 'transfer' ? 'New transfer' : 'New transaction'}
	description={mode === 'transfer'
		? 'Move money between two same-currency accounts.'
		: 'Record an expense or income with a signed amount, account, tags, and date.'}
/>

{#if loading}
	<div class="mt-6 space-y-4" aria-hidden="true">
		<div class="h-64 animate-pulse rounded-card border border-line bg-surface"></div>
		<div class="h-64 animate-pulse rounded-card border border-line bg-surface"></div>
	</div>
{:else if error && accounts.length === 0}
	<div role="alert" class="mt-6 rounded-card border border-negative/40 bg-negative/5 p-5">
		<h2 class="text-sm font-semibold text-negative">Couldn't load accounts</h2>
		<p class="mt-1 text-sm text-ink-muted">{error}</p>
		<button
			type="button"
			class="mt-4 inline-flex min-h-10 items-center justify-center rounded-xl bg-accent px-4 text-sm font-semibold text-on-accent transition-colors hover:bg-accent-strong"
			onclick={() => void load()}
		>
			Try again
		</button>
	</div>
{:else if accounts.length === 0}
	<div class="mt-6">
		<EmptyState
			icon="accounts"
			title="Add an account first"
			description="Transactions belong to an account. Create a wallet, savings, or credit account to get started."
		>
			{#snippet actions()}
				<ButtonLink href="/accounts">Go to accounts</ButtonLink>
				<ButtonLink href="/transactions" variant="secondary">Back to transactions</ButtonLink>
			{/snippet}
		</EmptyState>
	</div>
{:else}
	<div
		class="mt-6 inline-flex rounded-xl border border-line bg-surface-muted p-1"
		role="tablist"
		aria-label="Entry type"
	>
		<button
			type="button"
			role="tab"
			aria-selected={mode === 'transaction'}
			class={`min-h-9 rounded-lg px-4 text-sm font-semibold transition-colors ${
				mode === 'transaction' ? 'bg-surface text-ink shadow-card' : 'text-ink-muted hover:text-ink'
			}`}
			onclick={() => {
				mode = 'transaction';
				error = null;
			}}
		>
			Transaction
		</button>
		<button
			type="button"
			role="tab"
			aria-selected={mode === 'transfer'}
			class={`min-h-9 rounded-lg px-4 text-sm font-semibold transition-colors ${
				mode === 'transfer' ? 'bg-surface text-ink shadow-card' : 'text-ink-muted hover:text-ink'
			}`}
			onclick={() => {
				mode = 'transfer';
				error = null;
			}}
		>
			Transfer
		</button>
	</div>

	<div class="mt-6">
		{#if mode === 'transfer'}
			{#if !canTransfer}
				<div class="rounded-card border border-line bg-surface p-5 shadow-card">
					<h2 class="text-sm font-semibold">Need two matching accounts</h2>
					<p class="mt-1 text-sm text-ink-muted">
						Transfers require at least two active accounts using the same currency.
					</p>
					<div class="mt-4">
						<ButtonLink href="/accounts" variant="secondary">Go to accounts</ButtonLink>
					</div>
				</div>
			{:else}
				<div class="rounded-card border border-line bg-surface p-4 shadow-card sm:p-5">
					<TransferForm
						{accounts}
						submitLabel="Save transfer"
						busy={saving}
						{error}
						onSubmit={saveTransfer}
					/>
				</div>
			{/if}
		{:else}
			<TransactionForm
				{accounts}
				{tags}
				submitLabel="Save transaction"
				busy={saving}
				{error}
				onSubmit={save}
				onTagsChange={(next) => (tags = next)}
				{receiptFiles}
				onReceiptChange={handleReceiptChange}
			/>
		{/if}
	</div>
{/if}
