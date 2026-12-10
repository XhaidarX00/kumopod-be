package payment

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type Adapter struct {
	baseURL       string
	apiKey        string
	webhookSecret string
	webhookToken  string
	successURL    string
	cancelURL     string
	cli           *http.Client
}

type CreatePaymentInput struct {
	OrderID         string
	Amount          int64  // Total amount sent to SumoPod (Option A: credit + fee)
	PaymentMethod   string // "QRIS" | "QRIS_INSTANT"
	ExpiresInHours  int
	SuccessURL      string
	CancelURL       string
}

type PaymentResult struct {
	PaymentID      string
	OrderID        string
	Amount         int64
	Fee            int64
	NetAmount      int64
	PaymentLinkURL string
	QRISPayload    string
	Status         string
	ExpiresAt      time.Time
}

func NewAdapter(baseURL, apiKey, webhookSecret, webhookToken, successURL, cancelURL string) *Adapter {
	return &Adapter{
		baseURL:       strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiKey:        strings.TrimSpace(apiKey),
		webhookSecret: strings.TrimSpace(webhookSecret),
		webhookToken:  strings.TrimSpace(webhookToken),
		successURL:    strings.TrimSpace(successURL),
		cancelURL:     strings.TrimSpace(cancelURL),
		cli:           &http.Client{Timeout: 15 * time.Second},
	}
}

func (a *Adapter) IsLiveConfigured() bool {
	return a.apiKey != ""
}

func (a *Adapter) CreatePayment(ctx context.Context, in CreatePaymentInput) (*PaymentResult, error) {
	method := NormalizeMethod(in.PaymentMethod)
	expHours := in.ExpiresInHours
	if expHours <= 0 {
		expHours = 1
	}
	if expHours > 24 {
		expHours = 24
	}

	if a.apiKey == "" {
		// Deterministic local sandbox simulator when SUMOPOD_MP_API_KEY is empty
		now := time.Now().UTC()
		qrisStr := fmt.Sprintf(
			"00020101021226620014ID.KUMOPOD.QRIS0118936005030000089824540%d5802ID5907KumoPod6007Jakarta6304%s",
			in.Amount, in.OrderID[maxInt(0, len(in.OrderID)-4):],
		)
		return &PaymentResult{
			PaymentID:      "",
			OrderID:        in.OrderID,
			Amount:         in.Amount,
			Fee:            0,
			NetAmount:      in.Amount,
			PaymentLinkURL: "",
			QRISPayload:    qrisStr,
			Status:         "pending",
			ExpiresAt:      now.Add(15 * time.Minute),
		}, nil
	}

	reqBody := map[string]any{
		"order_id":                 in.OrderID,
		"amount":                   in.Amount,
		"currency":                 "IDR",
		"expires_in_hours":         expHours,
		"payment_method_type_code": method,
	}
	successURL := in.SuccessURL
	if successURL == "" {
		successURL = a.successURL
	}
	cancelURL := in.CancelURL
	if cancelURL == "" {
		cancelURL = a.cancelURL
	}
	if successURL != "" {
		reqBody["success_return_url"] = successURL
	}
	if cancelURL != "" {
		reqBody["cancel_return_url"] = cancelURL
	}

	payloadBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal sumopod request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/payments", bytes.NewReader(payloadBytes))
	if err != nil {
		return nil, fmt.Errorf("build sumopod request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", a.apiKey)

	resp, err := a.cli.Do(req)
	if err != nil {
		return nil, fmt.Errorf("hubungi SumoPod gagal: %w", err)
	}
	defer resp.Body.Close()

	rawResp, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("SumoPod HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}

	var parsed struct {
		PaymentID      string `json:"payment_id"`
		OrderID        string `json:"order_id"`
		Amount         int64  `json:"amount"`
		Fee            int64  `json:"fee"`
		NetAmount      int64  `json:"net_amount"`
		PaymentLinkURL string `json:"payment_link_url"`
		Status         string `json:"status"`
		ExpiresAt      string `json:"expires_at"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return nil, fmt.Errorf("parse respons SumoPod gagal: %w", err)
	}
	if parsed.PaymentLinkURL == "" {
		return nil, fmt.Errorf("SumoPod tidak mengembalikan payment_link_url")
	}

	expTime, err := time.Parse(time.RFC3339, parsed.ExpiresAt)
	if err != nil {
		expTime = time.Now().UTC().Add(time.Duration(expHours) * time.Hour)
	}

	return &PaymentResult{
		PaymentID:      parsed.PaymentID,
		OrderID:        parsed.OrderID,
		Amount:         parsed.Amount,
		Fee:            parsed.Fee,
		NetAmount:      parsed.NetAmount,
		PaymentLinkURL: parsed.PaymentLinkURL,
		QRISPayload:    parsed.PaymentLinkURL,
		Status:         parsed.Status,
		ExpiresAt:      expTime.UTC(),
	}, nil
}

// VerifyWebhookRequest checks SumoPod webhook authenticity using Svix HMAC-SHA256
// (SUMOPOD_MP_WEBHOOK_SECRET) and/or X-Webhook-Token (SUMOPOD_MP_WEBHOOK_TOKEN).
func (a *Adapter) VerifyWebhookRequest(r *http.Request, rawBody []byte) bool {
	if a.webhookSecret == "" && a.webhookToken == "" {
		return true
	}
	if a.webhookSecret != "" {
		if !a.VerifySvixSignature(
			r.Header.Get("Svix-Id"),
			r.Header.Get("Svix-Timestamp"),
			r.Header.Get("Svix-Signature"),
			rawBody,
		) {
			return false
		}
	}
	if a.webhookToken != "" {
		if !a.VerifyWebhookToken(r.Header.Get("X-Webhook-Token")) {
			return false
		}
	}
	return true
}

func (a *Adapter) VerifySvixSignature(svixID, svixTimestamp, svixSignature string, rawBody []byte) bool {
	if a.webhookSecret == "" {
		return true
	}
	if svixID == "" || svixTimestamp == "" || svixSignature == "" {
		return false
	}

	// Replay attack protection: 5-minute window
	tsSec, err := strconv.ParseInt(strings.TrimSpace(svixTimestamp), 10, 64)
	if err != nil {
		return false
	}
	diff := time.Now().Unix() - tsSec
	if diff < -300 || diff > 300 {
		return false
	}

	secretBytes, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(a.webhookSecret, "whsec_"))
	if err != nil || len(secretBytes) == 0 {
		return false
	}

	signedContent := svixID + "." + svixTimestamp + "." + string(rawBody)
	mac := hmac.New(sha256.New, secretBytes)
	mac.Write([]byte(signedContent))
	expectedSignature := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	// svix-signature may contain multiple space-separated "v1,<sig>" values
	for _, part := range strings.Fields(svixSignature) {
		sig := strings.TrimPrefix(part, "v1,")
		if hmac.Equal([]byte(sig), []byte(expectedSignature)) {
			return true
		}
	}
	return false
}

func (a *Adapter) VerifyWebhookToken(receivedToken string) bool {
	if a.webhookToken == "" {
		return true
	}
	if receivedToken == "" {
		return false
	}
	return hmac.Equal([]byte(a.webhookToken), []byte(strings.TrimSpace(receivedToken)))
}

func NormalizeMethod(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "QRIS_INSTANT":
		return "QRIS_INSTANT"
	default:
		return "QRIS"
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
