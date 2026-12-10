package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"kumopod-backend/internal/auth"
	"kumopod-backend/internal/db"
	"kumopod-backend/internal/httpx"
	"kumopod-backend/internal/payment"
)

type BillingHandler struct {
	Pool    *pgxpool.Pool
	Payment *payment.Adapter
}

type TransactionDTO struct {
	ID           string `json:"id"`
	UserID       string `json:"userId"`
	UserEmail    string `json:"userEmail"`
	CreatedAt    string `json:"createdAt"`
	Description  string `json:"description"`
	Type         string `json:"type"`
	Amount       int64  `json:"amount"`
	BalanceAfter int64  `json:"balanceAfter"`
	ReferenceID  string `json:"referenceId"`
}

type TopupOrderDTO struct {
	ID                string  `json:"id"`
	UserID            string  `json:"userId"`
	UserEmail         string  `json:"userEmail"`
	OrderID           string  `json:"orderId"`
	Amount            int64   `json:"amount"`
	Fee               int64   `json:"fee"`
	TotalPay          int64   `json:"totalPay"`
	NetAmount         int64   `json:"netAmount,omitempty"`
	Status            string  `json:"status"`
	PaymentMethod     string  `json:"paymentMethod,omitempty"`
	ProviderPaymentID string  `json:"providerPaymentId,omitempty"`
	PaymentLinkURL    string  `json:"paymentLinkUrl,omitempty"`
	QRISPayload       string  `json:"qrisPayload"`
	ExpiresAt         string  `json:"expiresAt"`
	CreatedAt         string  `json:"createdAt"`
	PaidAt            *string `json:"paidAt,omitempty"`
}

func (h *BillingHandler) Balance(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	var balance int64
	if err := h.Pool.QueryRow(r.Context(), `SELECT balance FROM users WHERE id = $1`, c.UserID).Scan(&balance); err != nil {
		httpx.WriteError(w, http.StatusNotFound, "USER_NOT_FOUND", "Akun tidak ditemukan.")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"balance": balance})
}

