package handlers

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"kumopod-backend/internal/auth"
	"kumopod-backend/internal/db"
	"kumopod-backend/internal/httpx"
	"kumopod-backend/internal/rotator"
)

type AIProviderDTO struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	AdapterType  string `json:"adapterType"`
	BaseURL      string `json:"baseUrl"`
	EnvVarPrefix string `json:"envVarPrefix"`
	Status       string `json:"status"`
	IsBuiltin    bool   `json:"isBuiltin"`
	CreatedAt    string `json:"createdAt"`
}

var idSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,62}$`)

func SyncProvidersToRotator(ctx context.Context, pool *pgxpool.Pool, rot *rotator.Engine) error {
	rows, err := pool.Query(ctx, `
		SELECT id, name, adapter_type, base_url, env_var_prefix, status
		FROM ai_providers ORDER BY is_builtin DESC, id ASC
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var specs []rotator.ProviderSpec
	for rows.Next() {
		var s rotator.ProviderSpec
		if rows.Scan(&s.ID, &s.Name, &s.AdapterType, &s.BaseURL, &s.EnvVarPrefix, &s.Status) == nil {
			specs = append(specs, s)
		}
	}
	if len(specs) > 0 {
		rot.SetProviders(specs)
	}
	return nil
}

// --- Providers CRUD ---

func (h *AdminHandler) ListProviders(w http.ResponseWriter, r *http.Request) {
	rows, err := h.Pool.Query(r.Context(), `
		SELECT id, name, adapter_type, base_url, env_var_prefix, status, is_builtin, created_at
		FROM ai_providers ORDER BY is_builtin DESC, id ASC
	`)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memuat daftar provider.")
		return
	}
	defer rows.Close()

	list := make([]AIProviderDTO, 0)
	for rows.Next() {
		var p AIProviderDTO
		var ts time.Time
		if rows.Scan(&p.ID, &p.Name, &p.AdapterType, &p.BaseURL, &p.EnvVarPrefix, &p.Status, &p.IsBuiltin, &ts) == nil {
			p.CreatedAt = ts.UTC().Format(time.RFC3339)
			list = append(list, p)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, list)
}

