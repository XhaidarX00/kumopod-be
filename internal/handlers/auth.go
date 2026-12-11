package handlers

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"kumopod-backend/internal/auth"
	"kumopod-backend/internal/config"
	"kumopod-backend/internal/db"
	"kumopod-backend/internal/httpx"
)

type AuthHandler struct {
	Pool *pgxpool.Pool
	Cfg  *config.Config
}

type UserDTO struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Email          string `json:"email"`
	Role           string `json:"role"`
	Status         string `json:"status"`
	EmailVerified  bool   `json:"emailVerified"`
	Company        string `json:"company"`
	Website        string `json:"website"`
	BillingAddress string `json:"billingAddress"`
	Phone          string `json:"phone"`
	CreatedAt      string `json:"createdAt"`
}

func (h *AuthHandler) Register(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Format payload tidak valid.")
		return
	}
	email := strings.ToLower(strings.TrimSpace(body.Email))
	name := strings.TrimSpace(body.Name)
	if len(name) < 2 || !strings.Contains(email, "@") || len(body.Password) < 6 {
		httpx.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "Nama, email, dan password (min. 6 karakter) wajib valid.")
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(body.Password), bcrypt.DefaultCost)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "HASH_ERROR", "Gagal memproses password.")
		return
	}

	id := "usr_" + uuid.NewString()[:8]
	_, err = h.Pool.Exec(r.Context(), `
		INSERT INTO users (id, name, email, password_hash, role, status, email_verified, balance)
		VALUES ($1, $2, $3, $4, 'user', 'active', FALSE, 25000)
	`, id, name, email, string(hash))
	if err != nil {
		httpx.WriteError(w, http.StatusConflict, "EMAIL_EXISTS", "Email sudah terdaftar. Silakan masuk.")
		return
	}

	db.AppendActivity(r.Context(), h.Pool, id, email, "auth", "Registrasi akun", "Akun baru dibuat untuk "+email, httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{
		"email":                email,
		"verificationRequired": true,
	})
}

func (h *AuthHandler) Login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Format payload tidak valid.")
		return
	}
	email := strings.ToLower(strings.TrimSpace(body.Email))
	if email == "demo@kumopod.dev" {
		email = "user@kumopod.dev"
	}

	var u UserDTO
	var passHash string
	var createdAt time.Time
	err := h.Pool.QueryRow(r.Context(), `
		SELECT id, name, email, password_hash, role, status, email_verified, company, website, billing_address, phone, created_at
		FROM users WHERE LOWER(email) = $1
	`, email).Scan(
		&u.ID, &u.Name, &u.Email, &passHash, &u.Role, &u.Status, &u.EmailVerified,
		&u.Company, &u.Website, &u.BillingAddress, &u.Phone, &createdAt,
	)
	if err != nil {
		httpx.WriteError(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", "Email atau password tidak sesuai.")
		return
	}
	if u.Status == "suspended" {
		httpx.WriteError(w, http.StatusForbidden, "ACCOUNT_SUSPENDED", "Akun ini sedang ditangguhkan oleh administrator.")
		return
	}
	if strings.TrimSpace(passHash) == "" {
		httpx.WriteError(w, http.StatusUnauthorized, "PASSWORD_NOT_SET", "Akun ini terdaftar lewat Google atau Email OTP. Silakan masuk menggunakan Google atau kode verifikasi email.")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(passHash), []byte(body.Password)); err != nil {
		httpx.WriteError(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", "Email atau password tidak sesuai.")
		return
	}

	u.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	tok, err := auth.SignToken(h.Cfg.JWTSecret, h.Cfg.JWTExpiryHours, u.ID, u.Email, u.Role)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "TOKEN_ERROR", "Gagal membuat token sesi.")
		return
	}

	_, _ = h.Pool.Exec(r.Context(), `UPDATE users SET last_active_at = NOW() WHERE id = $1`, u.ID)
	actType := "auth"
	actLabel := "Login berhasil"
	if u.Role == "admin" {
		actType = "admin"
		actLabel = "Login Admin Console"
	}
	db.AppendActivity(r.Context(), h.Pool, u.ID, u.Email, actType, actLabel, "Masuk menggunakan "+u.Email, httpx.ClientIP(r))

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"token": tok,
		"user":  u,
	})
}

var otpRegex = regexp.MustCompile(`^\d{6}$`)

func (h *AuthHandler) VerifyEmail(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email string `json:"email"`
		Code  string `json:"code"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload tidak valid.")
		return
	}
	if !otpRegex.MatchString(strings.TrimSpace(body.Code)) {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_OTP", "Kode verifikasi harus 6 digit angka.")
		return
	}

	email := strings.ToLower(strings.TrimSpace(body.Email))
	var u UserDTO
	var createdAt time.Time
	err := h.Pool.QueryRow(r.Context(), `
		UPDATE users SET email_verified = TRUE, last_active_at = NOW()
		WHERE LOWER(email) = $1
		RETURNING id, name, email, role, status, email_verified, company, website, billing_address, phone, created_at
	`, email).Scan(
		&u.ID, &u.Name, &u.Email, &u.Role, &u.Status, &u.EmailVerified,
		&u.Company, &u.Website, &u.BillingAddress, &u.Phone, &createdAt,
	)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "USER_NOT_FOUND", "Email tidak terdaftar.")
		return
	}
	u.CreatedAt = createdAt.UTC().Format(time.RFC3339)

	tok, err := auth.SignToken(h.Cfg.JWTSecret, h.Cfg.JWTExpiryHours, u.ID, u.Email, u.Role)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "TOKEN_ERROR", "Gagal membuat sesi.")
		return
	}
	db.AppendActivity(r.Context(), h.Pool, u.ID, u.Email, "auth", "Email terverifikasi", "Verifikasi email "+u.Email+" berhasil", httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"token": tok, "user": u})
}

func (h *AuthHandler) ForgotPassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email string `json:"email"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil || !strings.Contains(body.Email, "@") {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_EMAIL", "Masukkan email yang valid.")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"sent": true})
}

func (h *AuthHandler) ResetPassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token    string `json:"token"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil || len(body.Password) < 6 {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_PASSWORD", "Password baru minimal 6 karakter.")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(body.Password), bcrypt.DefaultCost)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "HASH_ERROR", "Gagal memproses password.")
		return
	}
	targetEmail := strings.ToLower(strings.TrimSpace(body.Email))
	if targetEmail == "" {
		targetEmail = "user@kumopod.dev"
	}
	_, _ = h.Pool.Exec(r.Context(), `UPDATE users SET password_hash = $1 WHERE LOWER(email) = $2`, string(hash), targetEmail)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *AuthHandler) Me(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	var u UserDTO
	var createdAt time.Time
	err := h.Pool.QueryRow(r.Context(), `
		SELECT id, name, email, role, status, email_verified, company, website, billing_address, phone, created_at
		FROM users WHERE id = $1
	`, c.UserID).Scan(
		&u.ID, &u.Name, &u.Email, &u.Role, &u.Status, &u.EmailVerified,
		&u.Company, &u.Website, &u.BillingAddress, &u.Phone, &createdAt,
	)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "USER_NOT_FOUND", fmt.Sprintf("Pengguna tidak ditemukan."))
		return
	}
	u.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	httpx.WriteJSON(w, http.StatusOK, u)
}
