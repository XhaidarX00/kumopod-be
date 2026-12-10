package handlers

import (
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"kumopod-backend/internal/auth"
	"kumopod-backend/internal/db"
	"kumopod-backend/internal/httpx"
)

type SettingsHandler struct {
	Pool *pgxpool.Pool
}

type ActivityLogDTO struct {
	ID         string `json:"id"`
	UserID     string `json:"userId"`
	ActorEmail string `json:"actorEmail"`
	CreatedAt  string `json:"createdAt"`
	Type       string `json:"type"`
	Action     string `json:"action"`
	Detail     string `json:"detail"`
	IPAddress  string `json:"ipAddress"`
}

func (h *SettingsHandler) UpdateProfile(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	var body struct {
		Name           *string `json:"name"`
		Company        *string `json:"company"`
		Website        *string `json:"website"`
		BillingAddress *string `json:"billingAddress"`
		Phone          *string `json:"phone"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload tidak valid.")
		return
	}

	var u UserDTO
	var createdAt time.Time
	err := h.Pool.QueryRow(r.Context(), `
		UPDATE users
		SET name = COALESCE($1::text, name),
		    company = COALESCE($2::text, company),
		    website = COALESCE($3::text, website),
		    billing_address = COALESCE($4::text, billing_address),
		    phone = COALESCE($5::text, phone)
		WHERE id = $6
		RETURNING id, name, email, role, status, email_verified, company, website, billing_address, phone, created_at
	`, body.Name, body.Company, body.Website, body.BillingAddress, body.Phone, c.UserID).Scan(
		&u.ID, &u.Name, &u.Email, &u.Role, &u.Status, &u.EmailVerified,
		&u.Company, &u.Website, &u.BillingAddress, &u.Phone, &createdAt,
	)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memperbarui profil.")
		return
	}
	u.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	db.AppendActivity(r.Context(), h.Pool, c.UserID, c.Email, "auth", "Profil diperbarui", "Informasi akun / pelanggan disimpan", httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, u)
}

func (h *SettingsHandler) ChangePassword(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	var body struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil || len(body.NewPassword) < 6 {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_PASSWORD", "Password baru minimal 6 karakter.")
		return
	}

	var passHash string
	if err := h.Pool.QueryRow(r.Context(), `SELECT password_hash FROM users WHERE id = $1`, c.UserID).Scan(&passHash); err != nil {
		httpx.WriteError(w, http.StatusNotFound, "USER_NOT_FOUND", "Akun tidak ditemukan.")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(passHash), []byte(body.CurrentPassword)); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "WRONG_PASSWORD", "Password saat ini tidak sesuai.")
		return
	}

	newHash, err := bcrypt.GenerateFromPassword([]byte(body.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "HASH_ERROR", "Gagal memproses password baru.")
		return
	}
	_, _ = h.Pool.Exec(r.Context(), `UPDATE users SET password_hash = $1 WHERE id = $2`, string(newHash), c.UserID)
	db.AppendActivity(r.Context(), h.Pool, c.UserID, c.Email, "security", "Ganti password", "Password akun berhasil diubah", httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *SettingsHandler) ActivityLogs(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	rows, err := h.Pool.Query(r.Context(), `
		SELECT id, user_id, actor_email, type, action, detail, ip_address, created_at
		FROM activity_logs WHERE user_id = $1 ORDER BY created_at DESC LIMIT 100
	`, c.UserID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal mengambil log aktivitas.")
		return
	}
	defer rows.Close()

	list := make([]ActivityLogDTO, 0)
	for rows.Next() {
		var a ActivityLogDTO
		var ts time.Time
		if rows.Scan(&a.ID, &a.UserID, &a.ActorEmail, &a.Type, &a.Action, &a.Detail, &a.IPAddress, &ts) == nil {
			a.CreatedAt = ts.UTC().Format(time.RFC3339)
			list = append(list, a)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, list)
}
