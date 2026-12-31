package ai

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
)

const (
	encKeyLabel       = "budget-agent:workspace-ai-key:v1"
	encPrefix         = "v1:"
	defaultTimeoutSec = 30
	minTimeoutSec     = 5
	maxTimeoutSec     = 120
	maxTestTimeoutSec = 25
)

// ErrInvalidConfig is returned when workspace AI configuration fails validation.
var ErrInvalidConfig = errors.New("invalid AI configuration")

// WorkspaceSettings is the API representation of a workspace's effective AI
// configuration. It never exposes plaintext or encrypted API keys.
type WorkspaceSettings struct {
	WorkspaceID    string `json:"workspace_id"`
	Source         string `json:"source"`
	Enabled        bool   `json:"enabled"`
	BaseURL        string `json:"base_url"`
	HasAPIKey      bool   `json:"has_api_key"`
	Model          string `json:"model"`
	VisionModel    string `json:"vision_model"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	ServerFallback bool   `json:"server_fallback"`
	UpdatedAt      string `json:"updated_at,omitempty"`
}

// UpdateSettingsInput is the request payload for updating workspace AI settings.
type UpdateSettingsInput struct {
	Enabled        bool   `json:"enabled"`
	BaseURL        string `json:"base_url"`
	APIKey         string `json:"api_key"`
	ClearAPIKey    bool   `json:"clear_api_key"`
	Model          string `json:"model"`
	VisionModel    string `json:"vision_model"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// TestConnectionInput overrides stored settings for an endpoint probe without
// persisting changes.
type TestConnectionInput struct {
	BaseURL        string `json:"base_url"`
	APIKey         string `json:"api_key"`
	ClearAPIKey    bool   `json:"clear_api_key"`
	Model          string `json:"model"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

type storedSettings struct {
	enabled        bool
	baseURL        string
	apiKeyEnc      string
	model          string
	visionModel    string
	timeoutSeconds int
	updatedAt      string
}

// SettingsService persists and resolves per-workspace OpenAI-compatible AI
// settings with AES-256-GCM encrypted API keys and optional server-env fallback.
type SettingsService struct {
	db             *sql.DB
	pepper         string
	fallbackConfig *OpenAIConfig
	fallbackProv   Provider
}

// NewSettingsService constructs a SettingsService. fallback and fallbackProv
// represent optional server-wide environment configuration.
func NewSettingsService(db *sql.DB, pepper string, fallback *OpenAIConfig, fallbackProv Provider) *SettingsService {
	var fc *OpenAIConfig
	if fallback != nil {
		baseURL := strings.TrimRight(strings.TrimSpace(fallback.BaseURL), "/")
		model := strings.TrimSpace(fallback.Model)
		if baseURL != "" && model != "" {
			timeout := fallback.Timeout
			if timeout <= 0 {
				timeout = defaultTimeoutSec * time.Second
			}
			copied := OpenAIConfig{
				BaseURL:     baseURL,
				APIKey:      fallback.APIKey,
				Model:       model,
				VisionModel: strings.TrimSpace(fallback.VisionModel),
				Timeout:     timeout,
			}
			fc = &copied
			if fallbackProv == nil {
				fallbackProv = NewOpenAI(copied)
			}
		}
	}
	return &SettingsService{
		db:             db,
		pepper:         pepper,
		fallbackConfig: fc,
		fallbackProv:   fallbackProv,
	}
}

func deriveEncryptionKey(pepper string) []byte {
	mac := hmac.New(sha256.New, []byte(pepper))
	_, _ = mac.Write([]byte(encKeyLabel))
	return mac.Sum(nil)
}

func encryptAPIKey(pepper, workspaceID, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if strings.TrimSpace(pepper) == "" {
		return "", errors.New("encryption key not configured")
	}
	block, err := aes.NewCipher(deriveEncryptionKey(pepper))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), []byte(workspaceID))
	return encPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

func decryptAPIKey(pepper, workspaceID, encoded string) (string, error) {
	if encoded == "" {
		return "", nil
	}
	if strings.TrimSpace(pepper) == "" {
		return "", errors.New("encryption key not configured")
	}
	if !strings.HasPrefix(encoded, encPrefix) {
		return "", errors.New("unsupported encrypted key format")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(encoded, encPrefix))
	if err != nil {
		return "", fmt.Errorf("decode encrypted key: %w", err)
	}
	block, err := aes.NewCipher(deriveEncryptionKey(pepper))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("ciphertext too short")
	}
	nonce, ciphertext := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, []byte(workspaceID))
	if err != nil {
		return "", fmt.Errorf("decrypt api key: %w", err)
	}
	return string(plaintext), nil
}

func normalizeBaseURL(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", fmt.Errorf("%w: base_url is required", ErrInvalidConfig)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: invalid base_url: %v", ErrInvalidConfig, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("%w: base_url must use http or https", ErrInvalidConfig)
	}
	if u.Host == "" {
		return "", fmt.Errorf("%w: base_url must include a host", ErrInvalidConfig)
	}
	return trimmed, nil
}

func (s *SettingsService) loadStored(ctx context.Context, workspaceID string) (*storedSettings, error) {
	var st storedSettings
	var enabledInt int
	err := s.db.QueryRowContext(ctx, `
		SELECT enabled, base_url, api_key_enc, model, vision_model, timeout_seconds, updated_at
		FROM workspace_ai_settings
		WHERE workspace_id = ?`, workspaceID).
		Scan(&enabledInt, &st.baseURL, &st.apiKeyEnc, &st.model, &st.visionModel, &st.timeoutSeconds, &st.updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	st.enabled = enabledInt != 0
	return &st, nil
}

func (s *SettingsService) hasFallback() bool {
	return s.fallbackConfig != nil
}

// Get returns the effective AI configuration for workspaceID.
func (s *SettingsService) Get(ctx context.Context, workspaceID string) (WorkspaceSettings, error) {
	st, err := s.loadStored(ctx, workspaceID)
	if err != nil {
		return WorkspaceSettings{}, err
	}
	if st != nil {
		timeout := st.timeoutSeconds
		if timeout <= 0 {
			timeout = defaultTimeoutSec
		}
		return WorkspaceSettings{
			WorkspaceID:    workspaceID,
			Source:         "workspace",
			Enabled:        st.enabled,
			BaseURL:        st.baseURL,
			HasAPIKey:      st.apiKeyEnc != "",
			Model:          st.model,
			VisionModel:    st.visionModel,
			TimeoutSeconds: timeout,
			ServerFallback: s.hasFallback(),
			UpdatedAt:      st.updatedAt,
		}, nil
	}
	if s.fallbackConfig != nil {
		timeout := int(s.fallbackConfig.Timeout / time.Second)
		if timeout <= 0 {
			timeout = defaultTimeoutSec
		}
		return WorkspaceSettings{
			WorkspaceID:    workspaceID,
			Source:         "server",
			Enabled:        true,
			BaseURL:        s.fallbackConfig.BaseURL,
			HasAPIKey:      s.fallbackConfig.APIKey != "",
			Model:          s.fallbackConfig.Model,
			VisionModel:    s.fallbackConfig.VisionModel,
			TimeoutSeconds: timeout,
			ServerFallback: true,
		}, nil
	}
	return WorkspaceSettings{
		WorkspaceID:    workspaceID,
		Source:         "none",
		Enabled:        false,
		TimeoutSeconds: defaultTimeoutSec,
		ServerFallback: false,
	}, nil
}

// Update validates and persists workspace-specific AI settings.
func (s *SettingsService) Update(ctx context.Context, workspaceID string, in UpdateSettingsInput) (WorkspaceSettings, error) {
	timeout := in.TimeoutSeconds
	if timeout == 0 {
		timeout = defaultTimeoutSec
	}
	if timeout < minTimeoutSec || timeout > maxTimeoutSec {
		return WorkspaceSettings{}, fmt.Errorf("%w: timeout_seconds must be between %d and %d", ErrInvalidConfig, minTimeoutSec, maxTimeoutSec)
	}

	baseURL := strings.TrimSpace(in.BaseURL)
	if baseURL != "" {
		normalized, err := normalizeBaseURL(baseURL)
		if err != nil {
			return WorkspaceSettings{}, err
		}
		baseURL = normalized
	}
	model := strings.TrimSpace(in.Model)
	visionModel := strings.TrimSpace(in.VisionModel)
	apiKey := strings.TrimSpace(in.APIKey)

	if in.Enabled {
		if baseURL == "" {
			return WorkspaceSettings{}, fmt.Errorf("%w: base_url is required when AI is enabled", ErrInvalidConfig)
		}
		if model == "" {
			return WorkspaceSettings{}, fmt.Errorf("%w: model is required when AI is enabled", ErrInvalidConfig)
		}
	}

	existing, err := s.loadStored(ctx, workspaceID)
	if err != nil {
		return WorkspaceSettings{}, err
	}
	apiKeyEnc := ""
	if existing != nil {
		apiKeyEnc = existing.apiKeyEnc
	}
	if in.ClearAPIKey {
		apiKeyEnc = ""
	} else if apiKey != "" {
		enc, err := encryptAPIKey(s.pepper, workspaceID, apiKey)
		if err != nil {
			return WorkspaceSettings{}, err
		}
		apiKeyEnc = enc
	}

	enabledInt := 0
	if in.Enabled {
		enabledInt = 1
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO workspace_ai_settings (workspace_id, enabled, base_url, api_key_enc, model, vision_model, timeout_seconds, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(workspace_id) DO UPDATE SET
			enabled = excluded.enabled,
			base_url = excluded.base_url,
			api_key_enc = excluded.api_key_enc,
			model = excluded.model,
			vision_model = excluded.vision_model,
			timeout_seconds = excluded.timeout_seconds,
			updated_at = excluded.updated_at`,
		workspaceID, enabledInt, baseURL, apiKeyEnc, model, visionModel, timeout, now)
	if err != nil {
		return WorkspaceSettings{}, err
	}
	return s.Get(ctx, workspaceID)
}

