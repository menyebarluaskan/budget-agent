/** Shapes returned by the API. Amounts are integer minor units. */

export interface Account {
	id: string;
	workspace_id: string;
	name: string;
	type: 'wallet' | 'savings' | 'credit';
	currency: string;
	opening_balance_minor: number;
	credit_limit_minor?: number | null;
	archived: boolean;
	created_at: string;
	updated_at: string;
	balance_minor: number;
}

export interface Tag {
	id: string;
	workspace_id: string;
	name: string;
	color: string;
	created_at: string;
}

export interface TagInput {
	name: string;
	color?: string;
}

export type TagUpdate = Partial<TagInput>;

export type TransactionSource = 'manual' | 'whatsapp' | 'telegram' | 'mcp' | 'receipt' | 'import';

export interface Transaction {
	id: string;
	workspace_id: string;
	account_id: string;
	amount_minor: number;
	occurred_at: string;
	description: string;
	notes: string;
	source: string;
	tag_ids: string[];
	transfer_id?: string | null;
	created_at: string;
	updated_at: string;
}

export type TransactionSort = 'occurred_at' | '-occurred_at' | 'amount_minor' | '-amount_minor';

export interface TransactionFilters {
	accountId?: string;
	tagIds?: string[];
	from?: string;
	to?: string;
	minAmountMinor?: number;
	maxAmountMinor?: number;
	q?: string;
	source?: string;
	includeTransfers?: boolean;
	sort?: TransactionSort;
	limit?: number;
	cursor?: string;
}

export interface TransactionPage {
	transactions: Transaction[];
	next_cursor?: string;
}

export interface TransactionInput {
	account_id: string;
	amount_minor: number;
	occurred_at: string;
	description: string;
	notes: string;
	source?: TransactionSource;
	tag_ids: string[];
}

export interface TransactionUpdate {
	account_id?: string;
	amount_minor?: number;
	occurred_at?: string;
	description?: string;
	notes?: string;
	tag_ids?: string[];
}

export type AccountType = 'wallet' | 'savings' | 'credit';

export interface AccountInput {
	name: string;
	type: AccountType;
	currency: string;
	opening_balance_minor: number;
	credit_limit_minor?: number | null;
}

export interface AccountUpdate {
	name?: string;
	archived?: boolean;
	opening_balance_minor?: number;
	credit_limit_minor?: number | null;
}

export interface TransferInput {
	from_account_id: string;
	to_account_id: string;
	amount_minor: number;
	occurred_at: string;
	description: string;
	notes: string;
}

export interface Transfer {
	transfer_id: string;
	from: Transaction;
	to: Transaction;
}

export type BudgetPeriod = 'weekly' | 'monthly';

export interface Budget {
	id: string;
	workspace_id: string;
	name: string;
	amount_minor: number;
	period: BudgetPeriod;
	start_date: string;
	end_date?: string | null;
	rollover: boolean;
	account_id?: string | null;
	tag_ids: string[];
	created_at: string;
	updated_at: string;
}

export interface BudgetInput {
	name: string;
	amount_minor: number;
	period: BudgetPeriod;
	start_date: string;
	end_date?: string | null;
	rollover: boolean;
	account_id?: string | null;
	tag_ids: string[];
}

export type BudgetUpdate = Partial<BudgetInput>;

export interface BudgetProgress {
	id: string;
	name: string;
	period: 'weekly' | 'monthly';
	amount_minor: number;
	spent_minor: number;
	remaining_minor: number;
	rollover: boolean;
	period_start: string;
	period_end: string;
}

export interface Dashboard {
	from: string;
	to: string;
	currency: string;
	total_balance_minor: number;
	account_count: number;
	income_minor: number;
	expense_minor: number;
	net_minor: number;
	budgets: BudgetProgress[];
	recent_transactions: Transaction[];
}

export interface BudgetSummary {
	tag_id: string;
	tag_name: string;
	color: string;
	spent_minor: number;
}

export interface DateRange {
	from: string;
	to: string;
}

