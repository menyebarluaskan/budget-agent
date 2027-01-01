// Package httpapi wires the HTTP surface.
package httpapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"budget-agent/internal/accounts"
	"budget-agent/internal/ai"
	"budget-agent/internal/analytics"
	"budget-agent/internal/audit"
	"budget-agent/internal/budgets"
	"budget-agent/internal/dashboard"
	"budget-agent/internal/mcp"
	"budget-agent/internal/ocr"
	"budget-agent/internal/tags"
	"budget-agent/internal/tokens"
	"budget-agent/internal/transactions"
	"budget-agent/internal/web"
	"budget-agent/internal/workspaces"
)

const readinessTimeout = 2 * time.Second

// AuthResult represents the result of authentication.
type AuthResult struct {
	WorkspaceID     string
	IsAuthenticated bool
}

// AuthMiddleware authenticates requests using tailnet identity or bearer tokens.
// It resolves the authenticated identity to a workspace_id stored in the request
// context. Health/readiness/webhook routes are exempt.
func AuthMiddleware(db *sql.DB, next http.Handler, authMode string, tokenPepper string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Exempt routes that must work without identity.
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" ||
			strings.HasPrefix(r.URL.Path, "/webhooks/") {
			next.ServeHTTP(w, r)
			return
		}

		// Dev mode: synthetic default workspace, no identity required.
		if authMode == "dev" || authMode == "" {
			if db != nil {
				_ = accounts.EnsureDefaultWorkspace(r.Context(), db)
			}
			ws := "default"
			// Honor an explicitly selected workspace in dev mode only if the
			// default user is a member of it.
			if db != nil {
				if hid := r.Header.Get("X-Workspace-Id"); hid != "" && hid != "default" {
					ok, _ := workspaces.NewService(db).HasMembership(r.Context(), "default", hid)
					if ok {
						ws = hid
					}
				}
			}
			r = r.WithContext(context.WithValue(r.Context(), "user_id", "default"))
			r = r.WithContext(context.WithValue(r.Context(), "workspace_id", ws))
			r = r.WithContext(context.WithValue(r.Context(), "tailscale_login", "dev"))
			next.ServeHTTP(w, r)
			return
		}

		// Bearer token: validate HMAC-SHA256 hash against api_tokens.
		authHeader := r.Header.Get("Authorization")
		if strings.HasPrefix(authHeader, "Bearer ") {
			tokenString := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
			if db == nil || tokenString == "" {
				if db != nil {
					_ = audit.Log(r.Context(), db, audit.Entry{WorkspaceID: "unknown", Actor: "bearer", Action: "auth.failed", EntityType: "auth", EntityID: r.URL.Path})
				}
				writeError(w, http.StatusUnauthorized, "invalid or revoked bearer token")
				return
			}
			tok, err := tokens.NewService(db, tokenPepper).Authenticate(r.Context(), tokenString)
			if err != nil {
				_ = audit.Log(r.Context(), db, audit.Entry{WorkspaceID: "unknown", Actor: "bearer", Action: "auth.failed", EntityType: "auth", EntityID: r.URL.Path})
				writeError(w, http.StatusUnauthorized, "invalid or revoked bearer token")
				return
			}
			if hid := r.Header.Get("X-Workspace-Id"); hid != "" && hid != tok.WorkspaceID {
				writeError(w, http.StatusForbidden, "token is not valid for the requested workspace")
				return
			}
			requiredScope := "write"
			if r.URL.Path == "/mcp" || strings.HasPrefix(r.URL.Path, "/mcp/") {
				requiredScope = "mcp"
			} else if r.Method == http.MethodGet || r.Method == http.MethodHead {
				requiredScope = "read"
			}
			if !tok.HasScope(requiredScope) {
				writeError(w, http.StatusForbidden, "insufficient token scope")
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), "user_id", "token:"+tok.ID))
			r = r.WithContext(context.WithValue(r.Context(), "workspace_id", tok.WorkspaceID))
			next.ServeHTTP(w, r)
			return
		}

		// Tailnet identity: trust the header only because we bind to loopback.
		login := r.Header.Get("Tailscale-User-Login")
		if login == "" {
			_ = audit.Log(r.Context(), db, audit.Entry{WorkspaceID: "unknown", Actor: "anonymous", Action: "auth.failed", EntityType: "auth", EntityID: r.URL.Path})
			writeError(w, http.StatusUnauthorized, "missing tailnet identity")
			return
		}
		if db == nil {
			writeError(w, http.StatusUnauthorized, "identity resolution unavailable")
			return
		}
		userID, personalWS, err := accounts.EnsurePersonalWorkspaceUser(r.Context(), db, login)
		if err != nil || personalWS == "" {
			writeError(w, http.StatusInternalServerError, "identity resolution failed")
			return
		}
		ws := personalWS
		if hid := r.Header.Get("X-Workspace-Id"); hid != "" && hid != personalWS {
			ok, merr := workspaces.NewService(db).HasMembership(r.Context(), userID, hid)
			if merr != nil {
				writeError(w, http.StatusInternalServerError, "identity resolution failed")
				return
			}
			if !ok {
				writeError(w, http.StatusForbidden, "not a member of the requested workspace")
				return
			}
			ws = hid
		}
		r = r.WithContext(context.WithValue(r.Context(), "user_id", userID))
		r = r.WithContext(context.WithValue(r.Context(), "workspace_id", ws))
		r = r.WithContext(context.WithValue(r.Context(), "tailscale_login", login))
		next.ServeHTTP(w, r)
	})
}

// rateLimitTracker tracks request timestamps per workspace for rate limiting.
type rateLimitTracker struct {
	tokens map[string]time.Time
}

// checkAndRecord checks and records a request for rate limiting.
// Returns true if the request is allowed, false if rate limit exceeded.
func (t *rateLimitTracker) checkAndRecord(ws string) bool {
	now := time.Now()
	if _, exists := t.tokens[ws]; !exists {
		t.tokens[ws] = now
		return true
	}
	// Reset timer if more than a minute has passed
	if now.Sub(t.tokens[ws]) > time.Minute {
		t.tokens[ws] = now
		return true
	}
	// Allow up to 100 requests per minute per workspace
	if len(t.tokens) >= 100 {
		return false
	}
	t.tokens[ws] = now
	return true
}