func (h *BillingHandler) Transactions(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	rows, err := h.Pool.Query(r.Context(), `
		SELECT id, user_id, user_email, description, type, amount, balance_after, reference_id, created_at
		FROM transactions WHERE user_id = $1 ORDER BY created_at DESC LIMIT 100
	`, c.UserID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal mengambil transaksi.")
		return
	}
	defer rows.Close()

	list := make([]TransactionDTO, 0)
	for rows.Next() {
		var t TransactionDTO
		var ts time.Time
		if err := rows.Scan(&t.ID, &t.UserID, &t.UserEmail, &t.Description, &t.Type, &t.Amount, &t.BalanceAfter, &t.ReferenceID, &ts); err == nil {
			t.CreatedAt = ts.UTC().Format(time.RFC3339)
			list = append(list, t)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, list)
}

func (h *BillingHandler) TopupOrders(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	rows, err := h.Pool.Query(r.Context(), `
		SELECT id, user_id, user_email, order_id, amount, fee, total_pay, net_amount, status,
		       payment_method, provider_payment_id, payment_link_url, qris_payload, expires_at, created_at, paid_at
		FROM topup_orders WHERE user_id = $1 ORDER BY created_at DESC LIMIT 50
	`, c.UserID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal mengambil order topup.")
		return
	}
	defer rows.Close()

	list := make([]TopupOrderDTO, 0)
	for rows.Next() {
		if o, err := scanTopupFull(rows); err == nil {
			list = append(list, o)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, list)
}

func (h *BillingHandler) CreateTopup(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	var body struct {
		Amount        int64  `json:"amount"`
		PaymentMethod string `json:"paymentMethod"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil || body.Amount < 10000 {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_AMOUNT", "Nominal topup minimal Rp 10.000.")
		return
	}

	method := payment.NormalizeMethod(body.PaymentMethod)
	// Opsi A: User menanggung biaya layanan (QRIS: 0.7% + 300, QRIS_INSTANT: 1.5% + 300)
	feeRate := 0.007
	if method == "QRIS_INSTANT" {
		feeRate = 0.015
	}
	fee := int64(math.Round(float64(body.Amount)*feeRate)) + 300
	totalPay := body.Amount + fee

	now := time.Now().UTC()
	suffix := 1000 + rand.Intn(9000)
	id := fmt.Sprintf("top_%d", now.UnixNano())
	orderID := fmt.Sprintf("ORD-%s-%d", now.Format("20060102"), suffix)

	payRes, err := h.Payment.CreatePayment(r.Context(), payment.CreatePaymentInput{
		OrderID:        orderID,
		Amount:         totalPay,
		PaymentMethod:  method,
		ExpiresInHours: 1,
	})
	if err != nil {
		httpx.WriteError(w, http.StatusBadGateway, "PAYMENT_ERROR", err.Error())
		return
	}

	netAmount := payRes.NetAmount
	if netAmount <= 0 {
		netAmount = body.Amount
	}

	_, err = h.Pool.Exec(r.Context(), `
		INSERT INTO topup_orders (
			id, user_id, user_email, order_id, amount, fee, total_pay, net_amount, status,
			payment_method, provider_payment_id, payment_link_url, qris_payload, expires_at, created_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending', $9, $10, $11, $12, $13, $14)
	`, id, c.UserID, c.Email, orderID, body.Amount, fee, totalPay, netAmount,
		method, payRes.PaymentID, payRes.PaymentLinkURL, payRes.QRISPayload, payRes.ExpiresAt, now)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal menyimpan order topup.")
		return
	}

	httpx.WriteJSON(w, http.StatusCreated, TopupOrderDTO{
		ID:                id,
		UserID:            c.UserID,
		UserEmail:         c.Email,
		OrderID:           orderID,
		Amount:            body.Amount,
		Fee:               fee,
		TotalPay:          totalPay,
		NetAmount:         netAmount,
		Status:            "pending",
		PaymentMethod:     method,
		ProviderPaymentID: payRes.PaymentID,
		PaymentLinkURL:    payRes.PaymentLinkURL,
		QRISPayload:       payRes.QRISPayload,
		ExpiresAt:         payRes.ExpiresAt.Format(time.RFC3339),
		CreatedAt:         now.Format(time.RFC3339),
	})
}

func (h *BillingHandler) GetTopupStatus(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	id := chi.URLParam(r, "id")

	row := h.Pool.QueryRow(r.Context(), `
		SELECT id, user_id, user_email, order_id, amount, fee, total_pay, net_amount, status,
		       payment_method, provider_payment_id, payment_link_url, qris_payload, expires_at, created_at, paid_at
		FROM topup_orders WHERE id = $1 AND user_id = $2
	`, id, c.UserID)

	o, err := scanTopupFull(row)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Order topup tidak ditemukan.")
		return
	}

	if o.Status == "pending" {
		if exp, parseErr := time.Parse(time.RFC3339, o.ExpiresAt); parseErr == nil && time.Now().After(exp) {
			o.Status = "expired"
			_, _ = h.Pool.Exec(r.Context(), `UPDATE topup_orders SET status = 'expired' WHERE id = $1`, o.ID)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, o)
}

func (h *BillingHandler) SimulateTopup(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		Outcome string `json:"outcome"` // paid | failed | expired
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		body.Outcome = "paid"
	}
	if body.Outcome != "paid" && body.Outcome != "failed" && body.Outcome != "expired" {
		body.Outcome = "paid"
	}

	order, newBalance, err := h.settleTopup(r.Context(), id, c.UserID, body.Outcome, httpx.ClientIP(r))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "SETTLE_ERROR", err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"order":   order,
		"balance": newBalance,
	})
}

func (h *BillingHandler) SumoPodWebhook(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "READ_ERROR", "Gagal membaca payload webhook.")
		return
	}
	if !h.Payment.VerifyWebhookRequest(r, raw) {
		httpx.WriteError(w, http.StatusUnauthorized, "INVALID_SIGNATURE", "Signature atau token webhook tidak valid.")
		return
	}

	var payload struct {
		EventType string `json:"event_type"`
		OrderID   string `json:"order_id"`
		Status    string `json:"status"`
		Data      struct {
			PaymentID     string `json:"payment_id"`
			OrderID       string `json:"order_id"`
			Amount        int64  `json:"amount"`
			Fee           int64  `json:"fee"`
			NetAmount     int64  `json:"net_amount"`
			Status        string `json:"status"`
			PaymentMethod string `json:"payment_method"`
			PaidAt        string `json:"paid_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_WEBHOOK", "Format JSON webhook tidak valid.")
		return
	}

	eventType := strings.ToLower(strings.TrimSpace(payload.EventType))
	if eventType == "payment.test" {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"received": true, "event": "payment.test"})
		return
	}

	orderID := strings.TrimSpace(payload.Data.OrderID)
	if orderID == "" {
		orderID = strings.TrimSpace(payload.OrderID)
	}
	providerPaymentID := strings.TrimSpace(payload.Data.PaymentID)

	if orderID == "" && providerPaymentID == "" {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_WEBHOOK", "Payload webhook tidak menyertakan order_id atau payment_id.")
		return
	}

	var id, userID string
	err = h.Pool.QueryRow(r.Context(), `
		SELECT id, user_id FROM topup_orders
		WHERE ($1 <> '' AND order_id = $1)
		   OR ($2 <> '' AND provider_payment_id = $2)
		LIMIT 1
	`, orderID, providerPaymentID).Scan(&id, &userID)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "ORDER_NOT_FOUND", "Order topup tidak ditemukan.")
		return
	}

	outcome := resolveWebhookOutcome(eventType, payload.Data.Status, payload.Status)
	if outcome == "" {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
		return
	}

	_, _, err = h.settleTopup(r.Context(), id, userID, outcome, httpx.ClientIP(r))
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "SETTLE_ERROR", err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"received": true, "status": outcome})
}