func (h *AdminHandler) CreateProvider(w http.ResponseWriter, r *http.Request) {
	admin := auth.GetClaims(r.Context())
	var body struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		AdapterType  string `json:"adapterType"`
		BaseURL      string `json:"baseUrl"`
		EnvVarPrefix string `json:"envVarPrefix"`
		Status       string `json:"status"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload provider tidak valid.")
		return
	}

	id := strings.ToLower(strings.TrimSpace(body.ID))
	name := strings.TrimSpace(body.Name)
	adapter := strings.TrimSpace(body.AdapterType)
	if adapter != "gemini" && adapter != "openai_compat" {
		adapter = "openai_compat"
	}
	status := strings.TrimSpace(body.Status)
	if status != "active" && status != "disabled" {
		status = "active"
	}
	if !idSlugRe.MatchString(id) || len(name) < 2 {
		httpx.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "ID slug provider (huruf kecil/angka/strip) dan nama wajib diisi.")
		return
	}
	baseURL := strings.TrimSpace(body.BaseURL)
	if baseURL == "" {
		httpx.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "Base URL provider wajib diisi.")
		return
	}
	envPrefix := strings.ToUpper(strings.TrimSpace(body.EnvVarPrefix))
	if envPrefix == "" {
		envPrefix = strings.ToUpper(strings.ReplaceAll(id, "-", "_")) + "_API_KEY"
	}

	var p AIProviderDTO
	var ts time.Time
	err := h.Pool.QueryRow(r.Context(), `
		INSERT INTO ai_providers (id, name, adapter_type, base_url, env_var_prefix, status, is_builtin)
		VALUES ($1, $2, $3, $4, $5, $6, FALSE)
		RETURNING id, name, adapter_type, base_url, env_var_prefix, status, is_builtin, created_at
	`, id, name, adapter, baseURL, envPrefix, status).Scan(
		&p.ID, &p.Name, &p.AdapterType, &p.BaseURL, &p.EnvVarPrefix, &p.Status, &p.IsBuiltin, &ts,
	)
	if err != nil {
		httpx.WriteError(w, http.StatusConflict, "PROVIDER_EXISTS", fmt.Sprintf("Provider %q sudah ada.", id))
		return
	}
	p.CreatedAt = ts.UTC().Format(time.RFC3339)

	h.Rotator.UpsertProvider(rotator.ProviderSpec{
		ID: p.ID, Name: p.Name, AdapterType: p.AdapterType, BaseURL: p.BaseURL, EnvVarPrefix: p.EnvVarPrefix, Status: p.Status,
	})
	db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Tambah provider AI", fmt.Sprintf("%s (%s)", p.Name, p.BaseURL), httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusCreated, p)
}

func (h *AdminHandler) UpdateProvider(w http.ResponseWriter, r *http.Request) {
	admin := auth.GetClaims(r.Context())
	id := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "id")))
	var body struct {
		Name         string `json:"name"`
		AdapterType  string `json:"adapterType"`
		BaseURL      string `json:"baseUrl"`
		EnvVarPrefix string `json:"envVarPrefix"`
		Status       string `json:"status"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload provider tidak valid.")
		return
	}
	if body.AdapterType != "gemini" && body.AdapterType != "openai_compat" {
		body.AdapterType = "openai_compat"
	}
	if body.Status != "active" && body.Status != "disabled" {
		body.Status = "active"
	}

	var p AIProviderDTO
	var ts time.Time
	err := h.Pool.QueryRow(r.Context(), `
		UPDATE ai_providers
		SET name = $1, adapter_type = $2, base_url = $3, env_var_prefix = $4, status = $5
		WHERE id = $6
		RETURNING id, name, adapter_type, base_url, env_var_prefix, status, is_builtin, created_at
	`, strings.TrimSpace(body.Name), body.AdapterType, strings.TrimSpace(body.BaseURL), strings.ToUpper(strings.TrimSpace(body.EnvVarPrefix)), body.Status, id).Scan(
		&p.ID, &p.Name, &p.AdapterType, &p.BaseURL, &p.EnvVarPrefix, &p.Status, &p.IsBuiltin, &ts,
	)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Provider tidak ditemukan.")
		return
	}
	p.CreatedAt = ts.UTC().Format(time.RFC3339)

	// Keep provider_label in ai_models synchronized
	_, _ = h.Pool.Exec(r.Context(), `UPDATE ai_models SET provider_label = $1 WHERE provider = $2`, p.Name, p.ID)
	h.Rotator.UpsertProvider(rotator.ProviderSpec{
		ID: p.ID, Name: p.Name, AdapterType: p.AdapterType, BaseURL: p.BaseURL, EnvVarPrefix: p.EnvVarPrefix, Status: p.Status,
	})
	db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Perbarui provider AI", fmt.Sprintf("%s (%s, status=%s)", p.Name, p.BaseURL, p.Status), httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, p)
}

func (h *AdminHandler) DeleteProvider(w http.ResponseWriter, r *http.Request) {
	admin := auth.GetClaims(r.Context())
	id := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "id")))

	var isBuiltin bool
	if err := h.Pool.QueryRow(r.Context(), `SELECT is_builtin FROM ai_providers WHERE id = $1`, id).Scan(&isBuiltin); err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Provider tidak ditemukan.")
		return
	}
	if isBuiltin {
		httpx.WriteError(w, http.StatusBadRequest, "BUILTIN_PROTECTED", "Provider bawaan tidak bisa dihapus; ubah statusnya menjadi nonaktif jika tidak digunakan.")
		return
	}

	var activeModels int
	_ = h.Pool.QueryRow(r.Context(), `SELECT COUNT(*) FROM ai_models WHERE provider = $1 AND archived_at IS NULL`, id).Scan(&activeModels)
	if activeModels > 0 {
		httpx.WriteError(w, http.StatusConflict, "PROVIDER_IN_USE", fmt.Sprintf("Provider masih dipakai oleh %d model aktif. Pindahkan atau hapus model tersebut terlebih dahulu.", activeModels))
		return
	}

	_, _ = h.Pool.Exec(r.Context(), `DELETE FROM ai_providers WHERE id = $1`, id)
	h.Rotator.RemoveProvider(id)
	db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Hapus provider AI", "Menghapus provider "+id, httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// --- Models & Routing CRUD ---

