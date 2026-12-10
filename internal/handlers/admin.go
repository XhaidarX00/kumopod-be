package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"kumopod-backend/internal/auth"
	"kumopod-backend/internal/db"
	"kumopod-backend/internal/httpx"
	"kumopod-backend/internal/pods"
	"kumopod-backend/internal/rotator"
)

type AdminHandler struct {
	Pool         *pgxpool.Pool
	Redis        *redis.Client
	Rotator      *rotator.Engine
	Orchestrator *pods.Orchestrator
}

func (h *AdminHandler) Overview(w http.ResponseWriter, r *http.Request) {
	var totalUsers, activeUsers, suspendedUsers int
	var totalCredits int64
	_ = h.Pool.QueryRow(r.Context(), `
		SELECT
			COUNT(*) FILTER (WHERE role = 'user'),
			COUNT(*) FILTER (WHERE role = 'user' AND status = 'active'),
			COUNT(*) FILTER (WHERE role = 'user' AND status = 'suspended'),
			COALESCE(SUM(balance) FILTER (WHERE role = 'user'), 0)
		FROM users
	`).Scan(&totalUsers, &activeUsers, &suspendedUsers, &totalCredits)

	var totalPods, runningPods int
	_ = h.Pool.QueryRow(r.Context(), `
		SELECT COUNT(*), COUNT(*) FILTER (WHERE status IN ('running', 'provisioning')) FROM pods
	`).Scan(&totalPods, &runningPods)

	var totalAiReq int
	var totalAiTokens int64
	_ = h.Pool.QueryRow(r.Context(), `
		SELECT COUNT(*), COALESCE(SUM(total_tokens), 0) FROM ai_usage_logs
	`).Scan(&totalAiReq, &totalAiTokens)

	recentLogs := h.queryAuditLogs(r, 8)
	recentTopups := h.queryTopups(r, 6)

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"totalUsers":              totalUsers,
		"activeUsers":             activeUsers,
		"suspendedUsers":          suspendedUsers,
		"totalCreditsCirculating": totalCredits,
		"totalPods":               totalPods,
		"runningPods":             runningPods,
		"totalAiRequests":         totalAiReq,
		"totalAiTokens":           totalAiTokens,
		"recentLogs":              recentLogs,
		"recentTopups":            recentTopups,
	})
}

func (h *AdminHandler) Users(w http.ResponseWriter, r *http.Request) {
	rows, err := h.Pool.Query(r.Context(), `
		SELECT u.id, u.name, u.email, u.role, u.status, u.email_verified, u.company, u.website,
		       u.billing_address, u.phone, u.created_at, u.balance, u.last_active_at,
		       (SELECT COUNT(*) FROM pods p WHERE p.user_id = u.id) AS pods_count,
		       (SELECT COUNT(*) FROM pods p WHERE p.user_id = u.id AND p.status IN ('running', 'provisioning')) AS active_pods,
		       (SELECT COUNT(*) FROM ai_usage_logs a WHERE a.user_id = u.id) AS ai_req
		FROM users u
		ORDER BY u.created_at DESC
	`)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal mengambil daftar user.")
		return
	}
	defer rows.Close()

	list := make([]map[string]any, 0)
	for rows.Next() {
		var u UserDTO
		var created, lastActive time.Time
		var balance int64
		var podsCount, activePods, aiReq int
		if rows.Scan(
			&u.ID, &u.Name, &u.Email, &u.Role, &u.Status, &u.EmailVerified,
			&u.Company, &u.Website, &u.BillingAddress, &u.Phone, &created, &balance, &lastActive,
			&podsCount, &activePods, &aiReq,
		) == nil {
			list = append(list, map[string]any{
				"id":              u.ID,
				"name":            u.Name,
				"email":           u.Email,
				"role":            u.Role,
				"status":          u.Status,
				"emailVerified":   u.EmailVerified,
				"company":         u.Company,
				"website":         u.Website,
				"billingAddress":  u.BillingAddress,
				"phone":           u.Phone,
				"createdAt":       created.UTC().Format(time.RFC3339),
				"balance":         balance,
				"podsCount":       podsCount,
				"activePodsCount": activePods,
				"totalAiRequests": aiReq,
				"lastActiveAt":    lastActive.UTC().Format(time.RFC3339),
			})
		}
	}
	httpx.WriteJSON(w, http.StatusOK, list)
}