// rateLimitMiddleware provides basic rate limiting per workspace.
func rateLimitMiddleware(next http.Handler, tokens *rateLimitTracker) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws := r.Context().Value("workspace_id").(string)
		if !tokens.checkAndRecord(ws) {
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type Options struct {
	Logger               *slog.Logger
	Ready                func(context.Context) error
	DB                   *sql.DB
	AuthMode             string
	TokenPepper          string
	DefaultCurrency      string
	ReceiptsDir          string
	AIEnabled            bool
	AIProvider           any
	AIFallbackConfig     *ai.OpenAIConfig
	AISettings           *ai.SettingsService
	AdminTailscaleLogins []string
}

type statusResponse struct {
	Status string `json:"status"`
}

func New(opts Options) http.Handler {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	ready := opts.Ready
	if ready == nil {
		ready = func(context.Context) error { return nil }
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, statusResponse{Status: "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readinessTimeout)
		defer cancel()
		if err := ready(ctx); err != nil {
			logger.Debug("readiness check failed", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, statusResponse{Status: "not ready"})
			return
		}
		writeJSON(w, http.StatusOK, statusResponse{Status: "ready"})
	})
	if opts.DB != nil {
		asvc := accounts.NewService(opts.DB)
		registerAccountRoutes(mux, asvc)
		wsvc := workspaces.NewService(opts.DB)
		registerWorkspaceRoutes(mux, wsvc)
		registerAdminRoutes(mux, wsvc, opts)
		registerMeRoute(mux, opts)
		registerTokenRoutes(mux, tokens.NewService(opts.DB, opts.TokenPepper), opts.DB)
		tsvc := tags.NewService(opts.DB)
		registerTagRoutes(mux, tsvc)
		txsvc := transactions.NewService(opts.DB)
		registerTransactionRoutes(mux, txsvc)
		bsvc := budgets.NewService(opts.DB)
		registerBudgetRoutes(mux, bsvc)
		registerAnalyticsRoutes(mux, analytics.NewService(opts.DB, opts.DefaultCurrency))
		registerDashboardRoutes(mux, dashboard.NewService(opts.DB, opts.DefaultCurrency))
		mux.Handle("/mcp", mcp.NewHandler(mcp.Deps{DB: opts.DB, DefaultCurrency: opts.DefaultCurrency}))
		aiSvc := opts.AISettings
		if aiSvc == nil {
			var fallbackProv ai.Provider
			if opts.AIEnabled {
				if p, ok := opts.AIProvider.(ai.Provider); ok && p != nil {
					fallbackProv = p
				}
			}
			aiSvc = ai.NewSettingsService(opts.DB, opts.TokenPepper, opts.AIFallbackConfig, fallbackProv)
		}
		registerAISettingsRoutes(mux, aiSvc, wsvc, opts)
		registerAIRoutes(mux, aiSvc, opts)
		registerReceiptRoutes(mux, aiSvc, opts)
	}
	authed := AuthMiddleware(opts.DB, mux, opts.AuthMode, opts.TokenPepper)
	// Serve embedded web UI with SPA fallback for client-side routes, without
	// registering a catch-all pattern that conflicts with /mcp and /api routes.
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/" || (!strings.HasPrefix(p, "/api/") && p != "/mcp" && !strings.HasPrefix(p, "/mcp/") &&
			p != "/healthz" && p != "/readyz" && !strings.HasPrefix(p, "/webhooks/")) {
			serveStatic(w, r)
			return
		}
		authed.ServeHTTP(w, r)
	})
	return withMiddleware(logger, wrapped)
}

func tailscaleLogin(r *http.Request) string {
	if v := r.Context().Value("tailscale_login"); v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func isAdmin(r *http.Request, opts Options) bool {
	if strings.HasPrefix(userID(r), "token:") {
		return false
	}
	if opts.AuthMode == "dev" || opts.AuthMode == "" {
		return true
	}
	login := strings.TrimSpace(tailscaleLogin(r))
	if login == "" {
		return false
	}
	for _, allowed := range opts.AdminTailscaleLogins {
		if strings.EqualFold(strings.TrimSpace(allowed), login) {
			return true
		}
	}
	return false
}

func registerMeRoute(mux *http.ServeMux, opts Options) {
	mux.HandleFunc("GET /api/v1/me", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"user_id":      userID(r),
			"login":        tailscaleLogin(r),
			"workspace_id": workspaceID(r),
			"is_admin":     isAdmin(r, opts),
		})
	})
}

func registerAdminRoutes(mux *http.ServeMux, svc *workspaces.Service, opts Options) {
	requireAdmin := func(w http.ResponseWriter, r *http.Request) bool {
		if !isAdmin(r, opts) {
			writeError(w, http.StatusForbidden, "admin access required")
			return false
		}
		return true
	}

	mux.HandleFunc("GET /api/v1/admin/workspaces", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r) {
			return
		}
		wsList, err := svc.ListAllWorkspaces(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		users, err := svc.ListAllUsers(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"workspaces": wsList, "users": users})
	})

	mux.HandleFunc("POST /api/v1/admin/workspaces/{id}/members", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r) {
			return
		}
		wsID := r.PathValue("id")
		var body struct {
			Login string `json:"login"`
			Role  string `json:"role"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		login := strings.TrimSpace(body.Login)
		if login == "" {
			writeError(w, http.StatusBadRequest, "login is required")
			return
		}
		uid, _, err := accounts.EnsurePersonalWorkspaceUser(r.Context(), opts.DB, login)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := svc.AddMember(r.Context(), wsID, uid, body.Role); err != nil {
			if errors.Is(err, workspaces.ErrNotFound) || errors.Is(err, workspaces.ErrForbidden) {
				writeWorkspaceError(w, err)
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = audit.Log(r.Context(), opts.DB, audit.Entry{
			WorkspaceID: wsID,
			Actor:       userID(r),
			Action:      "admin.workspace_member_added",
			EntityType:  "workspace_member",
			EntityID:    uid,
		})
		members, err := svc.ListMembers(r.Context(), wsID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"members": members})
	})

	mux.HandleFunc("DELETE /api/v1/admin/workspaces/{id}/members/{user_id}", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r) {
			return
		}
		wsID := r.PathValue("id")
		target := r.PathValue("user_id")
		if err := svc.AdminRemoveMember(r.Context(), wsID, target); err != nil {
			writeWorkspaceError(w, err)
			return
		}
		_ = audit.Log(r.Context(), opts.DB, audit.Entry{
			WorkspaceID: wsID,
			Actor:       userID(r),
			Action:      "admin.workspace_member_removed",
			EntityType:  "workspace_member",
			EntityID:    target,
		})
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /api/v1/admin/telegram-links", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r) {
			return
		}
		links, err := svc.ListTelegramLinks(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"links": links})
	})

	mux.HandleFunc("PUT /api/v1/admin/telegram-links", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r) {
			return
		}
		var body struct {
			TelegramUserID    int64  `json:"telegram_user_id"`
			TailscaleLogin    string `json:"tailscale_login"`
			ActiveWorkspaceID string `json:"active_workspace_id"`
			Label             string `json:"label"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		login := strings.TrimSpace(body.TailscaleLogin)
		if body.TelegramUserID == 0 || login == "" {
			writeError(w, http.StatusBadRequest, "telegram_user_id and tailscale_login are required")
			return
		}
		uid, _, err := accounts.EnsurePersonalWorkspaceUser(r.Context(), opts.DB, login)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		link, err := svc.UpsertTelegramLink(r.Context(), body.TelegramUserID, uid, body.ActiveWorkspaceID, body.Label)
		if err != nil {
			if errors.Is(err, workspaces.ErrForbidden) {
				writeError(w, http.StatusForbidden, "user is not a member of the requested workspace")
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = audit.Log(r.Context(), opts.DB, audit.Entry{
			WorkspaceID: link.ActiveWorkspaceID,
			Actor:       userID(r),
			Action:      "admin.telegram_link_upserted",
			EntityType:  "telegram_link",
			EntityID:    strconv.FormatInt(link.TelegramUserID, 10),
		})
		writeJSON(w, http.StatusOK, link)
	})

	mux.HandleFunc("DELETE /api/v1/admin/telegram-links/{telegram_user_id}", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r) {
			return
		}
		tgID, err := strconv.ParseInt(r.PathValue("telegram_user_id"), 10, 64)
		if err != nil || tgID == 0 {
			writeError(w, http.StatusBadRequest, "invalid telegram_user_id")
			return
		}
		if err := svc.DeleteTelegramLink(r.Context(), tgID); err != nil {
			if errors.Is(err, workspaces.ErrNotFound) {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = audit.Log(r.Context(), opts.DB, audit.Entry{
			WorkspaceID: workspaceID(r),
			Actor:       userID(r),
			Action:      "admin.telegram_link_deleted",
			EntityType:  "telegram_link",
			EntityID:    strconv.FormatInt(tgID, 10),
		})
		w.WriteHeader(http.StatusNoContent)
	})
}

