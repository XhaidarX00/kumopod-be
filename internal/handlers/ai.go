package handlers

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"kumopod-backend/internal/auth"
	"kumopod-backend/internal/db"
	"kumopod-backend/internal/httpx"
	"kumopod-backend/internal/rotator"
)

type AIHandler struct {
	Pool    *pgxpool.Pool
	Rotator *rotator.Engine
}

type AIModelDTO struct {
	ID                       string  `json:"id"`
	Name                     string  `json:"name"`
	Provider                 string  `json:"provider"`
	ProviderLabel            string  `json:"providerLabel"`
	UpstreamModelID          string  `json:"upstreamModelId"`
	ContextWindow            int     `json:"contextWindow"`
	InputCreditPer1M         int64   `json:"inputCreditPer1M"`
	OutputCreditPer1M        int64   `json:"outputCreditPer1M"`
	Tier                     string  `json:"tier"`
	Description              string  `json:"description"`
	Status                   string  `json:"status"`
	AllowPlayground          bool    `json:"allowPlayground"`
	AllowExternalAPI         bool    `json:"allowExternalApi"`
	RotationStrategyOverride *string `json:"rotationStrategyOverride"`
	FallbackProvider         *string `json:"fallbackProvider"`
	ArchivedAt               *string `json:"archivedAt,omitempty"`
}

type APIKeyDTO struct {
	ID            string  `json:"id"`
	UserID        string  `json:"userId"`
	Name          string  `json:"name"`
	Prefix        string  `json:"prefix"`
	MaskedKey     string  `json:"maskedKey"`
	FullKey       string  `json:"fullKey,omitempty"`
	CreatedAt     string  `json:"createdAt"`
	LastUsedAt    *string `json:"lastUsedAt,omitempty"`
	TotalRequests int64   `json:"totalRequests"`
	Status        string  `json:"status"`
}

type AIUsageDTO struct {
	ID               string `json:"id"`
	UserID           string `json:"userId"`
	UserEmail        string `json:"userEmail"`
	CreatedAt        string `json:"createdAt"`
	ModelID          string `json:"modelId"`
	Provider         string `json:"provider"`
	RotatorKeyAlias  string `json:"rotatorKeyAlias"`
	PromptTokens     int    `json:"promptTokens"`
	CompletionTokens int    `json:"completionTokens"`
	TotalTokens      int    `json:"totalTokens"`
	CreditCost       int64  `json:"creditCost"`
	LatencyMs        int    `json:"latencyMs"`
	FallbackUsed     bool   `json:"fallbackUsed"`
}

type ChatMessageDTO struct {
	ID               string  `json:"id"`
	Role             string  `json:"role"`
	Content          string  `json:"content"`
	CreatedAt        string  `json:"createdAt"`
	ModelID          *string `json:"modelId,omitempty"`
	Provider         *string `json:"provider,omitempty"`
	RotatorKeyAlias  *string `json:"rotatorKeyAlias,omitempty"`
	PromptTokens     *int    `json:"promptTokens,omitempty"`
	CompletionTokens *int    `json:"completionTokens,omitempty"`
	CreditCost       *int64  `json:"creditCost,omitempty"`
	LatencyMs        *int    `json:"latencyMs,omitempty"`
	FallbackUsed     *bool   `json:"fallbackUsed,omitempty"`
}

type ChatSessionDTO struct {
	ID        string           `json:"id"`
	UserID    string           `json:"userId"`
	Title     string           `json:"title"`
	ModelID   string           `json:"modelId"`
	UpdatedAt string           `json:"updatedAt"`
	Messages  []ChatMessageDTO `json:"messages"`
}

func (h *AIHandler) Models(w http.ResponseWriter, r *http.Request) {
	channel := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("channel")))
	query := `
		SELECT id, name, provider, provider_label, upstream_model_id, context_window,
		       input_credit_per_1m, output_credit_per_1m, tier, description,
		       status, allow_playground, allow_external_api, rotation_strategy_override, fallback_provider, archived_at
		FROM ai_models
		WHERE archived_at IS NULL AND status != 'disabled'
	`
	if channel == "playground" {
		query += ` AND allow_playground = TRUE AND status = 'active'`
	} else if channel == "external_api" {
		query += ` AND allow_external_api = TRUE AND status = 'active'`
	}
	query += ` ORDER BY id ASC`

	rows, err := h.Pool.Query(r.Context(), query)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memuat daftar model AI.")
		return
	}
	defer rows.Close()
	list := make([]AIModelDTO, 0)
	for rows.Next() {
		if m, err := scanAIModel(rows); err == nil {
			list = append(list, m)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, list)
}