func (h *AdminHandler) AdjustUserBalance(w http.ResponseWriter, r *http.Request) {
	admin := auth.GetClaims(r.Context())
	targetID := chi.URLParam(r, "id")
	var body struct {
		Delta  int64  `json:"delta"`
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil || body.Delta == 0 {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_DELTA", "Nominal penyesuaian saldo tidak boleh nol.")
		return
	}

	tx, err := h.Pool.Begin(r.Context())
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memulai transaksi.")
		return
	}
	defer tx.Rollback(r.Context())

	var email string
	var bal int64
	if err := tx.QueryRow(r.Context(), `SELECT email, balance FROM users WHERE id = $1 FOR UPDATE`, targetID).Scan(&email, &bal); err != nil {
		httpx.WriteError(w, http.StatusNotFound, "USER_NOT_FOUND", "Pengguna tidak ditemukan.")
		return
	}

	nextBal := bal + body.Delta
	if nextBal < 0 {
		nextBal = 0
	}
	actualDelta := nextBal - bal
	_, _ = tx.Exec(r.Context(), `UPDATE users SET balance = $1 WHERE id = $2`, nextBal, targetID)
	now := time.Now().UTC()
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		reason = "Manual adjustment"
	}
	_, _ = tx.Exec(r.Context(), `
		INSERT INTO transactions (id, user_id, user_email, description, type, amount, balance_after, reference_id, created_at)
		VALUES ($1, $2, $3, $4, 'admin_adjust', $5, $6, $7, $8)
	`, fmt.Sprintf("trx_adm_%d", now.UnixNano()), targetID, email, "Penyesuaian Admin: "+reason, actualDelta, nextBal, fmt.Sprintf("ADM-%d", now.Unix()%1000000), now)

	if err := tx.Commit(r.Context()); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal menyimpan penyesuaian saldo.")
		return
	}
	db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Penyesuaian saldo user", fmt.Sprintf("%s: %+d (%s)", email, actualDelta, reason), httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"balance": nextBal})
}