func registerTokenRoutes(mux *http.ServeMux, svc *tokens.Service, db *sql.DB) {
	mux.HandleFunc("GET /api/v1/tokens", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		list, err := svc.List(r.Context(), ws)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tokens": list})
	})
	mux.HandleFunc("POST /api/v1/tokens", func(w http.ResponseWriter, r *http.Request) {
		uid := userID(r)
		if strings.HasPrefix(uid, "token:") {
			writeError(w, http.StatusForbidden, "bearer tokens cannot manage API tokens")
			return
		}
		var body struct {
			Name   string   `json:"name"`
			Scopes []string `json:"scopes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		ws := workspaceID(r)
		res, err := svc.Create(r.Context(), ws, body.Name, body.Scopes)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = audit.Log(r.Context(), db, audit.Entry{
			WorkspaceID: ws,
			Actor:       uid,
			Action:      "token.created",
			EntityType:  "api_token",
			EntityID:    res.Token.ID,
		})
		writeJSON(w, http.StatusCreated, res)
	})
	mux.HandleFunc("DELETE /api/v1/tokens/{id}", func(w http.ResponseWriter, r *http.Request) {
		uid := userID(r)
		if strings.HasPrefix(uid, "token:") {
			writeError(w, http.StatusForbidden, "bearer tokens cannot manage API tokens")
			return
		}
		ws := workspaceID(r)
		id := r.PathValue("id")
		if err := svc.Revoke(r.Context(), ws, id); err != nil {
			if errors.Is(err, tokens.ErrNotFound) {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = audit.Log(r.Context(), db, audit.Entry{
			WorkspaceID: ws,
			Actor:       uid,
			Action:      "token.revoked",
			EntityType:  "api_token",
			EntityID:    id,
		})
		w.WriteHeader(http.StatusNoContent)
	})
}

func registerAccountRoutes(mux *http.ServeMux, svc *accounts.Service) {
	mux.HandleFunc("GET /api/v1/accounts", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		list, err := svc.List(r.Context(), ws)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"accounts": list})
	})
	mux.HandleFunc("POST /api/v1/accounts", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name                string `json:"name"`
			Type                string `json:"type"`
			Currency            string `json:"currency"`
			OpeningBalanceMinor int64  `json:"opening_balance_minor"`
			CreditLimitMinor    *int64 `json:"credit_limit_minor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		ws := workspaceID(r)
		if body.Currency == "" {
			body.Currency = "IDR"
		}
		a, err := svc.Create(r.Context(), accounts.CreateInput{
			WorkspaceID:         ws,
			Name:                body.Name,
			Type:                body.Type,
			Currency:            body.Currency,
			OpeningBalanceMinor: body.OpeningBalanceMinor,
			CreditLimitMinor:    body.CreditLimitMinor,
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, a)
	})
	mux.HandleFunc("GET /api/v1/accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		a, err := svc.Get(r.Context(), ws, r.PathValue("id"))
		if err != nil {
			if err == accounts.ErrNotFound {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, a)
	})
	mux.HandleFunc("PATCH /api/v1/accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		var body struct {
			Name                *string         `json:"name"`
			Archived            *bool           `json:"archived"`
			OpeningBalanceMinor *int64          `json:"opening_balance_minor"`
			CreditLimitMinor    json.RawMessage `json:"credit_limit_minor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		in := accounts.UpdateInput{
			Name:                body.Name,
			Archived:            body.Archived,
			OpeningBalanceMinor: body.OpeningBalanceMinor,
		}
		if len(body.CreditLimitMinor) > 0 {
			raw := strings.TrimSpace(string(body.CreditLimitMinor))
			if raw == "null" {
				in.ClearCreditLimitMinor = true
			} else {
				var v int64
				if err := json.Unmarshal(body.CreditLimitMinor, &v); err != nil {
					writeError(w, http.StatusBadRequest, "invalid credit_limit_minor")
					return
				}
				if v == 0 {
					in.ClearCreditLimitMinor = true
				} else {
					in.CreditLimitMinor = &v
				}
			}
		}
		a, err := svc.Update(r.Context(), ws, r.PathValue("id"), in)
		if err != nil {
			if err == accounts.ErrNotFound {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, a)
	})
	mux.HandleFunc("DELETE /api/v1/accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		if err := svc.Delete(r.Context(), ws, r.PathValue("id")); err != nil {
			if err == accounts.ErrNotFound {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func registerWorkspaceRoutes(mux *http.ServeMux, svc *workspaces.Service) {
	mux.HandleFunc("GET /api/v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		uid := userID(r)
		list, err := svc.ListByUser(r.Context(), uid)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"workspaces": list})
	})

	mux.HandleFunc("POST /api/v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		uid := userID(r)
		if uid == "" || strings.HasPrefix(uid, "token:") {
			writeError(w, http.StatusForbidden, "bearer tokens cannot create workspaces")
			return
		}
		var body struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		ws, err := svc.CreateWorkspace(r.Context(), uid, body.Name)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, ws)
	})

	mux.HandleFunc("DELETE /api/v1/workspaces/{id}", func(w http.ResponseWriter, r *http.Request) {
		uid := userID(r)
		if uid == "" || strings.HasPrefix(uid, "token:") {
			writeError(w, http.StatusForbidden, "bearer tokens cannot delete workspaces")
			return
		}
		wsID := r.PathValue("id")
		if err := svc.DeleteWorkspace(r.Context(), wsID, uid); err != nil {
			if errors.Is(err, workspaces.ErrForbidden) || errors.Is(err, workspaces.ErrNotFound) {
				writeWorkspaceError(w, err)
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /api/v1/workspaces/{id}/members", func(w http.ResponseWriter, r *http.Request) {
		ws := r.PathValue("id")
		uid := userID(r)
		ok, err := svc.HasMembership(r.Context(), uid, ws)
		if err != nil {
			writeWorkspaceError(w, err)
			return
		}
		if !ok {
			writeError(w, http.StatusForbidden, "forbidden")
			return
		}
		members, err := svc.ListMembers(r.Context(), ws)
		if err != nil {
			writeWorkspaceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"members": members})
	})

	mux.HandleFunc("POST /api/v1/workspaces/{id}/invites", func(w http.ResponseWriter, r *http.Request) {
		ws := r.PathValue("id")
		uid := userID(r)
		if uid == "" {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		inv, err := svc.CreateInvite(r.Context(), ws, uid, 7*24*time.Hour)
		if err != nil {
			writeWorkspaceError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, inv)
	})

	mux.HandleFunc("POST /api/v1/invites/{token}/redeem", func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("token")
		uid := userID(r)
		if uid == "" {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		ws, err := svc.RedeemInvite(r.Context(), token, uid)
		if err != nil {
			writeWorkspaceError(w, err)
			return
		}
		name, _ := svc.WorkspaceName(r.Context(), ws)
		writeJSON(w, http.StatusOK, map[string]any{"workspace_id": ws, "name": name})
	})

	mux.HandleFunc("DELETE /api/v1/workspaces/{id}/members/{user_id}", func(w http.ResponseWriter, r *http.Request) {
		ws := r.PathValue("id")
		target := r.PathValue("user_id")
		uid := userID(r)
		if uid == "" {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if err := svc.RemoveMember(r.Context(), ws, uid, target); err != nil {
			writeWorkspaceError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("PATCH /api/v1/workspaces/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := r.PathValue("id")
		uid := userID(r)
		var body struct {
			Name *string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		if body.Name != nil {
			if err := svc.RenameWorkspace(r.Context(), ws, uid, *body.Name); err != nil {
				writeWorkspaceError(w, err)
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": ws})
	})
}

func writeWorkspaceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, workspaces.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, workspaces.ErrForbidden):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, workspaces.ErrInvalidInvite):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func registerTagRoutes(mux *http.ServeMux, svc *tags.Service) {
	mux.HandleFunc("GET /api/v1/tags", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		list, err := svc.List(r.Context(), ws)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tags": list})
	})
	mux.HandleFunc("POST /api/v1/tags", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name  string `json:"name"`
			Color string `json:"color"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		ws := workspaceID(r)
		t, err := svc.Create(r.Context(), tags.CreateInput{WorkspaceID: ws, Name: body.Name, Color: body.Color})
		if err != nil {
			if err == tags.ErrNameTaken {
				writeError(w, http.StatusConflict, err.Error())
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, t)
	})
	mux.HandleFunc("GET /api/v1/tags/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		t, err := svc.Get(r.Context(), ws, r.PathValue("id"))
		if err != nil {
			if err == tags.ErrNotFound {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, t)
	})
	mux.HandleFunc("PATCH /api/v1/tags/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		var body struct {
			Name  *string `json:"name"`
			Color *string `json:"color"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		t, err := svc.Update(r.Context(), ws, r.PathValue("id"), tags.UpdateInput{Name: body.Name, Color: body.Color})
		if err != nil {
			if err == tags.ErrNotFound {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			if err == tags.ErrNameTaken {
				writeError(w, http.StatusConflict, err.Error())
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, t)
	})
	mux.HandleFunc("DELETE /api/v1/tags/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		if err := svc.Delete(r.Context(), ws, r.PathValue("id")); err != nil {
			if err == tags.ErrNotFound {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func registerTransactionRoutes(mux *http.ServeMux, svc *transactions.Service) {
	mux.HandleFunc("GET /api/v1/transactions", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		f, err := parseTransactionFilter(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		page, err := svc.ListPage(r.Context(), ws, f)
		if err != nil {
			if errors.Is(err, transactions.ErrInvalidFilter) ||
				errors.Is(err, transactions.ErrInvalidSort) ||
				errors.Is(err, transactions.ErrInvalidCursor) {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, page)
	})
	mux.HandleFunc("POST /api/v1/transactions", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			AccountID   string   `json:"account_id"`
			AmountMinor int64    `json:"amount_minor"`
			OccurredAt  string   `json:"occurred_at"`
			Description string   `json:"description"`
			Notes       string   `json:"notes"`
			Source      string   `json:"source"`
			TagIDs      []string `json:"tag_ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		ws := workspaceID(r)
		t, err := svc.Create(r.Context(), transactions.CreateInput{WorkspaceID: ws, AccountID: body.AccountID, AmountMinor: body.AmountMinor, OccurredAt: body.OccurredAt, Description: body.Description, Notes: body.Notes, Source: body.Source, TagIDs: body.TagIDs})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, t)
	})
	mux.HandleFunc("GET /api/v1/transactions/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		t, err := svc.Get(r.Context(), ws, r.PathValue("id"))
		if err != nil {
			if err == transactions.ErrNotFound {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, t)
	})
	mux.HandleFunc("PATCH /api/v1/transactions/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		var body struct {
			AccountID   *string   `json:"account_id"`
			AmountMinor *int64    `json:"amount_minor"`
			OccurredAt  *string   `json:"occurred_at"`
			Description *string   `json:"description"`
			Notes       *string   `json:"notes"`
			Source      *string   `json:"source"`
			TagIDs      *[]string `json:"tag_ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		t, err := svc.Update(r.Context(), ws, r.PathValue("id"), transactions.UpdateInput{AccountID: body.AccountID, AmountMinor: body.AmountMinor, OccurredAt: body.OccurredAt, Description: body.Description, Notes: body.Notes, Source: body.Source, TagIDs: body.TagIDs})
		if err != nil {
			if err == transactions.ErrNotFound {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, t)
	})
	mux.HandleFunc("DELETE /api/v1/transactions/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		if err := svc.Delete(r.Context(), ws, r.PathValue("id")); err != nil {
			if err == transactions.ErrNotFound {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/v1/transfers", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			FromAccountID string `json:"from_account_id"`
			ToAccountID   string `json:"to_account_id"`
			AmountMinor   int64  `json:"amount_minor"`
			OccurredAt    string `json:"occurred_at"`
			Description   string `json:"description"`
			Notes         string `json:"notes"`
			Source        string `json:"source"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		transfer, err := svc.CreateTransfer(r.Context(), transactions.TransferInput{
			WorkspaceID:   workspaceID(r),
			FromAccountID: body.FromAccountID,
			ToAccountID:   body.ToAccountID,
			AmountMinor:   body.AmountMinor,
			OccurredAt:    body.OccurredAt,
			Description:   body.Description,
			Notes:         body.Notes,
			Source:        body.Source,
		})
		if err != nil {
			if errors.Is(err, transactions.ErrNotFound) {
				writeError(w, http.StatusNotFound, err.Error())
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, transfer)
	})
}