func (h *AdminHandler) ListModels(w http.ResponseWriter, r *http.Request) {
	includeArchived := r.URL.Query().Get("includeArchived") == "true"
	query := `
		SELECT id, name, provider, provider_label, upstream_model_id, context_window,
		       input_credit_per_1m, output_credit_per_1m, tier, description,
		       status, allow_playground, allow_external_api, rotation_strategy_override, fallback_provider, archived_at
		FROM ai_models
	`
	if !includeArchived {
		query += ` WHERE archived_at IS NULL`
	}
	query += ` ORDER BY archived_at NULLS FIRST, id ASC`

	rows, err := h.Pool.Query(r.Context(), query)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memuat daftar model.")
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

func (h *AdminHandler) CreateModel(w http.ResponseWriter, r *http.Request) {
	admin := auth.GetClaims(r.Context())
	var body struct {
		ID                       string  `json:"id"`
		Name                     string  `json:"name"`
		Provider                 string  `json:"provider"`
		UpstreamModelID          string  `json:"upstreamModelId"`
		ContextWindow            int     `json:"contextWindow"`
		InputCreditPer1M         int64   `json:"inputCreditPer1M"`
		OutputCreditPer1M        int64   `json:"outputCreditPer1M"`
		Description              string  `json:"description"`
		Status                   string  `json:"status"`
		AllowPlayground          bool    `json:"allowPlayground"`
		AllowExternalAPI         bool    `json:"allowExternalApi"`
		RotationStrategyOverride *string `json:"rotationStrategyOverride"`
		FallbackProvider         *string `json:"fallbackProvider"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload model tidak valid.")
		return
	}

	id := strings.ToLower(strings.TrimSpace(body.ID))
	name := strings.TrimSpace(body.Name)
	provider := strings.ToLower(strings.TrimSpace(body.Provider))
	upstream := strings.TrimSpace(body.UpstreamModelID)
	if !idSlugRe.MatchString(id) || len(name) < 2 || upstream == "" {
		httpx.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "Model ID (slug), nama, dan upstream model ID wajib valid.")
		return
	}

	var providerLabel string
	if err := h.Pool.QueryRow(r.Context(), `SELECT name FROM ai_providers WHERE id = $1`, provider).Scan(&providerLabel); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_PROVIDER", fmt.Sprintf("Provider %q tidak ditemukan.", provider))
		return
	}

	if body.ContextWindow <= 0 {
		body.ContextWindow = 128000
	}
	status := normalizeModelStatus(body.Status)
	strat := normalizeOptionalStrategy(body.RotationStrategyOverride)
	fb := normalizeOptionalString(body.FallbackProvider)

	row := h.Pool.QueryRow(r.Context(), `
		INSERT INTO ai_models (
			id, name, provider, provider_label, upstream_model_id, context_window,
			input_credit_per_1m, output_credit_per_1m, tier, description,
			status, allow_playground, allow_external_api, rotation_strategy_override, fallback_provider
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'free_pool', $9, $10, $11, $12, $13::text, $14::text)
		RETURNING id, name, provider, provider_label, upstream_model_id, context_window,
		          input_credit_per_1m, output_credit_per_1m, tier, description,
		          status, allow_playground, allow_external_api, rotation_strategy_override, fallback_provider, archived_at
	`, id, name, provider, providerLabel, upstream, body.ContextWindow,
		body.InputCreditPer1M, body.OutputCreditPer1M, strings.TrimSpace(body.Description),
		status, body.AllowPlayground, body.AllowExternalAPI, strat, fb)

	m, err := scanAIModel(row)
	if err != nil {
		httpx.WriteError(w, http.StatusConflict, "MODEL_EXISTS", fmt.Sprintf("Model ID %q sudah digunakan.", id))
		return
	}
	db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Tambah model AI", fmt.Sprintf("%s (%s -> %s)", m.Name, m.Provider, m.UpstreamModelID), httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusCreated, m)
}

func (h *AdminHandler) UpdateModel(w http.ResponseWriter, r *http.Request) {
	admin := auth.GetClaims(r.Context())
	id := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "id")))
	var body struct {
		Name                     string  `json:"name"`
		Provider                 string  `json:"provider"`
		UpstreamModelID          string  `json:"upstreamModelId"`
		ContextWindow            int     `json:"contextWindow"`
		InputCreditPer1M         int64   `json:"inputCreditPer1M"`
		OutputCreditPer1M        int64   `json:"outputCreditPer1M"`
		Description              string  `json:"description"`
		Status                   string  `json:"status"`
		AllowPlayground          bool    `json:"allowPlayground"`
		AllowExternalAPI         bool    `json:"allowExternalApi"`
		RotationStrategyOverride *string `json:"rotationStrategyOverride"`
		FallbackProvider         *string `json:"fallbackProvider"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload model tidak valid.")
		return
	}

	provider := strings.ToLower(strings.TrimSpace(body.Provider))
	var providerLabel string
	if err := h.Pool.QueryRow(r.Context(), `SELECT name FROM ai_providers WHERE id = $1`, provider).Scan(&providerLabel); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_PROVIDER", fmt.Sprintf("Provider %q tidak ditemukan.", provider))
		return
	}

	status := normalizeModelStatus(body.Status)
	strat := normalizeOptionalStrategy(body.RotationStrategyOverride)
	fb := normalizeOptionalString(body.FallbackProvider)

	row := h.Pool.QueryRow(r.Context(), `
		UPDATE ai_models
		SET name = $1,
		    provider = $2,
		    provider_label = $3,
		    upstream_model_id = $4,
		    context_window = $5,
		    input_credit_per_1m = $6,
		    output_credit_per_1m = $7,
		    description = $8,
		    status = $9,
		    allow_playground = $10,
		    allow_external_api = $11,
		    rotation_strategy_override = $12::text,
		    fallback_provider = $13::text,
		    archived_at = NULL
		WHERE id = $14
		RETURNING id, name, provider, provider_label, upstream_model_id, context_window,
		          input_credit_per_1m, output_credit_per_1m, tier, description,
		          status, allow_playground, allow_external_api, rotation_strategy_override, fallback_provider, archived_at
	`, strings.TrimSpace(body.Name), provider, providerLabel, strings.TrimSpace(body.UpstreamModelID),
		body.ContextWindow, body.InputCreditPer1M, body.OutputCreditPer1M, strings.TrimSpace(body.Description),
		status, body.AllowPlayground, body.AllowExternalAPI, strat, fb, id)

	m, err := scanAIModel(row)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Model tidak ditemukan.")
		return
	}
	db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Perbarui model & routing", fmt.Sprintf("%s (status=%s, playground=%v, api=%v)", m.Name, m.Status, m.AllowPlayground, m.AllowExternalAPI), httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, m)
}