func (h *AdminHandler) UpdateUserStatus(w http.ResponseWriter, r *http.Request) {
	admin := auth.GetClaims(r.Context())
	targetID := chi.URLParam(r, "id")
	var body struct {
		Status string `json:"status"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil || (body.Status != "active" && body.Status != "suspended") {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_STATUS", "Status harus active atau suspended.")
		return
	}
	var email, role string
	if err := h.Pool.QueryRow(r.Context(), `SELECT email, role FROM users WHERE id = $1`, targetID).Scan(&email, &role); err != nil {
		httpx.WriteError(w, http.StatusNotFound, "USER_NOT_FOUND", "Pengguna tidak ditemukan.")
		return
	}
	if role == "admin" {
		httpx.WriteError(w, http.StatusForbidden, "PROTECTED_ROLE", "Status akun operator tidak dapat diubah.")
		return
	}
	_, _ = h.Pool.Exec(r.Context(), `UPDATE users SET status = $1 WHERE id = $2`, body.Status, targetID)
	auth.InvalidateUserStatusCache(r.Context(), h.Redis, targetID)
	db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Ubah status user", fmt.Sprintf("%s -> %s", email, body.Status), httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": body.Status})
}

func (h *AdminHandler) GlobalPods(w http.ResponseWriter, r *http.Request) {
	rows, err := h.Pool.Query(r.Context(), `
		SELECT p.id, p.user_id, u.email, p.name, p.image, p.tag, p.port, p.plan_id, p.plan_name, p.price_per_month,
		       p.status, p.url, p.auto_renew, p.env_json, p.logs_json, p.created_at, p.expires_at
		FROM pods p JOIN users u ON u.id = p.user_id
		ORDER BY p.created_at DESC
	`)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal mengambil Pods global.")
		return
	}
	defer rows.Close()
	list := make([]PodDTO, 0)
	for rows.Next() {
		if p, err := scanPod(rows); err == nil {
			list = append(list, p)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, list)
}

func (h *AdminHandler) PodAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		admin := auth.GetClaims(r.Context())
		id := chi.URLParam(r, "id")
		var containerID, name, ownerEmail string
		var logsRaw []byte
		err := h.Pool.QueryRow(r.Context(), `
			SELECT p.docker_container_id, p.name, u.email, p.logs_json
			FROM pods p JOIN users u ON u.id = p.user_id WHERE p.id = $1
		`, id).Scan(&containerID, &name, &ownerEmail, &logsRaw)
		if err != nil {
			httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Pod tidak ditemukan.")
			return
		}
		h.Orchestrator.Action(r.Context(), containerID, action)
		var logs []string
		_ = json.Unmarshal(logsRaw, &logs)
		nextStatus := "running"
		if action == "stop" {
			nextStatus = "stopped"
		}
		logs = append(logs, fmt.Sprintf("[%s] Operator (%s) executed %s.", time.Now().Format("15:04:05"), admin.Email, action))
		updatedLogs, _ := json.Marshal(logs)
		_, _ = h.Pool.Exec(r.Context(), `UPDATE pods SET status = $1, logs_json = $2::jsonb WHERE id = $3`, nextStatus, string(updatedLogs), id)
		db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Admin Pod "+action, fmt.Sprintf("%s milik %s", name, ownerEmail), httpx.ClientIP(r))

		row := h.Pool.QueryRow(r.Context(), `
			SELECT p.id, p.user_id, u.email, p.name, p.image, p.tag, p.port, p.plan_id, p.plan_name, p.price_per_month,
			       p.status, p.url, p.auto_renew, p.env_json, p.logs_json, p.created_at, p.expires_at
			FROM pods p JOIN users u ON u.id = p.user_id WHERE p.id = $1
		`, id)
		p, _ := scanPod(row)
		httpx.WriteJSON(w, http.StatusOK, p)
	}
}

func (h *AdminHandler) DeletePod(w http.ResponseWriter, r *http.Request) {
	admin := auth.GetClaims(r.Context())
	id := chi.URLParam(r, "id")
	var containerID, name string
	err := h.Pool.QueryRow(r.Context(), `DELETE FROM pods WHERE id = $1 RETURNING docker_container_id, name`, id).Scan(&containerID, &name)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Pod tidak ditemukan.")
		return
	}
	h.Orchestrator.Remove(r.Context(), containerID)
	db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Admin hapus Pod", "Menghapus pod "+name, httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (h *AdminHandler) GlobalBilling(w http.ResponseWriter, r *http.Request) {
	trxRows, _ := h.Pool.Query(r.Context(), `
		SELECT id, user_id, user_email, description, type, amount, balance_after, reference_id, created_at
		FROM transactions ORDER BY created_at DESC LIMIT 100
	`)
	trxs := make([]TransactionDTO, 0)
	if trxRows != nil {
		defer trxRows.Close()
		for trxRows.Next() {
			var t TransactionDTO
			var ts time.Time
			if trxRows.Scan(&t.ID, &t.UserID, &t.UserEmail, &t.Description, &t.Type, &t.Amount, &t.BalanceAfter, &t.ReferenceID, &ts) == nil {
				t.CreatedAt = ts.UTC().Format(time.RFC3339)
				trxs = append(trxs, t)
			}
		}
	}

	vRows, _ := h.Pool.Query(r.Context(), `
		SELECT id, code, credits, active, max_uses, used_count, created_at FROM vouchers ORDER BY created_at DESC
	`)
	vouchers := make([]map[string]any, 0)
	if vRows != nil {
		defer vRows.Close()
		for vRows.Next() {
			var id, code string
			var credits int64
			var active bool
			var maxUses, usedCount int
			var ts time.Time
			if vRows.Scan(&id, &code, &credits, &active, &maxUses, &usedCount, &ts) == nil {
				vouchers = append(vouchers, map[string]any{
					"id":        id,
					"code":      code,
					"credits":   credits,
					"active":    active,
					"maxUses":   maxUses,
					"usedCount": usedCount,
					"createdAt": ts.UTC().Format(time.RFC3339),
				})
			}
		}
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"transactions": trxs,
		"topups":       h.queryTopups(r, 100),
		"vouchers":     vouchers,
	})
}

func (h *AdminHandler) CreateVoucher(w http.ResponseWriter, r *http.Request) {
	admin := auth.GetClaims(r.Context())
	var body struct {
		Code    string `json:"code"`
		Credits int64  `json:"credits"`
		MaxUses int    `json:"maxUses"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload voucher tidak valid.")
		return
	}
	code := strings.ToUpper(strings.TrimSpace(body.Code))
	if len(code) < 4 || body.Credits < 1000 {
		httpx.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "Kode minimal 4 karakter dan kredit minimal 1.000.")
		return
	}
	if body.MaxUses <= 0 {
		body.MaxUses = 100
	}
	now := time.Now().UTC()
	id := fmt.Sprintf("vch_%d", now.UnixNano())
	_, err := h.Pool.Exec(r.Context(), `
		INSERT INTO vouchers (id, code, credits, active, max_uses, used_count, created_at)
		VALUES ($1, $2, $3, TRUE, $4, 0, $5)
	`, id, code, body.Credits, body.MaxUses, now)
	if err != nil {
		httpx.WriteError(w, http.StatusConflict, "VOUCHER_EXISTS", "Kode voucher sudah digunakan.")
		return
	}
	db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Buat voucher", fmt.Sprintf("%s (%d kredit)", code, body.Credits), httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{
		"id":        id,
		"code":      code,
		"credits":   body.Credits,
		"active":    true,
		"maxUses":   body.MaxUses,
		"usedCount": 0,
		"createdAt": now.Format(time.RFC3339),
	})
}