// parseTransactionFilter validates and normalizes the list query. Date-only
// bounds are widened to whole UTC days so a `to` filter includes the whole day.
func parseTransactionFilter(r *http.Request) (transactions.Filter, error) {
	query := r.URL.Query()
	f := transactions.Filter{
		AccountID: query.Get("account_id"),
		TagIDs:    append([]string{}, query["tag"]...),
		Query:     strings.TrimSpace(query.Get("q")),
		Source:    query.Get("source"),
		Sort:      query.Get("sort"),
		Cursor:    query.Get("cursor"),
		Limit:     50,
	}
	if legacyTag := query.Get("tag_id"); legacyTag != "" {
		f.TagIDs = append(f.TagIDs, legacyTag)
	}
	f.TagIDs = uniqueStrings(f.TagIDs)

	if raw := query.Get("from"); raw != "" {
		value, err := normalizeRangeBound(raw, false)
		if err != nil {
			return transactions.Filter{}, fmt.Errorf("from %w", err)
		}
		f.From = value
	}
	if raw := query.Get("to"); raw != "" {
		value, err := normalizeRangeBound(raw, true)
		if err != nil {
			return transactions.Filter{}, fmt.Errorf("to %w", err)
		}
		f.To = value
	}
	if f.From != "" && f.To != "" && f.From > f.To {
		return transactions.Filter{}, fmt.Errorf("from must not be after to")
	}

	minAmount, err := parseOptionalInt64(query.Get("min_amount_minor"), "min_amount_minor")
	if err != nil {
		return transactions.Filter{}, err
	}
	maxAmount, err := parseOptionalInt64(query.Get("max_amount_minor"), "max_amount_minor")
	if err != nil {
		return transactions.Filter{}, err
	}
	f.MinAmountMinor = minAmount
	f.MaxAmountMinor = maxAmount

	if len(f.Query) > 200 {
		return transactions.Filter{}, fmt.Errorf("q must be 200 characters or fewer")
	}
	if len(f.TagIDs) > 20 {
		return transactions.Filter{}, fmt.Errorf("at most 20 tag filters are allowed")
	}

	if raw, ok := query["include_transfers"]; ok && len(raw) > 0 {
		include, err := strconv.ParseBool(raw[len(raw)-1])
		if err != nil {
			return transactions.Filter{}, fmt.Errorf("include_transfers must be true or false")
		}
		f.ExcludeTransfers = !include
	} else {
		f.ExcludeTransfers = true
	}

	if raw := query.Get("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > transactions.MaxListLimit {
			return transactions.Filter{}, fmt.Errorf("limit must be between 1 and %d", transactions.MaxListLimit)
		}
		f.Limit = limit
	}
	return f, nil
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func parseOptionalInt64(raw, name string) (*int64, error) {
	if raw == "" {
		return nil, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%s must be an integer", name)
	}
	return &value, nil
}