func (h *AIHandler) ListKeys(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	rows, err := h.Pool.Query(r.Context(), `
		SELECT id, user_id, name, prefix, masked_key, created_at, last_used_at, total_requests, status
		FROM api_keys WHERE user_id = $1 ORDER BY created_at DESC
	`, c.UserID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal mengambil API keys.")
		return
	}
	defer rows.Close()

	list := make([]APIKeyDTO, 0)
	for rows.Next() {
		var k APIKeyDTO
		var created time.Time
		var lastUsed *time.Time
		if rows.Scan(&k.ID, &k.UserID, &k.Name, &k.Prefix, &k.MaskedKey, &created, &lastUsed, &k.TotalRequests, &k.Status) == nil {
			k.CreatedAt = created.UTC().Format(time.RFC3339)
			if lastUsed != nil {
				s := lastUsed.UTC().Format(time.RFC3339)
				k.LastUsedAt = &s
			}
			list = append(list, k)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, list)
}

func (h *AIHandler) CreateKey(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	var body struct {
		Name string `json:"name"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil || strings.TrimSpace(body.Name) == "" {
		httpx.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "Nama API key wajib diisi.")
		return
	}

	rawBytes := make([]byte, 16)
	_, _ = rand.Read(rawBytes)
	secretHex := hex.EncodeToString(rawBytes)
	fullKey := "kp_live_" + secretHex
	maskedKey := fmt.Sprintf("kp_live_%s••••••%s", secretHex[:4], secretHex[len(secretHex)-4:])
	keyHash := auth.HashAPIKey(fullKey)
	now := time.Now().UTC()
	id := fmt.Sprintf("key_%d", now.UnixNano())

	_, err := h.Pool.Exec(r.Context(), `
		INSERT INTO api_keys (id, user_id, name, prefix, key_hash, masked_key, status, created_at)
		VALUES ($1, $2, $3, 'kp_live_', $4, $5, 'active', $6)
	`, id, c.UserID, strings.TrimSpace(body.Name), keyHash, maskedKey, now)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal membuat API key.")
		return
	}

	db.AppendActivity(r.Context(), h.Pool, c.UserID, c.Email, "api_key", "API key dibuat", fmt.Sprintf("%s (%s)", strings.TrimSpace(body.Name), maskedKey), httpx.ClientIP(r))

	httpx.WriteJSON(w, http.StatusCreated, APIKeyDTO{
		ID:            id,
		UserID:        c.UserID,
		Name:          strings.TrimSpace(body.Name),
		Prefix:        "kp_live_",
		MaskedKey:     maskedKey,
		FullKey:       fullKey,
		CreatedAt:     now.Format(time.RFC3339),
		TotalRequests: 0,
		Status:        "active",
	})
}

func (h *AIHandler) RevokeKey(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	id := chi.URLParam(r, "id")
	var name, masked string
	err := h.Pool.QueryRow(r.Context(), `
		UPDATE api_keys SET status = 'revoked' WHERE id = $1 AND user_id = $2 RETURNING name, masked_key
	`, id, c.UserID).Scan(&name, &masked)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "API key tidak ditemukan.")
		return
	}
	db.AppendActivity(r.Context(), h.Pool, c.UserID, c.Email, "api_key", "API key dicabut", fmt.Sprintf("%s (%s)", name, masked), httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"revoked": true})
}

func (h *AIHandler) Usage(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	rows, err := h.Pool.Query(r.Context(), `
		SELECT id, user_id, user_email, model_id, provider, rotator_key_alias, prompt_tokens, completion_tokens, total_tokens, credit_cost, latency_ms, fallback_used, created_at
		FROM ai_usage_logs WHERE user_id = $1 ORDER BY created_at DESC LIMIT 100
	`, c.UserID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal mengambil log pemakaian AI.")
		return
	}
	defer rows.Close()

	list := make([]AIUsageDTO, 0)
	for rows.Next() {
		var u AIUsageDTO
		var ts time.Time
		if rows.Scan(&u.ID, &u.UserID, &u.UserEmail, &u.ModelID, &u.Provider, &u.RotatorKeyAlias, &u.PromptTokens, &u.CompletionTokens, &u.TotalTokens, &u.CreditCost, &u.LatencyMs, &u.FallbackUsed, &ts) == nil {
			u.CreatedAt = ts.UTC().Format(time.RFC3339)
			list = append(list, u)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, list)
}

func (h *AIHandler) ListSessions(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	rows, err := h.Pool.Query(r.Context(), `
		SELECT id, user_id, title, model_id, updated_at FROM chat_sessions WHERE user_id = $1 ORDER BY updated_at DESC LIMIT 50
	`, c.UserID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memuat sesi chat.")
		return
	}
	defer rows.Close()

	sessions := make([]ChatSessionDTO, 0)
	for rows.Next() {
		var s ChatSessionDTO
		var upd time.Time
		if rows.Scan(&s.ID, &s.UserID, &s.Title, &s.ModelID, &upd) == nil {
			s.UpdatedAt = upd.UTC().Format(time.RFC3339)
			s.Messages = h.loadSessionMessages(r, s.ID)
			sessions = append(sessions, s)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, sessions)
}

func (h *AIHandler) loadSessionMessages(r *http.Request, sessionID string) []ChatMessageDTO {
	rows, err := h.Pool.Query(r.Context(), `
		SELECT id, role, content, model_id, provider, rotator_key_alias, prompt_tokens, completion_tokens, credit_cost, latency_ms, fallback_used, created_at
		FROM chat_messages WHERE session_id = $1 ORDER BY created_at ASC
	`, sessionID)
	if err != nil {
		return []ChatMessageDTO{}
	}
	defer rows.Close()
	out := make([]ChatMessageDTO, 0)
	for rows.Next() {
		var m ChatMessageDTO
		var ts time.Time
		if rows.Scan(&m.ID, &m.Role, &m.Content, &m.ModelID, &m.Provider, &m.RotatorKeyAlias, &m.PromptTokens, &m.CompletionTokens, &m.CreditCost, &m.LatencyMs, &m.FallbackUsed, &ts) == nil {
			m.CreatedAt = ts.UTC().Format(time.RFC3339)
			out = append(out, m)
		}
	}
	return out
}

func (h *AIHandler) CreateSession(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	var body struct {
		ModelID string `json:"modelId"`
	}
	_ = httpx.DecodeJSON(r, &body)
	if body.ModelID == "" {
		body.ModelID = "gemini-2.5-flash-free"
	}
	now := time.Now().UTC()
	id := fmt.Sprintf("chat_%d", now.UnixNano())
	_, err := h.Pool.Exec(r.Context(), `
		INSERT INTO chat_sessions (id, user_id, title, model_id, updated_at)
		VALUES ($1, $2, 'Percakapan baru', $3, $4)
	`, id, c.UserID, body.ModelID, now)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal membuat sesi chat.")
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, ChatSessionDTO{
		ID:        id,
		UserID:    c.UserID,
		Title:     "Percakapan baru",
		ModelID:   body.ModelID,
		UpdatedAt: now.Format(time.RFC3339),
		Messages:  []ChatMessageDTO{},
	})
}

func (h *AIHandler) DeleteSession(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	id := chi.URLParam(r, "id")
	_, _ = h.Pool.Exec(r.Context(), `DELETE FROM chat_sessions WHERE id = $1 AND user_id = $2`, id, c.UserID)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// ChatCompletions serves BOTH the Chat Playground (JWT + sessionId) AND External API callers (kp_live_... or stateless).
func (h *AIHandler) ChatCompletions(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	var body struct {
		SessionID string            `json:"sessionId"`
		ModelID   string            `json:"modelId"`
		Model     string            `json:"model"`
		Content   string            `json:"content"`
		Messages  []rotator.ChatMsg `json:"messages"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload chat tidak valid.")
		return
	}

	modelID := strings.TrimSpace(body.ModelID)
	if modelID == "" {
		modelID = strings.TrimSpace(body.Model)
	}
	if modelID == "" {
		modelID = "gemini-2.5-flash-free"
	}

	row := h.Pool.QueryRow(r.Context(), `
		SELECT id, name, provider, provider_label, upstream_model_id, context_window,
		       input_credit_per_1m, output_credit_per_1m, tier, description,
		       status, allow_playground, allow_external_api, rotation_strategy_override, fallback_provider, archived_at
		FROM ai_models WHERE id = $1
	`, modelID)
	m, err := scanAIModel(row)
	if err != nil || m.ArchivedAt != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_MODEL", "Model AI tidak ditemukan.")
		return
	}

	// Enforce Model Status
	if m.Status == "maintenance" {
		httpx.WriteError(w, http.StatusServiceUnavailable, "MODEL_MAINTENANCE", fmt.Sprintf("Model %s sedang dalam pemeliharaan sementara.", m.Name))
		return
	}
	if m.Status != "active" {
		httpx.WriteError(w, http.StatusServiceUnavailable, "MODEL_DISABLED", fmt.Sprintf("Model %s sedang dinonaktifkan oleh administrator.", m.Name))
		return
	}

	// Enforce Channel Access (Playground vs External API)
	isPlayground := !c.ViaAPIKey && strings.TrimSpace(body.SessionID) != ""
	if isPlayground && !m.AllowPlayground {
		httpx.WriteError(w, http.StatusForbidden, "MODEL_CHANNEL_DISABLED", fmt.Sprintf("Model %s tidak diizinkan untuk Chat Playground.", m.Name))
		return
	}
	if !isPlayground && !m.AllowExternalAPI {
		httpx.WriteError(w, http.StatusForbidden, "MODEL_CHANNEL_DISABLED", fmt.Sprintf("Model %s tidak diizinkan untuk akses External API.", m.Name))
		return
	}

	// Pre-check minimum balance
	var preBal int64
	if err := h.Pool.QueryRow(r.Context(), `SELECT balance FROM users WHERE id = $1`, c.UserID).Scan(&preBal); err != nil || preBal < 5 {
		httpx.WriteError(w, http.StatusPaymentRequired, "INSUFFICIENT_BALANCE", "INSUFFICIENT_BALANCE")
		return
	}

	msgs := body.Messages
	if len(msgs) == 0 && strings.TrimSpace(body.Content) != "" {
		if body.SessionID != "" {
			for _, old := range h.loadSessionMessages(r, body.SessionID) {
				msgs = append(msgs, rotator.ChatMsg{Role: old.Role, Content: old.Content})
			}
		}
		msgs = append(msgs, rotator.ChatMsg{Role: "user", Content: strings.TrimSpace(body.Content)})
	}
	if len(msgs) == 0 {
		httpx.WriteError(w, http.StatusBadRequest, "EMPTY_PROMPT", "Pesan tidak boleh kosong.")
		return
	}

	stratOverride := ""
	if m.RotationStrategyOverride != nil {
		stratOverride = *m.RotationStrategyOverride
	}
	fbProvider := ""
	if m.FallbackProvider != nil {
		fbProvider = *m.FallbackProvider
	}

	result, err := h.Rotator.Complete(r.Context(), rotator.CompleteOptions{
		RequestedProvider: m.Provider,
		UpstreamModelID:   m.UpstreamModelID,
		DisplayModelName:  m.Name,
		StrategyOverride:  stratOverride,
		FallbackProvider:  fbProvider,
		Messages:          msgs,
	})
	if err != nil {
		httpx.WriteError(w, http.StatusBadGateway, "UPSTREAM_ERROR", err.Error())
		return
	}

	computed := int64(math.Ceil(
		(float64(result.PromptTokens)/1_000_000.0)*float64(m.InputCreditPer1M) +
			(float64(result.CompletionTokens)/1_000_000.0)*float64(m.OutputCreditPer1M),
	))
	creditCost := computed
	if creditCost < 15 {
		creditCost = 15
	}

	tx, err := h.Pool.Begin(r.Context())
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memproses transaksi kredit.")
		return
	}
	defer tx.Rollback(r.Context())

	var balance int64
	if err := tx.QueryRow(r.Context(), `SELECT balance FROM users WHERE id = $1 FOR UPDATE`, c.UserID).Scan(&balance); err != nil {
		httpx.WriteError(w, http.StatusNotFound, "USER_NOT_FOUND", "Akun tidak ditemukan.")
		return
	}
	if balance < creditCost {
		httpx.WriteError(w, http.StatusPaymentRequired, "INSUFFICIENT_BALANCE", "INSUFFICIENT_BALANCE")
		return
	}

	balance -= creditCost
	_, _ = tx.Exec(r.Context(), `UPDATE users SET balance = $1, last_active_at = NOW() WHERE id = $2`, balance, c.UserID)

	now := time.Now().UTC()
	usageID := fmt.Sprintf("usg_%d", now.UnixNano())
	totalTokens := result.PromptTokens + result.CompletionTokens
	_, _ = tx.Exec(r.Context(), `
		INSERT INTO ai_usage_logs (id, user_id, user_email, model_id, provider, rotator_key_alias, prompt_tokens, completion_tokens, total_tokens, credit_cost, latency_ms, fallback_used, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
	`, usageID, c.UserID, c.Email, m.ID, result.Selection.SelectedProvider, result.Selection.Key.Alias, result.PromptTokens, result.CompletionTokens, totalTokens, creditCost, int(result.LatencyMs), result.Selection.FallbackUsed, now)

	_, _ = tx.Exec(r.Context(), `
		INSERT INTO transactions (id, user_id, user_email, description, type, amount, balance_after, reference_id, created_at)
		VALUES ($1, $2, $3, $4, 'ai_usage', $5, $6, $7, $8)
	`, fmt.Sprintf("trx_%d", now.UnixNano()), c.UserID, c.Email, "Pemakaian AI — "+m.Name, -creditCost, balance, usageID, now)

	sessionID := body.SessionID
	userContent := strings.TrimSpace(body.Content)
	if sessionID != "" && userContent != "" {
		title := userContent
		if len(title) > 46 {
			title = title[:46]
		}
		assistantMsgID := fmt.Sprintf("msg_a_%d", now.UnixNano()+1)
		_, _ = tx.Exec(r.Context(), `
			INSERT INTO chat_sessions (id, user_id, title, model_id, updated_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (id) DO UPDATE SET
				title = CASE WHEN chat_sessions.title = 'Percakapan baru' THEN EXCLUDED.title ELSE chat_sessions.title END,
				model_id = EXCLUDED.model_id,
				updated_at = EXCLUDED.updated_at
		`, sessionID, c.UserID, title, m.ID, now)

		_, _ = tx.Exec(r.Context(), `
			INSERT INTO chat_messages (id, session_id, role, content, created_at)
			VALUES ($1, $2, 'user', $3, $4)
		`, fmt.Sprintf("msg_u_%d", now.UnixNano()), sessionID, userContent, now)

		_, _ = tx.Exec(r.Context(), `
			INSERT INTO chat_messages (id, session_id, role, content, model_id, provider, rotator_key_alias, prompt_tokens, completion_tokens, credit_cost, latency_ms, fallback_used, created_at)
			VALUES ($1, $2, 'assistant', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		`, assistantMsgID, sessionID, result.Text, m.ID, result.Selection.SelectedProvider, result.Selection.Key.Alias, result.PromptTokens, result.CompletionTokens, creditCost, int(result.LatencyMs), result.Selection.FallbackUsed, now.Add(time.Millisecond))
	}

	if err := tx.Commit(r.Context()); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal menyimpan hasil chat.")
		return
	}

	if sessionID != "" && userContent != "" {
		var sessTitle string
		_ = h.Pool.QueryRow(r.Context(), `SELECT title FROM chat_sessions WHERE id = $1`, sessionID).Scan(&sessTitle)
		lat := int(result.LatencyMs)
		assistantMsg := ChatMessageDTO{
			ID:               fmt.Sprintf("msg_a_%d", now.UnixNano()+1),
			Role:             "assistant",
			Content:          result.Text,
			CreatedAt:        now.Format(time.RFC3339),
			ModelID:          &m.ID,
			PromptTokens:     &result.PromptTokens,
			CompletionTokens: &result.CompletionTokens,
			CreditCost:       &creditCost,
			LatencyMs:        &lat,
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"session": ChatSessionDTO{
				ID:        sessionID,
				UserID:    c.UserID,
				Title:     sessTitle,
				ModelID:   m.ID,
				UpdatedAt: now.Format(time.RFC3339),
				Messages:  h.loadSessionMessages(r, sessionID),
			},
			"assistantMessage": assistantMsg,
			"newBalance":       balance,
		})
		return
	}

	httpx.WriteRawJSON(w, http.StatusOK, map[string]any{
		"id":      usageID,
		"object":  "chat.completion",
		"created": now.Unix(),
		"model":   m.ID,
		"choices": []map[string]any{
			{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": result.Text,
				},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     result.PromptTokens,
			"completion_tokens": result.CompletionTokens,
			"total_tokens":      totalTokens,
			"credit_cost":       creditCost,
		},
	})
}

type aiModelScanner interface {
	Scan(dest ...any) error
}

func scanAIModel(s aiModelScanner) (AIModelDTO, error) {
	var m AIModelDTO
	var archivedAt *time.Time
	err := s.Scan(
		&m.ID, &m.Name, &m.Provider, &m.ProviderLabel, &m.UpstreamModelID, &m.ContextWindow,
		&m.InputCreditPer1M, &m.OutputCreditPer1M, &m.Tier, &m.Description,
		&m.Status, &m.AllowPlayground, &m.AllowExternalAPI, &m.RotationStrategyOverride, &m.FallbackProvider, &archivedAt,
	)
	if err != nil {
		return m, err
	}
	if archivedAt != nil {
		str := archivedAt.UTC().Format(time.RFC3339)
		m.ArchivedAt = &str
	}
	return m, nil
}