func (h *AdminHandler) ToggleVoucher(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var vID, code string
	var credits int64
	var active bool
	var maxUses, usedCount int
	var ts time.Time
	err := h.Pool.QueryRow(r.Context(), `
		UPDATE vouchers SET active = NOT active WHERE id = $1
		RETURNING id, code, credits, active, max_uses, used_count, created_at
	`, id).Scan(&vID, &code, &credits, &active, &maxUses, &usedCount, &ts)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Voucher tidak ditemukan.")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"id":        vID,
		"code":      code,
		"credits":   credits,
		"active":    active,
		"maxUses":   maxUses,
		"usedCount": usedCount,
		"createdAt": ts.UTC().Format(time.RFC3339),
	})
}

func (h *AdminHandler) DeleteVoucher(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	_, _ = h.Pool.Exec(r.Context(), `DELETE FROM vouchers WHERE id = $1`, id)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (h *AdminHandler) UpdateModelPrice(w http.ResponseWriter, r *http.Request) {
	admin := auth.GetClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		InputCreditPer1M  int64 `json:"inputCreditPer1M"`
		OutputCreditPer1M int64 `json:"outputCreditPer1M"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload tidak valid.")
		return
	}
	var m AIModelDTO
	err := h.Pool.QueryRow(r.Context(), `
		UPDATE ai_models SET input_credit_per_1m = $1, output_credit_per_1m = $2 WHERE id = $3
		RETURNING id, name, provider, provider_label, upstream_model_id, context_window, input_credit_per_1m, output_credit_per_1m, tier, description
	`, body.InputCreditPer1M, body.OutputCreditPer1M, id).Scan(
		&m.ID, &m.Name, &m.Provider, &m.ProviderLabel, &m.UpstreamModelID, &m.ContextWindow, &m.InputCreditPer1M, &m.OutputCreditPer1M, &m.Tier, &m.Description,
	)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Model tidak ditemukan.")
		return
	}
	db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Ubah tarif model AI", fmt.Sprintf("%s: In %d / Out %d", m.Name, m.InputCreditPer1M, m.OutputCreditPer1M), httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, m)
}

func (h *AdminHandler) UpdatePlanPrice(w http.ResponseWriter, r *http.Request) {
	admin := auth.GetClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		PricePerMonth int64 `json:"pricePerMonth"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil || body.PricePerMonth < 1000 {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_PRICE", "Harga minimal Rp 1.000.")
		return
	}
	var p PodPlanDTO
	err := h.Pool.QueryRow(r.Context(), `
		UPDATE pod_plans SET price_per_month = $1 WHERE id = $2
		RETURNING id, name, vcpu, memory, storage, price_per_month
	`, body.PricePerMonth, id).Scan(&p.ID, &p.Name, &p.VCPU, &p.Memory, &p.Storage, &p.PricePerMonth)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Paket Pod tidak ditemukan.")
		return
	}
	db.AppendActivity(r.Context(), h.Pool, admin.UserID, admin.Email, "admin", "Ubah harga paket Pod", fmt.Sprintf("%s -> %d/bln", p.Name, p.PricePerMonth), httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, p)
}

func (h *AdminHandler) AuditLogs(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, h.queryAuditLogs(r, 150))
}