func normalizeRangeBound(raw string, endOfDay bool) (string, error) {
	if len(raw) == len("2006-01-02") {
		day, err := time.Parse("2006-01-02", raw)
		if err != nil {
			return "", fmt.Errorf("must be YYYY-MM-DD or an RFC 3339 timestamp")
		}
		if endOfDay {
			day = day.Add(24*time.Hour - time.Second)
		}
		return day.Format(time.RFC3339), nil
	}
	value, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return "", fmt.Errorf("must be YYYY-MM-DD or an RFC 3339 timestamp")
	}
	return value.UTC().Format(time.RFC3339), nil
}

func userID(r *http.Request) string {
	if v := r.Context().Value("user_id"); v != nil {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return ""
}
func workspaceID(r *http.Request) string {
	if v := r.Context().Value("workspace_id"); v != nil {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return "default"
}

func registerBudgetRoutes(mux *http.ServeMux, svc *budgets.Service) {
	mux.HandleFunc("GET /api/v1/budgets", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		list, err := svc.List(r.Context(), ws)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"budgets": list})
	})
	mux.HandleFunc("POST /api/v1/budgets", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name        string   `json:"name"`
			AmountMinor int64    `json:"amount_minor"`
			Period      string   `json:"period"`
			StartDate   string   `json:"start_date"`
			EndDate     *string  `json:"end_date,omitempty"`
			Rollover    bool     `json:"rollover"`
			AccountID   *string  `json:"account_id,omitempty"`
			TagIDs      []string `json:"tag_ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		ws := workspaceID(r)
		a, err := svc.Create(r.Context(), budgets.CreateInput{
			WorkspaceID: ws,
			Name:        body.Name,
			AmountMinor: body.AmountMinor,
			Period:      body.Period,
			StartDate:   body.StartDate,
			EndDate:     body.EndDate,
			Rollover:    body.Rollover,
			AccountID:   body.AccountID,
			TagIDs:      body.TagIDs,
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, a)
	})
	mux.HandleFunc("GET /api/v1/budgets/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		b, err := svc.Get(r.Context(), ws, r.PathValue("id"))
		if err != nil {
			if err == budgets.ErrNotFound {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, b)
	})
	mux.HandleFunc("PATCH /api/v1/budgets/{id}", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name        *string   `json:"name,omitempty"`
			AmountMinor *int64    `json:"amount_minor,omitempty"`
			Period      *string   `json:"period,omitempty"`
			StartDate   *string   `json:"start_date,omitempty"`
			EndDate     *string   `json:"end_date,omitempty"`
			Rollover    *bool     `json:"rollover,omitempty"`
			AccountID   *string   `json:"account_id,omitempty"`
			TagIDs      *[]string `json:"tag_ids,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		ws := workspaceID(r)
		b, err := svc.Update(r.Context(), ws, r.PathValue("id"), budgets.UpdateInput{
			Name:        body.Name,
			AmountMinor: body.AmountMinor,
			Period:      body.Period,
			StartDate:   body.StartDate,
			EndDate:     body.EndDate,
			Rollover:    body.Rollover,
			AccountID:   body.AccountID,
			TagIDs:      body.TagIDs,
		})
		if err != nil {
			if err == budgets.ErrNotFound {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, b)
	})
	mux.HandleFunc("DELETE /api/v1/budgets/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		if err := svc.Delete(r.Context(), ws, r.PathValue("id")); err != nil {
			if err == budgets.ErrNotFound {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/v1/budgets/{id}/summary", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		tagID := r.URL.Query().Get("tag_id")
		summary, err := svc.Summarize(r.Context(), ws, budgets.SummaryOptions{TagID: tagID})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"summary": summary})
	})
}
func registerDashboardRoutes(mux *http.ServeMux, svc *dashboard.Service) {
	mux.HandleFunc("GET /api/v1/dashboard", func(w http.ResponseWriter, r *http.Request) {
		from, to, err := dashboardRange(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		result, err := svc.Build(r.Context(), workspaceID(r), from, to)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
}

func dashboardRange(r *http.Request) (time.Time, time.Time, error) {
	fromRaw := r.URL.Query().Get("from")
	toRaw := r.URL.Query().Get("to")
	if fromRaw == "" && toRaw == "" {
		now := time.Now().UTC()
		from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		return from, from.AddDate(0, 1, -1), nil
	}
	if fromRaw == "" || toRaw == "" {
		return time.Time{}, time.Time{}, fmt.Errorf("from and to must be provided together")
	}
	from, err := time.Parse("2006-01-02", fromRaw)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("from must be YYYY-MM-DD")
	}
	to, err := time.Parse("2006-01-02", toRaw)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("to must be YYYY-MM-DD")
	}
	if from.After(to) {
		return time.Time{}, time.Time{}, fmt.Errorf("from must not be after to")
	}
	return from, to, nil
}

func registerSpendingRoutes(mux *http.ServeMux, svc *transactions.Service) {
	mux.HandleFunc("GET /api/v1/spending/summary", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		from := r.URL.Query().Get("from")
		to := r.URL.Query().Get("to")
		q := transactions.Filter{From: from, To: to}
		list, err := svc.List(r.Context(), ws, q)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		var totalMinor int64
		for _, tx := range list {
			totalMinor += tx.AmountMinor
		}
		writeJSON(w, http.StatusOK, map[string]any{"total_spent_minor": totalMinor, "transactions": list})
	})
	mux.HandleFunc("GET /api/v1/spending/tag-summary", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		from := r.URL.Query().Get("from")
		to := r.URL.Query().Get("to")
		q := transactions.Filter{From: from, To: to}
		list, err := svc.List(r.Context(), ws, q)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		tagSpending := make(map[string]int64)
		for _, tx := range list {
			for _, tagID := range tx.TagIDs {
				tagSpending[tagID] += tx.AmountMinor
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"tag_spending": tagSpending})
	})
}