func resolveWebhookOutcome(eventType, dataStatus, rootStatus string) string {
	switch eventType {
	case "payment.completed":
		return "paid"
	case "payment.failed":
		return "failed"
	case "payment.expired":
		return "expired"
	}
	st := strings.ToLower(strings.TrimSpace(dataStatus))
	if st == "" {
		st = strings.ToLower(strings.TrimSpace(rootStatus))
	}
	switch st {
	case "completed", "paid", "settled":
		return "paid"
	case "failed", "cancelled", "canceled":
		return "failed"
	case "expired":
		return "expired"
	default:
		return ""
	}
}

func (h *BillingHandler) settleTopup(ctx context.Context, topupID, userID, outcome, ip string) (*TopupOrderDTO, int64, error) {
	tx, err := h.Pool.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback(ctx)

	row := tx.QueryRow(ctx, `
		SELECT id, user_id, user_email, order_id, amount, fee, total_pay, net_amount, status,
		       payment_method, provider_payment_id, payment_link_url, qris_payload, expires_at, created_at, paid_at
		FROM topup_orders WHERE id = $1 AND user_id = $2 FOR UPDATE
	`, topupID, userID)

	o, err := scanTopupFull(row)
	if err != nil {
		return nil, 0, fmt.Errorf("order topup tidak ditemukan")
	}

	var balance int64
	if err := tx.QueryRow(ctx, `SELECT balance FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(&balance); err != nil {
		return nil, 0, err
	}

	// Idempotency guard: never double-credit an already paid order
	if o.Status == "paid" {
		return &o, balance, nil
	}

	o.Status = outcome
	now := time.Now().UTC()
	if outcome == "paid" {
		balance += o.Amount
		if _, err := tx.Exec(ctx, `UPDATE users SET balance = $1 WHERE id = $2`, balance, userID); err != nil {
			return nil, 0, err
		}
		if _, err := tx.Exec(ctx, `UPDATE topup_orders SET status = 'paid', paid_at = $1 WHERE id = $2`, now, o.ID); err != nil {
			return nil, 0, err
		}
		desc := "Topup saldo via SumoPod " + o.PaymentMethod
		if o.PaymentLinkURL == "" {
			desc = "Topup saldo via QRIS Sandbox"
		}
		trxID := fmt.Sprintf("trx_%d", now.UnixNano())
		if _, err := tx.Exec(ctx, `
			INSERT INTO transactions (id, user_id, user_email, description, type, amount, balance_after, reference_id, created_at)
			VALUES ($1, $2, $3, $4, 'topup', $5, $6, $7, $8)
		`, trxID, userID, o.UserEmail, desc, o.Amount, balance, o.OrderID, now); err != nil {
			return nil, 0, err
		}
		s := now.Format(time.RFC3339)
		o.PaidAt = &s
	} else {
		_, _ = tx.Exec(ctx, `UPDATE topup_orders SET status = $1 WHERE id = $2`, outcome, o.ID)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, 0, err
	}
	if outcome == "paid" {
		db.AppendActivity(ctx, h.Pool, userID, o.UserEmail, "topup", "Topup QRIS berhasil", fmt.Sprintf("Order %s (+%d kredit)", o.OrderID, o.Amount), ip)
	}

	return &o, balance, nil
}

func (h *BillingHandler) Redeem(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	var body struct {
		Code string `json:"code"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil || strings.TrimSpace(body.Code) == "" {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_CODE", "Masukkan kode voucher.")
		return
	}
	code := strings.ToUpper(strings.TrimSpace(body.Code))

	tx, err := h.Pool.Begin(r.Context())
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memulai transaksi.")
		return
	}
	defer tx.Rollback(r.Context())

	var vID string
	var credits int64
	var active bool
	var maxUses, usedCount int
	err = tx.QueryRow(r.Context(), `
		SELECT id, credits, active, max_uses, used_count FROM vouchers WHERE UPPER(code) = $1 FOR UPDATE
	`, code).Scan(&vID, &credits, &active, &maxUses, &usedCount)
	if err != nil || !active {
		httpx.WriteError(w, http.StatusNotFound, "VOUCHER_INVALID", "Kode voucher tidak ditemukan atau nonaktif.")
		return
	}
	if usedCount >= maxUses {
		httpx.WriteError(w, http.StatusBadRequest, "VOUCHER_EXHAUSTED", "Kuota kode voucher ini sudah habis.")
		return
	}

	if _, err := tx.Exec(r.Context(), `INSERT INTO voucher_redemptions (voucher_id, user_id) VALUES ($1, $2)`, vID, c.UserID); err != nil {
		httpx.WriteError(w, http.StatusConflict, "ALREADY_REDEEMED", "Kode voucher sudah pernah digunakan di akun ini.")
		return
	}

	var newBalance int64
	if err := tx.QueryRow(r.Context(), `UPDATE users SET balance = balance + $1 WHERE id = $2 RETURNING balance`, credits, c.UserID).Scan(&newBalance); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal menambah saldo.")
		return
	}
	_, _ = tx.Exec(r.Context(), `UPDATE vouchers SET used_count = used_count + 1 WHERE id = $1`, vID)
	now := time.Now().UTC()
	_, _ = tx.Exec(r.Context(), `
		INSERT INTO transactions (id, user_id, user_email, description, type, amount, balance_after, reference_id, created_at)
		VALUES ($1, $2, $3, $4, 'redeem', $5, $6, $7, $8)
	`, fmt.Sprintf("trx_%d", now.UnixNano()), c.UserID, c.Email, "Redeem voucher "+code, credits, newBalance, "VCH-"+code, now)

	if err := tx.Commit(r.Context()); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal menyimpan redeem.")
		return
	}
	db.AppendActivity(r.Context(), h.Pool, c.UserID, c.Email, "topup", "Redeem voucher", fmt.Sprintf("Kode %s (+%d kredit)", code, credits), httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"added": credits, "balance": newBalance})
}