func (h *AdminHandler) DeleteModel(w http.ResponseWriter, r *http.Request) {
	admin := auth.GetClaims(r.Context())
	id := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "id")))

	var usageCount int
	_ = h.Pool.QueryRow(r.Context(), `SELECT COUNT(*) FROM ai_usage_logs WHERE model_id = $1`, id).Scan(&usageCount)

	if usageCount > 0 {
		// Soft-archive to preserve historical billing & usage logs (Option 4A)
		tag, err := h.Pool.Exec(r.Context(), `
			UPDATE ai_models SET status = 'disabled', allow_playground = FALSE, allow_external_api = FALSE, archived_at = NOW()
			WHERE id = $1
		`, id)
		if err != nil || tag.RowsAffected() == 0 {
			httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Model tidak ditemukan.")
			return
		}
		db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Arsipkan model AI", fmt.Sprintf("Model %s diarsipkan karena memiliki %d log pemakaian", id, usageCount), httpx.ClientIP(r))
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"deleted": false, "archived": true})
		return
	}

	tag, err := h.Pool.Exec(r.Context(), `DELETE FROM ai_models WHERE id = $1`, id)
	if err != nil || tag.RowsAffected() == 0 {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Model tidak ditemukan.")
		return
	}
	db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Hapus model AI", "Menghapus model "+id, httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "archived": false})
}

func normalizeModelStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "disabled", "maintenance":
		return strings.ToLower(strings.TrimSpace(s))
	default:
		return "active"
	}
}

func normalizeOptionalStrategy(s *string) *string {
	if s == nil {
		return nil
	}
	v := strings.ToLower(strings.TrimSpace(*s))
	if v == "round_robin" || v == "least_used" || v == "failover" {
		return &v
	}
	return nil
}

func normalizeOptionalString(s *string) *string {
	if s == nil {
		return nil
	}
	v := strings.ToLower(strings.TrimSpace(*s))
	if v == "" {
		return nil
	}
	return &v
}