func registerRecommendationRoutes(mux *http.ServeMux, bsvc *budgets.Service, tsvc *tags.Service) {
	mux.HandleFunc("GET /api/v1/recommendations", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		allBudgets, err := bsvc.List(r.Context(), ws)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		spentPerTag := make(map[string]int64)
		budgetRemaining := make(map[string]int64)
		for _, budget := range allBudgets {
			summary, err := bsvc.Summarize(r.Context(), ws, budgets.SummaryOptions{})
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			for _, s := range summary {
				spentPerTag[s.TagID] = s.SpentMinor
				budgetRemaining[budget.ID] = budget.AmountMinor - spentPerTag[budget.ID]
			}
		}
		overBudget := []string{}
		for tagID, spent := range spentPerTag {
			if budget, ok := budgetRemaining[tagID]; ok && spent >= budget {
				overBudget = append(overBudget, tagID)
			}
		}
		recommendations := map[string]any{
			"over_budget_tags": overBudget,
			"budget_remaining": budgetRemaining,
		}
		writeJSON(w, http.StatusOK, recommendations)
	})
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"title": msg, "status": status})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func mustMarshalJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func registerAISettingsRoutes(mux *http.ServeMux, aiSvc *ai.SettingsService, wsvc *workspaces.Service, opts Options) {
	canManage := func(w http.ResponseWriter, r *http.Request) bool {
		uid := userID(r)
		if strings.HasPrefix(uid, "token:") {
			writeError(w, http.StatusForbidden, "bearer tokens cannot manage AI settings")
			return false
		}
		if isAdmin(r, opts) {
			return true
		}
		isOwner, err := wsvc.IsOwner(r.Context(), uid, workspaceID(r))
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return false
		}
		if !isOwner {
			writeError(w, http.StatusForbidden, "workspace owner or admin access required")
			return false
		}
		return true
	}

	mux.HandleFunc("GET /api/v1/settings/ai", func(w http.ResponseWriter, r *http.Request) {
		settings, err := aiSvc.Get(r.Context(), workspaceID(r))
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, settings)
	})

	mux.HandleFunc("PUT /api/v1/settings/ai", func(w http.ResponseWriter, r *http.Request) {
		if !canManage(w, r) {
			return
		}
		var body ai.UpdateSettingsInput
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}
		ws := workspaceID(r)
		settings, err := aiSvc.Update(r.Context(), ws, body)
		if err != nil {
			if errors.Is(err, ai.ErrInvalidConfig) {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = audit.Log(r.Context(), opts.DB, audit.Entry{
			WorkspaceID: ws,
			Actor:       userID(r),
			Action:      "ai_settings.updated",
			EntityType:  "workspace_ai_settings",
			EntityID:    ws,
			Metadata: map[string]any{
				"enabled":      settings.Enabled,
				"base_url":     settings.BaseURL,
				"model":        settings.Model,
				"vision_model": settings.VisionModel,
				"has_api_key":  settings.HasAPIKey,
			},
		})
		writeJSON(w, http.StatusOK, settings)
	})

	mux.HandleFunc("DELETE /api/v1/settings/ai", func(w http.ResponseWriter, r *http.Request) {
		if !canManage(w, r) {
			return
		}
		ws := workspaceID(r)
		settings, err := aiSvc.Reset(r.Context(), ws)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = audit.Log(r.Context(), opts.DB, audit.Entry{
			WorkspaceID: ws,
			Actor:       userID(r),
			Action:      "ai_settings.reset",
			EntityType:  "workspace_ai_settings",
			EntityID:    ws,
		})
		writeJSON(w, http.StatusOK, settings)
	})

	mux.HandleFunc("POST /api/v1/settings/ai/test", func(w http.ResponseWriter, r *http.Request) {
		if !canManage(w, r) {
			return
		}
		var body ai.TestConnectionInput
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
				writeError(w, http.StatusBadRequest, "invalid json")
				return
			}
		}
		res, err := aiSvc.TestConnection(r.Context(), workspaceID(r), body)
		if err != nil {
			if errors.Is(err, ai.ErrInvalidConfig) {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
}

func registerAIRoutes(mux *http.ServeMux, aiSvc *ai.SettingsService, opts Options) {
	mux.HandleFunc("POST /api/v1/ai/parse-transaction", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		provider, enabled, err := aiSvc.Resolve(r.Context(), ws)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !enabled || provider == nil {
			writeError(w, http.StatusServiceUnavailable, "ai not enabled")
			return
		}
		var body struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Text == "" {
			writeError(w, http.StatusBadRequest, "text required")
			return
		}
		asvc := accounts.NewService(opts.DB)
		tsvc := tags.NewService(opts.DB)
		accs, _ := asvc.List(r.Context(), ws)
		tagsList, _ := tsvc.List(r.Context(), ws)
		accNames := make([]string, 0, len(accs))
		for _, a := range accs {
			accNames = append(accNames, a.Name)
		}
		tagNames := make([]string, 0, len(tagsList))
		for _, t := range tagsList {
			tagNames = append(tagNames, t.Name)
		}
		draft, err := provider.ParseTransaction(r.Context(), ai.ParseInput{
			Text:     body.Text,
			Accounts: accNames,
			TagNames: tagNames,
			Currency: opts.DefaultCurrency,
		})
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		// Validate account name maps to an existing account.
		var accountID string
		for _, a := range accs {
			if a.Name == draft.AccountName {
				accountID = a.ID
				break
			}
		}
		if accountID == "" && len(accs) > 0 {
			accountID = accs[0].ID
		}
		// Filter tag names to existing tags.
		tagNameSet := map[string]bool{}
		for _, t := range tagsList {
			tagNameSet[t.Name] = true
		}
		validTags := []string{}
		for _, tn := range draft.TagNames {
			if tagNameSet[tn] {
				validTags = append(validTags, tn)
			}
		}
		// Resolve tag names to IDs.
		tagIDByName := map[string]string{}
		for _, t := range tagsList {
			tagIDByName[t.Name] = t.ID
		}
		tagIDs := make([]string, 0, len(validTags))
		for _, tn := range validTags {
			if id, ok := tagIDByName[tn]; ok {
				tagIDs = append(tagIDs, id)
			}
		}
		occurred := draft.OccurredAt
		if occurred == "" {
			occurred = time.Now().UTC().Format(time.RFC3339)
		}
		payload := map[string]any{
			"account_id":   accountID,
			"amount_minor": draft.AmountMinor,
			"occurred_at":  occurred,
			"description":  draft.Description,
			"notes":        draft.Notes,
			"tag_ids":      tagIDs,
		}
		pb, _ := json.Marshal(payload)
		id := uuid.NewString()
		now := time.Now().UTC()
		expires := now.Add(30 * time.Minute)
		_, err = opts.DB.ExecContext(r.Context(), `
			INSERT INTO drafts (id, workspace_id, source, payload_json, status, created_at, expires_at)
			VALUES (?,?,?,?,?,?,?)`,
			id, ws, "ai", string(pb), "pending", now.Format(time.RFC3339), expires.Format(time.RFC3339))
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"draft_id":   id,
			"expires_at": expires.Format(time.RFC3339),
			"parsed": map[string]any{
				"account_id":   accountID,
				"amount_minor": draft.AmountMinor,
				"occurred_at":  occurred,
				"description":  draft.Description,
				"notes":        draft.Notes,
				"tag_ids":      tagIDs,
				"confidence":   draft.Confidence,
			},
		})
	})
}

