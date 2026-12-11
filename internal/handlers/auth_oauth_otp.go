package handlers

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"kumopod-backend/internal/auth"
	"kumopod-backend/internal/db"
	"kumopod-backend/internal/httpx"
)

type otpRegisterMeta struct {
	Name    string `json:"name"`
	Company string `json:"company"`
}

func generateNumericOTP() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// GoogleAuth menangani Login & Sign up menggunakan popup flow Google OAuth.
func (h *AuthHandler) GoogleAuth(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccessToken string `json:"accessToken"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil || strings.TrimSpace(body.AccessToken) == "" {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_TOKEN", "Token autentikasi Google diperlukan.")
		return
	}

	info, err := auth.VerifyGoogleAccessToken(r.Context(), h.Cfg, body.AccessToken)
	if err != nil {
		httpx.WriteError(w, http.StatusUnauthorized, "GOOGLE_AUTH_FAILED", err.Error())
		return
	}

	var u UserDTO
	var createdAt time.Time
	err = h.Pool.QueryRow(r.Context(), `
		SELECT id, name, email, role, status, email_verified, company, website, billing_address, phone, created_at
		FROM users
		WHERE google_sub = $1 OR LOWER(email) = $2
		LIMIT 1
	`, info.Sub, info.Email).Scan(
		&u.ID, &u.Name, &u.Email, &u.Role, &u.Status, &u.EmailVerified,
		&u.Company, &u.Website, &u.BillingAddress, &u.Phone, &createdAt,
	)

	isNewUser := false
	if errors.Is(err, pgx.ErrNoRows) {
		isNewUser = true
		displayName := info.Name
		if len(displayName) < 2 {
			displayName = strings.Split(info.Email, "@")[0]
		}
		newID := "usr_" + uuid.NewString()[:8]
		err = h.Pool.QueryRow(r.Context(), `
			INSERT INTO users (id, name, email, password_hash, google_sub, role, status, email_verified, balance, last_active_at)
			VALUES ($1, $2, $3, '', $4, 'user', 'active', TRUE, 25000, NOW())
			RETURNING id, name, email, role, status, email_verified, company, website, billing_address, phone, created_at
		`, newID, displayName, info.Email, info.Sub).Scan(
			&u.ID, &u.Name, &u.Email, &u.Role, &u.Status, &u.EmailVerified,
			&u.Company, &u.Website, &u.BillingAddress, &u.Phone, &createdAt,
		)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal membuat akun Google baru.")
			return
		}
	} else if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memeriksa akun pengguna.")
		return
	} else {
		if u.Status == "suspended" {
			httpx.WriteError(w, http.StatusForbidden, "ACCOUNT_SUSPENDED", "Akun ini sedang ditangguhkan oleh administrator.")
			return
		}
		_, _ = h.Pool.Exec(r.Context(), `
			UPDATE users
			SET google_sub = CASE WHEN google_sub = '' THEN $1 ELSE google_sub END,
			    email_verified = TRUE,
			    last_active_at = NOW()
			WHERE id = $2
		`, info.Sub, u.ID)
		u.EmailVerified = true
	}

	u.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	tok, err := auth.SignToken(h.Cfg.JWTSecret, h.Cfg.JWTExpiryHours, u.ID, u.Email, u.Role)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "TOKEN_ERROR", "Gagal membuat token sesi.")
		return
	}

	actLabel := "Login Google"
	actDetail := "Masuk via Google OAuth (" + u.Email + ")"
	if isNewUser {
		actLabel = "Registrasi Google"
		actDetail = "Akun baru dibuat via Google OAuth (" + u.Email + ")"
	}
	db.AppendActivity(r.Context(), h.Pool, u.ID, u.Email, "auth", actLabel, actDetail, httpx.ClientIP(r))

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"token": tok,
		"user":  u,
	})
}

// SendOTP memverifikasi Cloudflare Turnstile, menyimpan hash OTP, dan mengirim email lewat SumoPod SMTP.
func (h *AuthHandler) SendOTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email          string `json:"email"`
		Purpose        string `json:"purpose"` // login | register
		TurnstileToken string `json:"turnstileToken"`
		FirstName      string `json:"firstName"`
		LastName       string `json:"lastName"`
		Company        string `json:"company"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Format payload tidak valid.")
		return
	}

	email := strings.ToLower(strings.TrimSpace(body.Email))
	if !strings.Contains(email, "@") || !strings.Contains(email, ".") {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_EMAIL", "Masukkan alamat email yang valid.")
		return
	}

	purpose := strings.ToLower(strings.TrimSpace(body.Purpose))
	if purpose != "login" && purpose != "register" {
		purpose = "login"
	}

	if err := auth.VerifyTurnstile(r.Context(), h.Cfg, body.TurnstileToken, httpx.ClientIP(r)); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "TURNSTILE_FAILED", err.Error())
		return
	}

	meta := otpRegisterMeta{}
	if purpose == "register" {
		fullName := strings.TrimSpace(strings.TrimSpace(body.FirstName) + " " + strings.TrimSpace(body.LastName))
		if len(fullName) < 2 {
			httpx.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "First Name wajib diisi (minimal 2 karakter).")
			return
		}
		meta.Name = fullName
		meta.Company = strings.TrimSpace(body.Company)

		var existingID string
		err := h.Pool.QueryRow(r.Context(), `SELECT id FROM users WHERE LOWER(email) = $1`, email).Scan(&existingID)
		if err == nil {
			httpx.WriteError(w, http.StatusConflict, "EMAIL_EXISTS", "Email sudah terdaftar. Silakan masuk melalui halaman Login.")
			return
		}
	} else {
		if email == "demo@kumopod.dev" {
			email = "user@kumopod.dev"
		}
		var status string
		err := h.Pool.QueryRow(r.Context(), `SELECT status FROM users WHERE LOWER(email) = $1`, email).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			httpx.WriteError(w, http.StatusNotFound, "USER_NOT_FOUND", "Email belum terdaftar. Silakan buat akun terlebih dahulu.")
			return
		}
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memeriksa data akun.")
			return
		}
		if status == "suspended" {
			httpx.WriteError(w, http.StatusForbidden, "ACCOUNT_SUSPENDED", "Akun ini sedang ditangguhkan oleh administrator.")
			return
		}
	}

	// Rate-limit: minimal jeda 60 detik antar pengiriman OTP untuk email & purpose yang sama
	var lastCreated time.Time
	err := h.Pool.QueryRow(r.Context(), `
		SELECT created_at FROM auth_otps
		WHERE LOWER(email) = $1 AND purpose = $2
		ORDER BY created_at DESC LIMIT 1
	`, email, purpose).Scan(&lastCreated)
	if err == nil {
		if elapsed := time.Since(lastCreated); elapsed < 60*time.Second {
			waitSec := int((60*time.Second - elapsed).Seconds()) + 1
			httpx.WriteError(w, http.StatusTooManyRequests, "OTP_COOLDOWN", fmt.Sprintf("Tunggu %d detik sebelum meminta kode verifikasi baru.", waitSec))
			return
		}
	}

	code, err := generateNumericOTP()
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "OTP_ERROR", "Gagal menghasilkan kode verifikasi.")
		return
	}

	otpID := "otp_" + uuid.NewString()[:12]
	metaBytes, _ := json.Marshal(meta)
	expiresAt := time.Now().UTC().Add(5 * time.Minute)
	codeHash := auth.HashOTP(email, code)

	_, err = h.Pool.Exec(r.Context(), `
		INSERT INTO auth_otps (id, email, purpose, code_hash, meta_json, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, otpID, email, purpose, codeHash, string(metaBytes), expiresAt)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal menyimpan kode verifikasi.")
		return
	}

	// Synchronous send (aman untuk Vercel Serverless)
	devFallback, err := auth.SendOTPEmail(r.Context(), h.Cfg, email, code, purpose)
	if err != nil {
		_, _ = h.Pool.Exec(r.Context(), `DELETE FROM auth_otps WHERE id = $1`, otpID)
		httpx.WriteError(w, http.StatusBadGateway, "SMTP_ERROR", "Gagal mengirim email verifikasi: "+err.Error())
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"sent":             true,
		"email":            email,
		"expiresInSeconds": 300,
		"cooldownSeconds":  60,
		"devMode":          devFallback,
	})
}

// VerifyOTP memverifikasi kode 6 digit OTP lalu menerbitkan JWT sesi KumoPod.
func (h *AuthHandler) VerifyOTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email   string `json:"email"`
		Purpose string `json:"purpose"` // login | register
		Code    string `json:"code"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload tidak valid.")
		return
	}

	email := strings.ToLower(strings.TrimSpace(body.Email))
	purpose := strings.ToLower(strings.TrimSpace(body.Purpose))
	if purpose != "login" && purpose != "register" {
		purpose = "login"
	}
	if purpose == "login" && email == "demo@kumopod.dev" {
		email = "user@kumopod.dev"
	}

	code := strings.TrimSpace(body.Code)
	if !otpRegex.MatchString(code) {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_OTP", "Kode verifikasi harus berupa 6 digit angka.")
		return
	}

	var otpID, storedHash, metaJSON string
	var attempts int
	var expiresAt time.Time
	err := h.Pool.QueryRow(r.Context(), `
		SELECT id, code_hash, meta_json, attempts, expires_at
		FROM auth_otps
		WHERE LOWER(email) = $1 AND purpose = $2 AND used_at IS NULL
		ORDER BY created_at DESC LIMIT 1
	`, email, purpose).Scan(&otpID, &storedHash, &metaJSON, &attempts, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) || time.Now().UTC().After(expiresAt) {
		httpx.WriteError(w, http.StatusBadRequest, "OTP_EXPIRED", "Kode verifikasi tidak ditemukan atau sudah kedaluwarsa. Minta kode baru.")
		return
	}
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memeriksa kode verifikasi.")
		return
	}

	if attempts >= 5 {
		httpx.WriteError(w, http.StatusTooManyRequests, "OTP_MAX_ATTEMPTS", "Terlalu banyak percobaan gagal. Silakan minta kode verifikasi baru.")
		return
	}

	candidateHash := auth.HashOTP(email, code)
	if subtle.ConstantTimeCompare([]byte(candidateHash), []byte(storedHash)) != 1 {
		_, _ = h.Pool.Exec(r.Context(), `UPDATE auth_otps SET attempts = attempts + 1 WHERE id = $1`, otpID)
		remaining := 4 - attempts
		if remaining < 0 {
			remaining = 0
		}
		httpx.WriteError(w, http.StatusUnauthorized, "INVALID_OTP", fmt.Sprintf("Kode verifikasi salah. Sisa percobaan: %d.", remaining))
		return
	}

	_, _ = h.Pool.Exec(r.Context(), `UPDATE auth_otps SET used_at = NOW() WHERE id = $1`, otpID)

	var u UserDTO
	var createdAt time.Time
	if purpose == "register" {
		var meta otpRegisterMeta
		_ = json.Unmarshal([]byte(metaJSON), &meta)
		if len(strings.TrimSpace(meta.Name)) < 2 {
			meta.Name = strings.Split(email, "@")[0]
		}
		newID := "usr_" + uuid.NewString()[:8]
		err = h.Pool.QueryRow(r.Context(), `
			INSERT INTO users (id, name, email, password_hash, role, status, email_verified, balance, company, last_active_at)
			VALUES ($1, $2, $3, '', 'user', 'active', TRUE, 25000, $4, NOW())
			RETURNING id, name, email, role, status, email_verified, company, website, billing_address, phone, created_at
		`, newID, meta.Name, email, meta.Company).Scan(
			&u.ID, &u.Name, &u.Email, &u.Role, &u.Status, &u.EmailVerified,
			&u.Company, &u.Website, &u.BillingAddress, &u.Phone, &createdAt,
		)
		if err != nil {
			httpx.WriteError(w, http.StatusConflict, "EMAIL_EXISTS", "Email sudah terdaftar. Silakan masuk melalui halaman Login.")
			return
		}
		db.AppendActivity(r.Context(), h.Pool, u.ID, u.Email, "auth", "Registrasi Email OTP", "Akun baru dibuat via verifikasi email "+u.Email, httpx.ClientIP(r))
	} else {
		err = h.Pool.QueryRow(r.Context(), `
			UPDATE users SET email_verified = TRUE, last_active_at = NOW()
			WHERE LOWER(email) = $1
			RETURNING id, name, email, role, status, email_verified, company, website, billing_address, phone, created_at
		`, email).Scan(
			&u.ID, &u.Name, &u.Email, &u.Role, &u.Status, &u.EmailVerified,
			&u.Company, &u.Website, &u.BillingAddress, &u.Phone, &createdAt,
		)
		if err != nil {
			httpx.WriteError(w, http.StatusNotFound, "USER_NOT_FOUND", "Akun tidak ditemukan.")
			return
		}
		if u.Status == "suspended" {
			httpx.WriteError(w, http.StatusForbidden, "ACCOUNT_SUSPENDED", "Akun ini sedang ditangguhkan oleh administrator.")
			return
		}
		actType := "auth"
		actLabel := "Login Email OTP"
		if u.Role == "admin" {
			actType = "admin"
			actLabel = "Login Admin Console (OTP)"
		}
		db.AppendActivity(r.Context(), h.Pool, u.ID, u.Email, actType, actLabel, "Masuk menggunakan OTP "+u.Email, httpx.ClientIP(r))
	}

	u.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	tok, err := auth.SignToken(h.Cfg.JWTSecret, h.Cfg.JWTExpiryHours, u.ID, u.Email, u.Role)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "TOKEN_ERROR", "Gagal membuat token sesi.")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"token": tok,
		"user":  u,
	})
}
