import { getActiveWorkspaceId } from '../activeWorkspace';
import type {
	Account,
	AccountInput,
	AccountUpdate,
	AdminWorkspacesResponse,
	ApiToken,
	ApiTokenCreated,
	ApiTokenInput,
	Budget,
	BudgetInput,
	BudgetSummary,
	BudgetTrend,
	BudgetUpdate,
	CurrentUser,
	Dashboard,
	DateRange,
	Receipt,
	ReceiptProcessAIResponse,
	ReceiptUploadResponse,
	SpendingAnalytics,
	Tag,
	TagInput,
	TagUpdate,
	TelegramLink,
	TelegramLinkInput,
	TestAIConnectionInput,
	TestAIConnectionResult,
	Transaction,
	TransactionFilters,
	TransactionInput,
	TransactionPage,
	TransactionUpdate,
	Transfer,
	TransferInput,
	UpdateWorkspaceAISettingsInput,
	Workspace,
	WorkspaceAISettings,
	WorkspaceInvite,
	WorkspaceMember
} from './types';

export class ApiError extends Error {
	readonly status: number;

	constructor(status: number, message: string) {
		super(message);
		this.name = 'ApiError';
		this.status = status;
	}
}

type Fetcher = (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;

async function requestJSON<T>(path: string, fetcher: Fetcher, init?: RequestInit): Promise<T> {
	const response = await fetcher(path, {
		...init,
		headers: {
			Accept: 'application/json',
			...(getActiveWorkspaceId() ? { 'X-Workspace-Id': getActiveWorkspaceId()! } : {}),
			...(init?.body ? { 'Content-Type': 'application/json' } : {}),
			...init?.headers
		}
	});
	if (!response.ok) {
		throw new ApiError(response.status, await errorMessage(response));
	}
	return (await response.json()) as T;
}

async function requestVoid(path: string, fetcher: Fetcher, init?: RequestInit): Promise<void> {
	const response = await fetcher(path, {
		...init,
		headers: {
			Accept: 'application/json',
			...(getActiveWorkspaceId() ? { 'X-Workspace-Id': getActiveWorkspaceId()! } : {}),
			...init?.headers
		}
	});
	if (!response.ok) {
		throw new ApiError(response.status, await errorMessage(response));
	}
}

async function errorMessage(response: Response): Promise<string> {
	try {
		const body = (await response.json()) as { detail?: unknown; title?: unknown };
		if (typeof body.detail === 'string' && body.detail !== '') {
			return body.detail;
		}
		if (typeof body.title === 'string' && body.title !== '') {
			return body.title;
		}
	} catch {
		// The response was not JSON; fall through to the status text.
	}
	return `Request failed with status ${response.status}`;
}

function unwrapList<T>(body: Record<string, T[] | undefined> | T[], key: string): T[] {
	return Array.isArray(body) ? body : (body[key] ?? []);
}

/** Fetch the dashboard read model for an inclusive date range. */
export function getDashboard(range: DateRange, fetcher: Fetcher = fetch): Promise<Dashboard> {
	const params = new URLSearchParams({ from: range.from, to: range.to });
	return requestJSON<Dashboard>(`/api/v1/dashboard?${params.toString()}`, fetcher);
}

/** Fetch spending by tag and the monthly trend for the chart panels. */
export function getSpendingAnalytics(
	range: DateRange,
	months = 6,
	fetcher: Fetcher = fetch
): Promise<SpendingAnalytics> {
	const params = new URLSearchParams({
		from: range.from,
		to: range.to,
		months: String(months)
	});
	return requestJSON<SpendingAnalytics>(`/api/v1/analytics/spending?${params.toString()}`, fetcher);
}

/** Fetch accounts with their current balances. */
export function listAccounts(fetcher: Fetcher = fetch): Promise<Account[]> {
	return requestJSON<{ accounts?: Account[] } | Account[]>('/api/v1/accounts', fetcher).then(
		(body) => unwrapList<Account>(body, 'accounts')
	);
}

/** Create a wallet, savings, or credit account. */
export function createAccount(input: AccountInput, fetcher: Fetcher = fetch): Promise<Account> {
	return requestJSON<Account>('/api/v1/accounts', fetcher, {
		method: 'POST',
		body: JSON.stringify(input)
	});
}

/** Update an account name, archived flag, or opening balance. */
export function updateAccount(
	id: string,
	input: AccountUpdate,
	fetcher: Fetcher = fetch
): Promise<Account> {
	return requestJSON<Account>(`/api/v1/accounts/${encodeURIComponent(id)}`, fetcher, {
		method: 'PATCH',
		body: JSON.stringify(input)
	});
}

/** Delete an account and, by cascade, its transactions. */
export function deleteAccount(id: string, fetcher: Fetcher = fetch): Promise<void> {
	return requestVoid(`/api/v1/accounts/${encodeURIComponent(id)}`, fetcher, { method: 'DELETE' });
}

/** Fetch every tag in the workspace. */
export function listTags(fetcher: Fetcher = fetch): Promise<Tag[]> {
	return requestJSON<{ tags?: Tag[] } | Tag[]>('/api/v1/tags', fetcher).then((body) =>
		unwrapList<Tag>(body, 'tags')
	);
}

/** Create a tag with a unique name and a hex color. */
export function createTag(input: TagInput, fetcher: Fetcher = fetch): Promise<Tag> {
	return requestJSON<Tag>('/api/v1/tags', fetcher, {
		method: 'POST',
		body: JSON.stringify(input)
	});
}

/** Rename or recolor a tag. */
export function updateTag(id: string, input: TagUpdate, fetcher: Fetcher = fetch): Promise<Tag> {
	return requestJSON<Tag>(`/api/v1/tags/${encodeURIComponent(id)}`, fetcher, {
		method: 'PATCH',
		body: JSON.stringify(input)
	});
}

/** Fetch one cursor-paginated transaction page. */
export function listTransactions(
	filters: TransactionFilters = {},
	fetcher: Fetcher = fetch
): Promise<TransactionPage> {
	const params = new URLSearchParams();
	if (filters.accountId) params.set('account_id', filters.accountId);
	for (const tagID of filters.tagIds ?? []) {
		params.append('tag', tagID);
	}
	if (filters.from) params.set('from', filters.from);
	if (filters.to) params.set('to', filters.to);
	if (filters.minAmountMinor !== undefined) {
		params.set('min_amount_minor', String(filters.minAmountMinor));
	}
	if (filters.maxAmountMinor !== undefined) {
		params.set('max_amount_minor', String(filters.maxAmountMinor));
	}
	if (filters.q) params.set('q', filters.q);
	if (filters.source) params.set('source', filters.source);
	if (filters.includeTransfers) params.set('include_transfers', 'true');
	if (filters.sort) params.set('sort', filters.sort);
	if (filters.limit !== undefined) params.set('limit', String(filters.limit));
	if (filters.cursor) params.set('cursor', filters.cursor);

	const query = params.toString();
	return requestJSON<TransactionPage>(`/api/v1/transactions${query ? `?${query}` : ''}`, fetcher);
}

/** Fetch a single transaction with its tags. */
export function getTransaction(id: string, fetcher: Fetcher = fetch): Promise<Transaction> {
	return requestJSON<Transaction>(`/api/v1/transactions/${encodeURIComponent(id)}`, fetcher);
}

/** Create a manual transaction. */
export function createTransaction(
	input: TransactionInput,
	fetcher: Fetcher = fetch
): Promise<Transaction> {
	return requestJSON<Transaction>('/api/v1/transactions', fetcher, {
		method: 'POST',
		body: JSON.stringify(input)
	});
}

/** Update an existing transaction, leaving omitted fields unchanged. */
export function updateTransaction(
	id: string,
	input: TransactionUpdate,
	fetcher: Fetcher = fetch
): Promise<Transaction> {
	return requestJSON<Transaction>(`/api/v1/transactions/${encodeURIComponent(id)}`, fetcher, {
		method: 'PATCH',
		body: JSON.stringify(input)
	});
}

/** Delete a transaction. */
export function deleteTransaction(id: string, fetcher: Fetcher = fetch): Promise<void> {
	return requestVoid(`/api/v1/transactions/${encodeURIComponent(id)}`, fetcher, {
		method: 'DELETE'
	});
}

/** Move money between two same-currency accounts. */
export function createTransfer(input: TransferInput, fetcher: Fetcher = fetch): Promise<Transfer> {
	return requestJSON<Transfer>('/api/v1/transfers', fetcher, {
		method: 'POST',
		body: JSON.stringify(input)
	});
}

/** Fetch a single account. */
export function getAccount(id: string, fetcher: Fetcher = fetch): Promise<Account> {
	return requestJSON<Account>(`/api/v1/accounts/${encodeURIComponent(id)}`, fetcher);
}

/** Fetch a budget summary (spent per tag). */
export function getBudgetSummary(id: string, fetcher: Fetcher = fetch): Promise<BudgetSummary[]> {
	return requestJSON<{ summary?: BudgetSummary[] } | BudgetSummary[]>(
		`/api/v1/budgets/${encodeURIComponent(id)}/summary`,
		fetcher
	).then((body) => unwrapList<BudgetSummary>(body, 'summary'));
}
/** Fetch every budget in the workspace. */
export function listBudgets(fetcher: Fetcher = fetch): Promise<Budget[]> {
	return requestJSON<{ budgets?: Budget[] } | Budget[]>('/api/v1/budgets', fetcher).then((body) =>
		unwrapList<Budget>(body, 'budgets')
	);
}

/** Fetch one budget with its tags. */
export function getBudget(id: string, fetcher: Fetcher = fetch): Promise<Budget> {
	return requestJSON<Budget>(`/api/v1/budgets/${encodeURIComponent(id)}`, fetcher);
}

/** Fetch spending for the most recent periods of a budget. */
export function getBudgetTrend(
	id: string,
	options: { periods?: number; to?: string } = {},
	fetcher: Fetcher = fetch
): Promise<BudgetTrend> {
	const params = new URLSearchParams();
	if (options.periods !== undefined) params.set('periods', String(options.periods));
	if (options.to) params.set('to', options.to);
	const query = params.toString();
	return requestJSON<BudgetTrend>(
		`/api/v1/budgets/${encodeURIComponent(id)}/trend${query ? `?${query}` : ''}`,
		fetcher
	);
}

/** Create a weekly or monthly tag-based budget. */
export function createBudget(input: BudgetInput, fetcher: Fetcher = fetch): Promise<Budget> {
	return requestJSON<Budget>('/api/v1/budgets', fetcher, {
		method: 'POST',
		body: JSON.stringify(input)
	});
}

/** Update a budget, leaving omitted fields unchanged. */
export function updateBudget(
	id: string,
	input: BudgetUpdate,
	fetcher: Fetcher = fetch
): Promise<Budget> {
	return requestJSON<Budget>(`/api/v1/budgets/${encodeURIComponent(id)}`, fetcher, {
		method: 'PATCH',
		body: JSON.stringify(input)
	});
}

/** Delete a budget. Tag and transaction data is unaffected. */
export function deleteBudget(id: string, fetcher: Fetcher = fetch): Promise<void> {
	return requestVoid(`/api/v1/budgets/${encodeURIComponent(id)}`, fetcher, { method: 'DELETE' });
}

/** List workspaces the caller belongs to. */
export function listWorkspaces(fetcher: Fetcher = fetch): Promise<Workspace[]> {
	return requestJSON<{ workspaces?: Workspace[] } | Workspace[]>(
		'/api/v1/workspaces',
		fetcher
	).then((body) => (Array.isArray(body) ? body : (body.workspaces ?? [])));
}

/** List members of a workspace (owner only). */
export function listWorkspaceMembers(
	id: string,
	fetcher: Fetcher = fetch
): Promise<WorkspaceMember[]> {
	return requestJSON<{ members?: WorkspaceMember[] } | WorkspaceMember[]>(
		`/api/v1/workspaces/${encodeURIComponent(id)}/members`,
		fetcher
	).then((body) => (Array.isArray(body) ? body : (body.members ?? [])));
}

/** Create an invite token for a workspace (owner only). */
export function createWorkspaceInvite(
	id: string,
	fetcher: Fetcher = fetch
): Promise<WorkspaceInvite> {
	return requestJSON<WorkspaceInvite>(
		`/api/v1/workspaces/${encodeURIComponent(id)}/invites`,
		fetcher,
		{
			method: 'POST'
		}
	);
}

/** Redeem an invite token, joining the workspace. */
export function redeemWorkspaceInvite(
	token: string,
	fetcher: Fetcher = fetch
): Promise<{ workspace_id: string; name: string }> {
	return requestJSON(`/api/v1/invites/${encodeURIComponent(token)}/redeem`, fetcher, {
		method: 'POST'
	});
}

/** Remove a member from a workspace (owner) or leave (self). */
export function removeWorkspaceMember(
	workspaceId: string,
	userId: string,
	fetcher: Fetcher = fetch
): Promise<void> {
	return requestVoid(
		`/api/v1/workspaces/${encodeURIComponent(workspaceId)}/members/${encodeURIComponent(userId)}`,
		fetcher,
		{
			method: 'DELETE'
		}
	);
}

/** Rename a workspace (owner only). */
export function renameWorkspace(id: string, name: string, fetcher: Fetcher = fetch): Promise<void> {
	return requestVoid(`/api/v1/workspaces/${encodeURIComponent(id)}`, fetcher, {
		method: 'PATCH',
		body: JSON.stringify({ name })
	});
}

/** Fetch the authenticated caller's identity and admin status. */
export function getMe(fetcher: Fetcher = fetch): Promise<CurrentUser> {
	return requestJSON<CurrentUser>('/api/v1/me', fetcher);
}

/** Create a new workspace owned by the current user. */
export function createWorkspace(name: string, fetcher: Fetcher = fetch): Promise<Workspace> {
	return requestJSON<Workspace>('/api/v1/workspaces', fetcher, {
		method: 'POST',
		body: JSON.stringify({ name })
	});
}

/** Delete a workspace (owner only; must retain at least one workspace). */
export function deleteWorkspace(id: string, fetcher: Fetcher = fetch): Promise<void> {
	return requestVoid(`/api/v1/workspaces/${encodeURIComponent(id)}`, fetcher, {
		method: 'DELETE'
	});
}

/** List all workspaces and users (admin only). */
export function listAdminWorkspaces(fetcher: Fetcher = fetch): Promise<AdminWorkspacesResponse> {
	return requestJSON<AdminWorkspacesResponse>('/api/v1/admin/workspaces', fetcher);
}

/** Add a user to a workspace by Tailscale login email (admin only). */
export function adminAddWorkspaceMember(
	workspaceId: string,
	login: string,
	role: 'member' | 'owner' = 'member',
	fetcher: Fetcher = fetch
): Promise<{ members: WorkspaceMember[] }> {
	return requestJSON(
		`/api/v1/admin/workspaces/${encodeURIComponent(workspaceId)}/members`,
		fetcher,
		{
			method: 'POST',
			body: JSON.stringify({ login, role })
		}
	);
}

/** Remove a non-owner member from a workspace (admin only). */
export function adminRemoveWorkspaceMember(
	workspaceId: string,
	userId: string,
	fetcher: Fetcher = fetch
): Promise<void> {
	return requestVoid(
		`/api/v1/admin/workspaces/${encodeURIComponent(workspaceId)}/members/${encodeURIComponent(userId)}`,
		fetcher,
		{ method: 'DELETE' }
	);
}

/** List Telegram-to-Tailscale user mappings (admin only). */
export function listTelegramLinks(fetcher: Fetcher = fetch): Promise<TelegramLink[]> {
	return requestJSON<{ links?: TelegramLink[] } | TelegramLink[]>(
		'/api/v1/admin/telegram-links',
		fetcher
	).then((body) => unwrapList<TelegramLink>(body, 'links'));
}

/** Create or update a Telegram user mapping (admin only). */
export function upsertTelegramLink(
	input: TelegramLinkInput,
	fetcher: Fetcher = fetch
): Promise<TelegramLink> {
	return requestJSON<TelegramLink>('/api/v1/admin/telegram-links', fetcher, {
		method: 'PUT',
		body: JSON.stringify(input)
	});
}

/** Remove a Telegram user mapping (admin only). */
export function deleteTelegramLink(
	telegramUserId: number,
	fetcher: Fetcher = fetch
): Promise<void> {
	return requestVoid(
		`/api/v1/admin/telegram-links/${encodeURIComponent(String(telegramUserId))}`,
		fetcher,
		{ method: 'DELETE' }
	);
}

/** Upload a receipt image. Returns OCR text (Tesseract) and status. */
export async function uploadReceipt(
	file: File,
	fetcher: Fetcher = fetch
): Promise<ReceiptUploadResponse> {
	const formData = new FormData();
	formData.append('file', file);

	const response = await fetcher('/api/v1/receipts', {
		method: 'POST',
		headers: {
			Accept: 'application/json',
			...(getActiveWorkspaceId() ? { 'X-Workspace-Id': getActiveWorkspaceId()! } : {})
		},
		body: formData
	});

	if (!response.ok) {
		throw new ApiError(response.status, await errorMessage(response));
	}
	return (await response.json()) as ReceiptUploadResponse;
}

/** Send receipt to AI for structured parsing (explicit user consent). */
export function processReceiptAI(
	receiptId: string,
	fetcher: Fetcher = fetch
): Promise<ReceiptProcessAIResponse> {
	return requestJSON<ReceiptProcessAIResponse>(
		`/api/v1/receipts/${encodeURIComponent(receiptId)}/process-ai`,
		fetcher,
		{ method: 'POST' }
	);
}

/** Fetch a receipt by ID. */
export function getReceipt(id: string, fetcher: Fetcher = fetch): Promise<Receipt> {
	return requestJSON<Receipt>(`/api/v1/receipts/${encodeURIComponent(id)}`, fetcher);
}

/** Link a receipt to a transaction (or unlink). */
export function updateReceiptTransaction(
	receiptId: string,
	transactionId: string | null,
	fetcher: Fetcher = fetch
): Promise<{ receipt_id: string; transaction_id: string | null }> {
	return requestJSON(`/api/v1/receipts/${encodeURIComponent(receiptId)}`, fetcher, {
		method: 'PATCH',
		body: JSON.stringify({ transaction_id: transactionId })
	});
}

/** Fetch the receipt linked to a transaction. */
export function getTransactionReceipt(
	transactionId: string,
	fetcher: Fetcher = fetch
): Promise<Receipt> {
	return requestJSON<Receipt>(
		`/api/v1/transactions/${encodeURIComponent(transactionId)}/receipt`,
		fetcher
	);
}

/** List API tokens for the active workspace. */
export function listTokens(fetcher: Fetcher = fetch): Promise<ApiToken[]> {
	return requestJSON<{ tokens?: ApiToken[] } | ApiToken[]>('/api/v1/tokens', fetcher).then((body) =>
		unwrapList<ApiToken>(body, 'tokens')
	);
}

/** Create a new API token (plaintext is returned once). */
export function createToken(
	input: ApiTokenInput,
	fetcher: Fetcher = fetch
): Promise<ApiTokenCreated> {
	return requestJSON<ApiTokenCreated>('/api/v1/tokens', fetcher, {
		method: 'POST',
		body: JSON.stringify(input)
	});
}

/** Revoke an API token immediately. */
export function revokeToken(id: string, fetcher: Fetcher = fetch): Promise<void> {
	return requestVoid(`/api/v1/tokens/${encodeURIComponent(id)}`, fetcher, { method: 'DELETE' });
}

/** Fetch the effective AI provider configuration for the active workspace. */
export function getAISettings(fetcher: Fetcher = fetch): Promise<WorkspaceAISettings> {
	return requestJSON<WorkspaceAISettings>('/api/v1/settings/ai', fetcher);
}

/** Save workspace-specific OpenAI-compatible AI settings (owner or admin only). */
export function updateAISettings(
	input: UpdateWorkspaceAISettingsInput,
	fetcher: Fetcher = fetch
): Promise<WorkspaceAISettings> {
	return requestJSON<WorkspaceAISettings>('/api/v1/settings/ai', fetcher, {
		method: 'PUT',
		body: JSON.stringify(input)
	});
}

/** Remove workspace-specific AI overrides and revert to server-env fallback. */
export function resetAISettings(fetcher: Fetcher = fetch): Promise<WorkspaceAISettings> {
	return requestJSON<WorkspaceAISettings>('/api/v1/settings/ai', fetcher, { method: 'DELETE' });
}

/** Probe an AI endpoint without saving settings (owner or admin only). */
export function testAIConnection(
	input: TestAIConnectionInput = {},
	fetcher: Fetcher = fetch
): Promise<TestAIConnectionResult> {
	return requestJSON<TestAIConnectionResult>('/api/v1/settings/ai/test', fetcher, {
		method: 'POST',
		body: JSON.stringify(input)
	});
}