// --- Admin Key Rotator Endpoints ---

func (h *AdminHandler) GetRotatorConfig(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, h.Rotator.GetConfig())
}

func (h *AdminHandler) UpdateRotatorConfig(w http.ResponseWriter, r *http.Request) {
	var body rotator.RotatorConfig
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload konfigurasi rotator tidak valid.")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, h.Rotator.UpdateConfig(body))
}

func (h *AdminHandler) ListRotatorKeys(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, h.Rotator.ListKeys(r.Context()))
}

func (h *AdminHandler) AddRotatorKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string `json:"provider"`
		Alias    string `json:"alias"`
		APIKey   string `json:"apiKey"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload key tidak valid.")
		return
	}
	entry, err := h.Rotator.AddKey(body.Provider, body.Alias, body.APIKey)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_KEY", err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, entry)
}

func (h *AdminHandler) ToggleRotatorKey(w http.ResponseWriter, r *http.Request) {
	entry, err := h.Rotator.ToggleKey(chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusOK, entry)
}

func (h *AdminHandler) DeleteRotatorKey(w http.ResponseWriter, r *http.Request) {
	if err := h.Rotator.DeleteKey(chi.URLParam(r, "id")); err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (h *AdminHandler) CooldownRotatorKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	_ = httpx.DecodeJSON(r, &body)
	if body.Reason == "" {
		body.Reason = "Simulasi HTTP 429 oleh Operator"
	}
	if err := h.Rotator.MarkCooldown(r.Context(), chi.URLParam(r, "id"), body.Reason); err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *AdminHandler) ResetRotatorCooldowns(w http.ResponseWriter, r *http.Request) {
	h.Rotator.ResetAllCooldowns(r.Context())
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *AdminHandler) ImportRotatorEnv(w http.ResponseWriter, r *http.Request) {
	var body struct {
		EnvText string `json:"envText"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload .env tidak valid.")
		return
	}
	count, err := h.Rotator.ReplaceFromEnvText(body.EnvText)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "PARSE_ERROR", err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"imported": count})
}

func (h *AdminHandler) TestRotator(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string `json:"provider"`
	}
	_ = httpx.DecodeJSON(r, &body)
	if body.Provider == "" {
		body.Provider = "gemini"
	}
	sel, err := h.Rotator.AcquireKey(r.Context(), body.Provider, "", "", map[string]bool{})
	if err != nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, "POOL_EXHAUSTED", err.Error())
		return
	}
	h.Rotator.RecordSuccess(sel, 240)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"keyAlias":         sel.Key.Alias,
		"selectedProvider": sel.SelectedProvider,
		"fallbackUsed":     sel.FallbackUsed,
		"reason":           sel.Reason,
	})
}

func (h *AdminHandler) ListRotatorTraces(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, h.Rotator.ListTraces())
}

func (h *AdminHandler) queryAuditLogs(r *http.Request, limit int) []ActivityLogDTO {
	rows, err := h.Pool.Query(r.Context(), `
		SELECT id, user_id, actor_email, type, action, detail, ip_address, created_at
		FROM activity_logs ORDER BY created_at DESC LIMIT $1
	`, limit)
	if err != nil {
		return []ActivityLogDTO{}
	}
	defer rows.Close()
	out := make([]ActivityLogDTO, 0)
	for rows.Next() {
		var a ActivityLogDTO
		var ts time.Time
		if rows.Scan(&a.ID, &a.UserID, &a.ActorEmail, &a.Type, &a.Action, &a.Detail, &a.IPAddress, &ts) == nil {
			a.CreatedAt = ts.UTC().Format(time.RFC3339)
			out = append(out, a)
		}
	}
	return out
}

func (h *AdminHandler) queryTopups(r *http.Request, limit int) []TopupOrderDTO {
	rows, err := h.Pool.Query(r.Context(), `
		SELECT id, user_id, user_email, order_id, amount, fee, total_pay, status, qris_payload, expires_at, created_at, paid_at
		FROM topup_orders ORDER BY created_at DESC LIMIT $1
	`, limit)
	if err != nil {
		return []TopupOrderDTO{}
	}
	defer rows.Close()
	out := make([]TopupOrderDTO, 0)
	for rows.Next() {
		if o, err := scanTopup(rows); err == nil {
			out = append(out, o)
		}
	}
	return out
}