// Reset removes the workspace override, restoring any server-env fallback.
func (s *SettingsService) Reset(ctx context.Context, workspaceID string) (WorkspaceSettings, error) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM workspace_ai_settings WHERE workspace_id = ?`, workspaceID); err != nil {
		return WorkspaceSettings{}, err
	}
	return s.Get(ctx, workspaceID)
}

// Resolve returns the active AI Provider for workspaceID. An explicit disabled
// workspace row overrides any server-env fallback.
func (s *SettingsService) Resolve(ctx context.Context, workspaceID string) (Provider, bool, error) {
	st, err := s.loadStored(ctx, workspaceID)
	if err != nil {
		return nil, false, err
	}
	if st != nil {
		if !st.enabled || st.baseURL == "" || st.model == "" {
			return nil, false, nil
		}
		apiKey := ""
		if st.apiKeyEnc != "" {
			apiKey, err = decryptAPIKey(s.pepper, workspaceID, st.apiKeyEnc)
			if err != nil {
				return nil, false, err
			}
		}
		timeout := st.timeoutSeconds
		if timeout <= 0 {
			timeout = defaultTimeoutSec
		}
		return NewOpenAI(OpenAIConfig{
			BaseURL:     st.baseURL,
			APIKey:      apiKey,
			Model:       st.model,
			VisionModel: st.visionModel,
			Timeout:     time.Duration(timeout) * time.Second,
		}), true, nil
	}
	if s.fallbackProv != nil {
		return s.fallbackProv, true, nil
	}
	return nil, false, nil
}

// TestConnection probes the effective or overridden AI endpoint without saving.
// Stored or server fallback API keys are never forwarded to a different base URL.
func (s *SettingsService) TestConnection(ctx context.Context, workspaceID string, in TestConnectionInput) (TestConnectionResult, error) {
	st, err := s.loadStored(ctx, workspaceID)
	if err != nil {
		return TestConnectionResult{}, err
	}

	var baseURL, model string
	timeout := defaultTimeoutSec
	if st != nil {
		baseURL = st.baseURL
		model = st.model
		if st.timeoutSeconds > 0 {
			timeout = st.timeoutSeconds
		}
	} else if s.fallbackConfig != nil {
		baseURL = s.fallbackConfig.BaseURL
		model = s.fallbackConfig.Model
		if s.fallbackConfig.Timeout > 0 {
			timeout = int(s.fallbackConfig.Timeout / time.Second)
		}
	}

	if v := strings.TrimSpace(in.BaseURL); v != "" {
		baseURL = v
	}
	if v := strings.TrimSpace(in.Model); v != "" {
		model = v
	}
	if in.TimeoutSeconds != 0 {
		timeout = in.TimeoutSeconds
	}
	if timeout < minTimeoutSec {
		timeout = minTimeoutSec
	}
	if timeout > maxTimeoutSec {
		timeout = maxTimeoutSec
	}
	if timeout > maxTestTimeoutSec {
		timeout = maxTestTimeoutSec
	}

	normalizedURL, err := normalizeBaseURL(baseURL)
	if err != nil {
		return TestConnectionResult{}, err
	}
	if model == "" {
		return TestConnectionResult{}, fmt.Errorf("%w: model is required", ErrInvalidConfig)
	}

	// Never forward a stored or server API key to a different base_url.
	apiKey := ""
	switch {
	case in.ClearAPIKey:
		apiKey = ""
	case strings.TrimSpace(in.APIKey) != "":
		apiKey = strings.TrimSpace(in.APIKey)
	case st != nil && st.apiKeyEnc != "" && normalizedURL == strings.TrimRight(strings.TrimSpace(st.baseURL), "/"):
		apiKey, err = decryptAPIKey(s.pepper, workspaceID, st.apiKeyEnc)
		if err != nil {
			return TestConnectionResult{}, err
		}
	case st == nil && s.fallbackConfig != nil && s.fallbackConfig.APIKey != "" && normalizedURL == s.fallbackConfig.BaseURL:
		apiKey = s.fallbackConfig.APIKey
	}

	provider := NewOpenAI(OpenAIConfig{
		BaseURL: normalizedURL,
		APIKey:  apiKey,
		Model:   model,
		Timeout: time.Duration(timeout) * time.Second,
	})
	return provider.TestConnection(ctx), nil
}