type topupScanner interface {
	Scan(dest ...any) error
}

// scanTopup kept compatible with AdminHandler.queryTopups (12 base columns)
func scanTopup(s topupScanner) (TopupOrderDTO, error) {
	var o TopupOrderDTO
	var exp, created time.Time
	var paidAt *time.Time
	err := s.Scan(
		&o.ID, &o.UserID, &o.UserEmail, &o.OrderID, &o.Amount, &o.Fee, &o.TotalPay,
		&o.Status, &o.QRISPayload, &exp, &created, &paidAt,
	)
	if err != nil {
		return o, err
	}
	o.ExpiresAt = exp.UTC().Format(time.RFC3339)
	o.CreatedAt = created.UTC().Format(time.RFC3339)
	if paidAt != nil {
		str := paidAt.UTC().Format(time.RFC3339)
		o.PaidAt = &str
	}
	return o, nil
}

func scanTopupFull(s topupScanner) (TopupOrderDTO, error) {
	var o TopupOrderDTO
	var exp, created time.Time
	var paidAt *time.Time
	err := s.Scan(
		&o.ID, &o.UserID, &o.UserEmail, &o.OrderID, &o.Amount, &o.Fee, &o.TotalPay, &o.NetAmount,
		&o.Status, &o.PaymentMethod, &o.ProviderPaymentID, &o.PaymentLinkURL, &o.QRISPayload,
		&exp, &created, &paidAt,
	)
	if err != nil {
		return o, err
	}
	o.ExpiresAt = exp.UTC().Format(time.RFC3339)
	o.CreatedAt = created.UTC().Format(time.RFC3339)
	if paidAt != nil {
		str := paidAt.UTC().Format(time.RFC3339)
		o.PaidAt = &str
	}
	return o, nil
}