export interface TagSpending {
	tag_id: string;
	name: string;
	color: string;
	spent_minor: number;
}

export interface MonthPoint {
	month: string;
	income_minor: number;
	expense_minor: number;
	net_minor: number;
}

export interface SpendingAnalytics {
	from: string;
	to: string;
	currency: string;
	total_spent_minor: number;
	untagged_minor: number;
	tags: TagSpending[];
	trend: MonthPoint[];
}

export interface BudgetPeriodSpending {
	start: string;
	end: string;
	spent_minor: number;
	amount_minor: number;
	remaining_minor: number;
}

export interface BudgetTrend {
	budget_id: string;
	name: string;
	period: BudgetPeriod;
	currency: string;
	amount_minor: number;
	periods: BudgetPeriodSpending[];
}

export interface Workspace {
	id: string;
	name: string;
	role: 'owner' | 'member';
	created_at: string;
}

export interface WorkspaceMember {
	user_id: string;
	login: string;
	display_name: string;
	role: 'owner' | 'member';
	created_at: string;
}

export interface WorkspaceInvite {
	token: string;
	expires_at: string;
}

export interface Receipt {
	id: string;
	mime_type: string;
	byte_size: number;
	sha256: string;
	ocr_status: 'pending' | 'pending_ai' | 'done' | 'failed';
	ocr_text: string;
	ocr_json: string | null;
	created_at: string;
}

export interface ReceiptUploadResponse {
	receipt_id: string;
	ocr_status: 'pending' | 'pending_ai' | 'done' | 'failed';
	ocr_text: string;
	ocr_json: string;
}

export interface ReceiptProcessAIResponse {
	receipt_id: string;
	ocr_status: 'done' | 'failed';
	ocr_json: string;
}

export type TokenScope = 'read' | 'write' | 'mcp';

export interface ApiToken {
	id: string;
	workspace_id: string;
	name: string;
	scopes: TokenScope[];
	last_used_at?: string | null;
	created_at: string;
	revoked_at?: string | null;
}

export interface ApiTokenInput {
	name: string;
	scopes: TokenScope[];
}

export interface ApiTokenCreated {
	token: ApiToken;
	plaintext: string;
}

export interface CurrentUser {
	user_id: string;
	login: string;
	workspace_id: string;
	is_admin: boolean;
}

export interface AdminWorkspace {
	id: string;
	name: string;
	owner_user_id: string;
	owner_login: string;
	member_count: number;
	created_at: string;
}

export interface AdminUser {
	id: string;
	login: string;
	display_name: string;
	created_at: string;
}

export interface AdminWorkspacesResponse {
	workspaces: AdminWorkspace[];
	users: AdminUser[];
}

export interface TelegramLink {
	telegram_user_id: number;
	user_id: string;
	tailscale_login: string;
	active_workspace_id: string;
	active_workspace_name: string;
	label: string;
	created_at: string;
	updated_at: string;
	workspaces: Workspace[];
}

export interface TelegramLinkInput {
	telegram_user_id: number;
	tailscale_login: string;
	active_workspace_id?: string;
	label?: string;
}

export type AISettingsSource = 'workspace' | 'server' | 'none';

export interface WorkspaceAISettings {
	workspace_id: string;
	source: AISettingsSource;
	enabled: boolean;
	base_url: string;
	has_api_key: boolean;
	model: string;
	vision_model: string;
	timeout_seconds: number;
	server_fallback: boolean;
	updated_at?: string;
}

export interface UpdateWorkspaceAISettingsInput {
	enabled: boolean;
	base_url: string;
	api_key?: string;
	clear_api_key?: boolean;
	model: string;
	vision_model?: string;
	timeout_seconds?: number;
}

export interface TestAIConnectionInput {
	base_url?: string;
	api_key?: string;
	clear_api_key?: boolean;
	model?: string;
	timeout_seconds?: number;
}

export interface TestAIConnectionResult {
	ok: boolean;
	latency_ms: number;
	model: string;
	message: string;
}
