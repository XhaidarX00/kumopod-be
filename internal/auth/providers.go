package auth

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"strings"
	"time"

	"kumopod-backend/internal/config"
)

type GoogleUserInfo struct {
	Sub           string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
	Picture       string `json:"picture"`
}

var providerHTTPClient = &http.Client{Timeout: 10 * time.Second}

// HashOTP menghasilkan hash SHA-256 deterministik untuk penyimpanan kode OTP di database.
func HashOTP(email, code string) string {
	normalized := strings.ToLower(strings.TrimSpace(email)) + ":" + strings.TrimSpace(code)
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

// VerifyTurnstile memvalidasi token widget Cloudflare Turnstile via siteverify API.
func VerifyTurnstile(ctx context.Context, cfg *config.Config, token, remoteIP string) error {
	secret := strings.TrimSpace(cfg.TurnstileSecretKey)
	if secret == "" {
		if !strings.EqualFold(cfg.AppEnv, "production") {
			return nil
		}
		return fmt.Errorf("TURNSTILE_SECRET_KEY belum dikonfigurasi di server")
	}

	token = strings.TrimSpace(token)
	if token == "" {
		return fmt.Errorf("verifikasi keamanan wajib diselesaikan terlebih dahulu")
	}

	form := url.Values{}
	form.Set("secret", secret)
	form.Set("response", token)
	if strings.TrimSpace(remoteIP) != "" {
		form.Set("remoteip", strings.TrimSpace(remoteIP))
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		"https://challenges.cloudflare.com/turnstile/v0/siteverify",
		strings.NewReader(form.Encode()),
	)
	if err != nil {
		return fmt.Errorf("gagal menyiapkan verifikasi keamanan: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := providerHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("gagal menghubungi Cloudflare Turnstile: %w", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	var parsed struct {
		Success    bool     `json:"success"`
		ErrorCodes []string `json:"error-codes"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return fmt.Errorf("respons Cloudflare Turnstile tidak valid")
	}
	if !parsed.Success {
		return fmt.Errorf("verifikasi keamanan gagal (%s), silakan coba ulang", strings.Join(parsed.ErrorCodes, ","))
	}
	return nil
}

// VerifyGoogleAccessToken memverifikasi access_token dari Google OAuth popup flow.
func VerifyGoogleAccessToken(ctx context.Context, cfg *config.Config, accessToken string) (*GoogleUserInfo, error) {
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, fmt.Errorf("token Google tidak boleh kosong")
	}

	// Jika GOOGLE_CLIENT_ID diisi, verifikasi audience token untuk mencegah token reuse lintas aplikasi.
	if expectedClientID := strings.TrimSpace(cfg.GoogleClientID); expectedClientID != "" {
		tiURL := "https://www.googleapis.com/oauth2/v3/tokeninfo?access_token=" + url.QueryEscape(accessToken)
		tiReq, err := http.NewRequestWithContext(ctx, http.MethodGet, tiURL, nil)
		if err != nil {
			return nil, fmt.Errorf("gagal menyiapkan validasi token Google")
		}
		tiResp, err := providerHTTPClient.Do(tiReq)
		if err != nil {
			return nil, fmt.Errorf("gagal memvalidasi token ke Google: %w", err)
		}
		tiRaw, _ := io.ReadAll(tiResp.Body)
		tiResp.Body.Close()

		if tiResp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("token Google tidak valid atau sudah kedaluwarsa")
		}
		var ti struct {
			Aud string `json:"aud"`
			Azp string `json:"azp"`
		}
		if err := json.Unmarshal(tiRaw, &ti); err != nil {
			return nil, fmt.Errorf("respons tokeninfo Google tidak valid")
		}
		if ti.Aud != expectedClientID && ti.Azp != expectedClientID {
			return nil, fmt.Errorf("token Google bukan diterbitkan untuk aplikasi ini")
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.googleapis.com/oauth2/v3/userinfo", nil)
	if err != nil {
		return nil, fmt.Errorf("gagal menyiapkan permintaan profil Google")
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := providerHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gagal menghubungi Google UserInfo API: %w", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sesi Google tidak valid, silakan login ulang")
	}

	var info GoogleUserInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, fmt.Errorf("gagal membaca profil akun Google")
	}
	info.Email = strings.ToLower(strings.TrimSpace(info.Email))
	info.Name = strings.TrimSpace(info.Name)
	info.Sub = strings.TrimSpace(info.Sub)

	if info.Email == "" || info.Sub == "" {
		return nil, fmt.Errorf("akun Google tidak menyertakan alamat email")
	}
	if !info.EmailVerified {
		return nil, fmt.Errorf("alamat email pada akun Google Anda belum terverifikasi")
	}
	return &info, nil
}

// SendOTPEmail mengirim kode OTP 6 digit secara synchronous via SumoPod SMTP (Port 465 SSL).
// Mengembalikan devFallback=true jika berjalan di mode lokal tanpa kredensial SMTP.
func SendOTPEmail(ctx context.Context, cfg *config.Config, toEmail, otpCode, purpose string) (bool, error) {
	if cfg.SMTPUsername == "" || cfg.SMTPPassword == "" {
		if !strings.EqualFold(cfg.AppEnv, "production") {
			log.Printf("[DEV OTP EMAIL] to=%s purpose=%s code=%s (SMTP_USERNAME/SMTP_PASSWORD kosong)", toEmail, purpose, otpCode)
			return true, nil
		}
		return false, fmt.Errorf("layanan SMTP belum dikonfigurasi di server")
	}

	fromHeader := strings.TrimSpace(cfg.SMTPFrom)
	if fromHeader == "" {
		fromHeader = "KumoPod <" + cfg.SMTPUsername + ">"
	}
	envelopeFrom := cfg.SMTPUsername
	if parsedFrom, err := mail.ParseAddress(fromHeader); err == nil && parsedFrom.Address != "" {
		envelopeFrom = parsedFrom.Address
	}

	actionText := "masuk ke akun KumoPod Anda"
	subject := fmt.Sprintf("Kode Verifikasi Login KumoPod: %s", otpCode)
	if purpose == "register" {
		actionText = "menyelesaikan pendaftaran akun KumoPod Anda"
		subject = fmt.Sprintf("Kode Verifikasi Pendaftaran KumoPod: %s", otpCode)
	}

	htmlBody := fmt.Sprintf(`<!DOCTYPE html>
<html lang="id">
<body style="margin:0;padding:24px;background:#f8fafc;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,sans-serif;color:#0f172a;">
  <div style="max-width:460px;margin:0 auto;background:#ffffff;border:1px solid #e2e8f0;border-radius:12px;padding:28px;">
    <p style="margin:0 0 8px;font-size:18px;font-weight:600;color:#0f172a;">KumoPod</p>
    <p style="margin:0 0 18px;font-size:14px;line-height:1.6;color:#475569;">
      Gunakan kode verifikasi berikut untuk %s. Kode ini berlaku selama <strong>5 menit</strong>.
    </p>
    <div style="margin:0 0 20px;padding:16px;text-align:center;background:#f1f5f9;border-radius:10px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:28px;font-weight:700;letter-spacing:8px;color:#1d4ed8;">
      %s
    </div>
    <p style="margin:0;font-size:12px;line-height:1.5;color:#64748b;">
      Jika Anda tidak merasa meminta kode ini, abaikan email ini. Jangan bagikan kode ini kepada siapa pun.
    </p>
  </div>
</body>
</html>`, actionText, otpCode)

	msg := strings.Join([]string{
		"From: " + fromHeader,
		"To: " + toEmail,
		"Subject: " + subject,
		"Date: " + time.Now().UTC().Format(time.RFC1123Z),
		"MIME-Version: 1.0",
		"Content-Type: text/html; charset=\"UTF-8\"",
		"",
		htmlBody,
	}, "\r\n")

	if err := sendSMTPMessage(ctx, cfg, envelopeFrom, toEmail, []byte(msg)); err != nil {
		return false, err
	}
	return false, nil
}

func sendSMTPMessage(ctx context.Context, cfg *config.Config, envelopeFrom, toEmail string, msg []byte) error {
	host := strings.TrimSpace(cfg.SMTPHost)
	if host == "" {
		host = "smtp.sumopod.com"
	}
	port := cfg.SMTPPort
	if port <= 0 {
		port = 465
	}
	addr := fmt.Sprintf("%s:%d", host, port)

	timeout := 10 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if rem := time.Until(deadline); rem > 0 && rem < timeout {
			timeout = rem
		}
	}

	tlsCfg := &tls.Config{
		ServerName: host,
		MinVersion: tls.VersionTLS12,
	}

	var conn net.Conn
	var err error
	dialer := &net.Dialer{Timeout: timeout}

	if cfg.SMTPUseSSL || port == 465 {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("gagal terhubung ke server SMTP %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("gagal memulai sesi SMTP: %w", err)
	}
	defer func() {
		_ = client.Close()
	}()

	if !cfg.SMTPUseSSL && port != 465 {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("gagal negosiasi STARTTLS: %w", err)
			}
		}
	}

	if err := client.Auth(smtp.PlainAuth("", cfg.SMTPUsername, cfg.SMTPPassword, host)); err != nil {
		return fmt.Errorf("autentikasi SMTP gagal: %w", err)
	}
	if err := client.Mail(envelopeFrom); err != nil {
		return fmt.Errorf("SMTP MAIL FROM ditolak: %w", err)
	}
	if err := client.Rcpt(toEmail); err != nil {
		return fmt.Errorf("SMTP RCPT TO ditolak: %w", err)
	}

	writer, err := client.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA ditolak: %w", err)
	}
	if _, err := writer.Write(msg); err != nil {
		_ = writer.Close()
		return fmt.Errorf("gagal menulis isi email SMTP: %w", err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("gagal menyelesaikan pengiriman email SMTP: %w", err)
	}

	_ = client.Quit()
	return nil
}