func registerReceiptRoutes(mux *http.ServeMux, aiSvc *ai.SettingsService, opts Options) {
	mux.HandleFunc("POST /api/v1/receipts", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			writeError(w, http.StatusBadRequest, "read body: "+err.Error())
			return
		}
		if len(data) == 0 {
			writeError(w, http.StatusBadRequest, "empty body")
			return
		}
		mime := http.DetectContentType(data)
		if mime != "image/jpeg" && mime != "image/png" && mime != "image/webp" && mime != "image/heic" && mime != "image/heif" {
			writeError(w, http.StatusBadRequest, "unsupported image type: "+mime)
			return
		}
		// sha256
		h := sha256.Sum256(data)
		sha := hex.EncodeToString(h[:])
		// store file
		if opts.ReceiptsDir != "" {
			_ = os.MkdirAll(opts.ReceiptsDir, 0755)
		}
		storedPath := ""
		if opts.ReceiptsDir != "" {
			storedPath = opts.ReceiptsDir + "/" + sha
			if _, err := os.Stat(storedPath); os.IsNotExist(err) {
				if err := os.WriteFile(storedPath, data, 0644); err != nil {
					writeError(w, http.StatusInternalServerError, "store file: "+err.Error())
					return
				}
			}
		}
		id := uuid.NewString()
		now := time.Now().UTC().Format(time.RFC3339)
		_, err = opts.DB.ExecContext(r.Context(), `
			INSERT INTO receipts (id, workspace_id, stored_path, mime_type, byte_size, sha256, ocr_status, created_at)
			VALUES (?,?,?,?,?,?,?,?)`,
			id, ws, storedPath, mime, len(data), sha, "pending", now)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		// OCR: tesseract raw text (free, local)
		rawText := ""
		if ocr.Available() && storedPath != "" {
			rawText = ocr.ExtractText(storedPath)
		}
		// Determine initial status: if AI is enabled for this workspace and image
		// supports vision, mark as pending_ai (even without Tesseract OCR text so
		// vision AI works in distroless production images).
		status := "pending"
		_, aiEnabled, _ := aiSvc.Resolve(r.Context(), ws)
		if aiEnabled && (mime == "image/jpeg" || mime == "image/png" || mime == "image/webp") {
			status = "pending_ai"
		} else if rawText != "" {
			status = "done"
		}
		_, _ = opts.DB.ExecContext(r.Context(), `
			UPDATE receipts SET ocr_status=?, ocr_text=?, ocr_json=? WHERE id=?`,
			status, rawText, "", id)
		_ = audit.Log(r.Context(), opts.DB, audit.Entry{WorkspaceID: ws, Actor: "user", Action: "receipt.uploaded", EntityType: "receipt", EntityID: id})
		writeJSON(w, http.StatusCreated, map[string]any{
			"receipt_id": id,
			"ocr_status": status,
			"ocr_text":   rawText,
			"ocr_json":   "",
		})
	})

	mux.HandleFunc("POST /api/v1/receipts/{id}/process-ai", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		receiptID := r.PathValue("id")

		// Fetch receipt
		var storedPath, mime, text string
		err := opts.DB.QueryRowContext(r.Context(), `
			SELECT stored_path, mime_type, ocr_text FROM receipts WHERE id = ? AND workspace_id = ?`,
			receiptID, ws).Scan(&storedPath, &mime, &text)
		if err != nil {
			writeError(w, http.StatusNotFound, "not found")
			return
		}

		provider, enabled, err := aiSvc.Resolve(r.Context(), ws)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !enabled || provider == nil {
			writeError(w, http.StatusBadRequest, "AI not enabled")
			return
		}

		var draft ai.ReceiptDraft
		var derr error
		if mime == "image/jpeg" || mime == "image/png" || mime == "image/webp" {
			if storedPath != "" {
				data, err := os.ReadFile(storedPath)
				if err != nil {
					writeError(w, http.StatusInternalServerError, "read receipt file: "+err.Error())
					return
				}
				draft, derr = provider.ExtractReceipt(r.Context(), data, mime)
			} else {
				writeError(w, http.StatusBadRequest, "receipt file not available")
				return
			}
		} else if text != "" {
			draft, derr = provider.ParseReceiptText(r.Context(), text)
		} else {
			writeError(w, http.StatusBadRequest, "no image or text available for AI processing")
			return
		}

		ocrJSON := ""
		status := "done"
		if derr == nil {
			b, _ := json.Marshal(draft)
			ocrJSON = string(b)
		} else {
			status = "failed"
		}

		_, _ = opts.DB.ExecContext(r.Context(), `
			UPDATE receipts SET ocr_status=?, ocr_json=? WHERE id=?`,
			status, ocrJSON, receiptID)
		_ = audit.Log(r.Context(), opts.DB, audit.Entry{WorkspaceID: ws, Actor: "user", Action: "receipt.ai_processed", EntityType: "receipt", EntityID: receiptID})
		writeJSON(w, http.StatusOK, map[string]any{
			"receipt_id": receiptID,
			"ocr_status": status,
			"ocr_json":   ocrJSON,
		})
	})

	mux.HandleFunc("PATCH /api/v1/receipts/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		receiptID := r.PathValue("id")

		var body struct {
			TransactionID *string `json:"transaction_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json")
			return
		}

		// Verify receipt exists and belongs to workspace
		var exists bool
		err := opts.DB.QueryRowContext(r.Context(), `
			SELECT 1 FROM receipts WHERE id = ? AND workspace_id = ?`,
			receiptID, ws).Scan(&exists)
		if err != nil {
			writeError(w, http.StatusNotFound, "not found")
			return
		}

		// If transaction_id provided, verify it exists and belongs to workspace
		if body.TransactionID != nil && *body.TransactionID != "" {
			var txExists bool
			err := opts.DB.QueryRowContext(r.Context(), `
				SELECT 1 FROM transactions WHERE id = ? AND workspace_id = ?`,
				*body.TransactionID, ws).Scan(&txExists)
			if err != nil {
				writeError(w, http.StatusBadRequest, "transaction not found")
				return
			}
		}

		_, err = opts.DB.ExecContext(r.Context(), `
			UPDATE receipts SET transaction_id = ? WHERE id = ?`,
			body.TransactionID, receiptID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		_ = audit.Log(r.Context(), opts.DB, audit.Entry{
			WorkspaceID: ws, Actor: "user", Action: "receipt.updated", EntityType: "receipt", EntityID: receiptID,
			Metadata: map[string]any{"transaction_id": body.TransactionID},
		})
		writeJSON(w, http.StatusOK, map[string]any{"receipt_id": receiptID, "transaction_id": body.TransactionID})
	})

	mux.HandleFunc("GET /api/v1/transactions/{id}/receipt", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		txID := r.PathValue("id")

		// Verify transaction exists and belongs to workspace
		var txExists bool
		err := opts.DB.QueryRowContext(r.Context(), `
			SELECT 1 FROM transactions WHERE id = ? AND workspace_id = ?`,
			txID, ws).Scan(&txExists)
		if err != nil {
			writeError(w, http.StatusNotFound, "transaction not found")
			return
		}

		// Find receipt linked to this transaction
		var receiptID, storedPath, mime, sha, status, text, ocrjson, created string
		var size int
		err = opts.DB.QueryRowContext(r.Context(), `
			SELECT id, stored_path, mime_type, byte_size, sha256, ocr_status, ocr_text, ocr_json, created_at
			FROM receipts WHERE transaction_id = ? AND workspace_id = ?`,
			txID, ws).Scan(&receiptID, &storedPath, &mime, &size, &sha, &status, &text, &ocrjson, &created)
		if err != nil {
			if err == sql.ErrNoRows {
				writeError(w, http.StatusNotFound, "no receipt linked to this transaction")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":         receiptID,
			"mime_type":  mime,
			"byte_size":  size,
			"sha256":     sha,
			"ocr_status": status,
			"ocr_text":   text,
			"ocr_json":   ocrjson,
			"created_at": created,
		})
	})

	mux.HandleFunc("GET /api/v1/receipts/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		var storedPath, mime, sha, status, text, ocrjson, created string
		var size int
		err := opts.DB.QueryRowContext(r.Context(), `
			SELECT stored_path, mime_type, byte_size, sha256, ocr_status, ocr_text, ocr_json, created_at
			FROM receipts WHERE id = ? AND workspace_id = ?`, r.PathValue("id"), ws).Scan(
			&storedPath, &mime, &size, &sha, &status, &text, &ocrjson, &created)
		if err != nil {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":         r.PathValue("id"),
			"mime_type":  mime,
			"byte_size":  size,
			"sha256":     sha,
			"ocr_status": status,
			"ocr_text":   text,
			"ocr_json":   ocrjson,
			"created_at": created,
		})
	})

	mux.HandleFunc("GET /api/v1/receipts/{id}/file", func(w http.ResponseWriter, r *http.Request) {
		ws := workspaceID(r)
		receiptID := r.PathValue("id")

		var storedPath, mime string
		err := opts.DB.QueryRowContext(r.Context(), `
			SELECT stored_path, mime_type FROM receipts WHERE id = ? AND workspace_id = ?`,
			receiptID, ws).Scan(&storedPath, &mime)
		if err != nil {
			writeError(w, http.StatusNotFound, "not found")
			return
		}

		if storedPath == "" {
			writeError(w, http.StatusNotFound, "file not available")
			return
		}

		data, err := os.ReadFile(storedPath)
		if err != nil {
			writeError(w, http.StatusNotFound, "file not found")
			return
		}

		w.Header().Set("Content-Type", mime)
		w.Header().Set("Cache-Control", "private, max-age=3600")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	})
}

func serveStatic(w http.ResponseWriter, r *http.Request) {
	sub, err := fs.Sub(web.Build, "static")
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	fsys := http.FS(sub)
	fileServer := http.FileServer(fsys)
	// Try the requested file; fall back to index.html for SPA routes.
	path := r.URL.Path
	if path == "/" {
		path = "/index.html"
	}
	if f, err := sub.Open(path[1:]); err == nil {
		f.Close()
		fileServer.ServeHTTP(w, r)
		return
	}
	// SPA fallback
	r.URL.Path = "/"
	fileServer.ServeHTTP(w, r)
}
