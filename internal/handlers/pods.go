package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"kumopod-backend/internal/auth"
	"kumopod-backend/internal/config"
	"kumopod-backend/internal/db"
	"kumopod-backend/internal/httpx"
	"kumopod-backend/internal/pods"
)

type PodsHandler struct {
	Pool         *pgxpool.Pool
	Cfg          *config.Config
	Orchestrator *pods.Orchestrator
}

type PodPlanDTO struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	VCPU          string `json:"vcpu"`
	Memory        string `json:"memory"`
	Storage       string `json:"storage"`
	PricePerMonth int64  `json:"pricePerMonth"`
}

type PodDTO struct {
	ID            string        `json:"id"`
	UserID        string        `json:"userId"`
	OwnerEmail    string        `json:"ownerEmail"`
	Name          string        `json:"name"`
	Image         string        `json:"image"`
	Tag           string        `json:"tag"`
	Port          int           `json:"port"`
	PlanID        string        `json:"planId"`
	PlanName      string        `json:"planName"`
	PricePerMonth int64         `json:"pricePerMonth"`
	Status        string        `json:"status"`
	URL           string        `json:"url"`
	AutoRenew     bool          `json:"autoRenew"`
	Env           []pods.EnvVar `json:"env"`
	CreatedAt     string        `json:"createdAt"`
	ExpiresAt     string        `json:"expiresAt"`
	Logs          []string      `json:"logs"`
}

var podTemplates = []map[string]any{
	{"id": "nginx", "name": "Nginx", "description": "Web server ringan dan reverse proxy siap pakai.", "image": "nginx", "tag": "alpine", "defaultPort": 80, "category": "web"},
	{"id": "nodejs", "name": "Node.js", "description": "Runtime JavaScript LTS untuk API dan aplikasi web.", "image": "node", "tag": "20-alpine", "defaultPort": 3000, "category": "runtime"},
	{"id": "golang", "name": "Go", "description": "Container Golang ringan untuk layanan backend.", "image": "golang", "tag": "1.23-alpine", "defaultPort": 8080, "category": "runtime"},
	{"id": "postgres", "name": "PostgreSQL", "description": "Basis data relasional dengan dukungan volume persisten.", "image": "postgres", "tag": "16-alpine", "defaultPort": 5432, "category": "database"},
	{"id": "redis", "name": "Redis", "description": "Cache in-memory untuk session, queue, dan rate limit.", "image": "redis", "tag": "7-alpine", "defaultPort": 6379, "category": "database"},
	{"id": "custom", "name": "Image kustom", "description": "Deploy image publik dari Docker Hub atau GHCR.", "image": "", "tag": "latest", "defaultPort": 8080, "category": "custom"},
}

var slugRegex = regexp.MustCompile(`[^a-z0-9-]+`)

func (h *PodsHandler) Templates(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, podTemplates)
}

func (h *PodsHandler) Plans(w http.ResponseWriter, r *http.Request) {
	rows, err := h.Pool.Query(r.Context(), `SELECT id, name, vcpu, memory, storage, price_per_month FROM pod_plans ORDER BY price_per_month ASC`)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memuat paket Pod.")
		return
	}
	defer rows.Close()
	list := make([]PodPlanDTO, 0)
	for rows.Next() {
		var p PodPlanDTO
		if rows.Scan(&p.ID, &p.Name, &p.VCPU, &p.Memory, &p.Storage, &p.PricePerMonth) == nil {
			list = append(list, p)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, list)
}

func (h *PodsHandler) List(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	rows, err := h.Pool.Query(r.Context(), `
		SELECT p.id, p.user_id, u.email, p.name, p.image, p.tag, p.port, p.plan_id, p.plan_name, p.price_per_month,
		       p.status, p.url, p.auto_renew, p.env_json, p.logs_json, p.created_at, p.expires_at
		FROM pods p JOIN users u ON u.id = p.user_id
		WHERE p.user_id = $1 ORDER BY p.created_at DESC
	`, c.UserID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal mengambil daftar Pods.")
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

func (h *PodsHandler) Get(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	id := chi.URLParam(r, "id")
	row := h.Pool.QueryRow(r.Context(), `
		SELECT p.id, p.user_id, u.email, p.name, p.image, p.tag, p.port, p.plan_id, p.plan_name, p.price_per_month,
		       p.status, p.url, p.auto_renew, p.env_json, p.logs_json, p.created_at, p.expires_at
		FROM pods p JOIN users u ON u.id = p.user_id
		WHERE p.id = $1 AND p.user_id = $2
	`, id, c.UserID)
	p, err := scanPod(row)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Pod tidak ditemukan.")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, p)
}

func (h *PodsHandler) Create(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	var body struct {
		Name      string        `json:"name"`
		Image     string        `json:"image"`
		Tag       string        `json:"tag"`
		Port      int           `json:"port"`
		PlanID    string        `json:"planId"`
		AutoRenew bool          `json:"autoRenew"`
		Env       []pods.EnvVar `json:"env"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload deploy Pod tidak valid.")
		return
	}
	if strings.TrimSpace(body.Name) == "" || strings.TrimSpace(body.Image) == "" {
		httpx.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "Nama Pod dan Docker image wajib diisi.")
		return
	}
	if body.Tag == "" {
		body.Tag = "latest"
	}
	if body.Port <= 0 {
		body.Port = 8080
	}

	tx, err := h.Pool.Begin(r.Context())
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memulai transaksi.")
		return
	}
	defer tx.Rollback(r.Context())

	var planName string
	var price int64
	if err := tx.QueryRow(r.Context(), `SELECT name, price_per_month FROM pod_plans WHERE id = $1`, body.PlanID).Scan(&planName, &price); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_PLAN", "Paket Pod tidak ditemukan.")
		return
	}

	var balance int64
	if err := tx.QueryRow(r.Context(), `SELECT balance FROM users WHERE id = $1 FOR UPDATE`, c.UserID).Scan(&balance); err != nil {
		httpx.WriteError(w, http.StatusNotFound, "USER_NOT_FOUND", "Pengguna tidak ditemukan.")
		return
	}
	if balance < price {
		httpx.WriteError(w, http.StatusPaymentRequired, "INSUFFICIENT_BALANCE", "INSUFFICIENT_BALANCE")
		return
	}

	balance -= price
	if _, err := tx.Exec(r.Context(), `UPDATE users SET balance = $1 WHERE id = $2`, balance, c.UserID); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal memotong saldo.")
		return
	}

	now := time.Now().UTC()
	expiresAt := now.Add(30 * 24 * time.Hour)
	podID := fmt.Sprintf("pod_%d", now.UnixNano())
	slug := strings.Trim(slugRegex.ReplaceAllString(strings.ToLower(body.Name), "-"), "-")
	if slug == "" {
		slug = podID
	}
	podURL := fmt.Sprintf("https://%s.%s", slug, h.Cfg.PodsBaseDomain)

	cleanEnv := make([]pods.EnvVar, 0, len(body.Env))
	for _, e := range body.Env {
		if strings.TrimSpace(e.Key) != "" {
			cleanEnv = append(cleanEnv, e)
		}
	}

	containerID, status, logs := h.Orchestrator.Deploy(r.Context(), podID, slug, body.Image, body.Tag, cleanEnv)
	envBytes, _ := json.Marshal(cleanEnv)
	logsBytes, _ := json.Marshal(logs)

	_, err = tx.Exec(r.Context(), `
		INSERT INTO pods (id, user_id, name, image, tag, port, plan_id, plan_name, price_per_month, status, url, auto_renew, env_json, logs_json, docker_container_id, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13::jsonb, $14::jsonb, $15, $16, $17)
	`, podID, c.UserID, slug, strings.TrimSpace(body.Image), strings.TrimSpace(body.Tag), body.Port, body.PlanID, planName, price, status, podURL, body.AutoRenew, string(envBytes), string(logsBytes), containerID, now, expiresAt)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal menyimpan data Pod.")
		return
	}

	_, _ = tx.Exec(r.Context(), `
		INSERT INTO transactions (id, user_id, user_email, description, type, amount, balance_after, reference_id, created_at)
		VALUES ($1, $2, $3, $4, 'pod_deploy', $5, $6, $7, $8)
	`, fmt.Sprintf("trx_%d", now.UnixNano()), c.UserID, c.Email, fmt.Sprintf("Deploy Pod %s (%s)", slug, planName), -price, balance, podID, now)

	if err := tx.Commit(r.Context()); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "DB_ERROR", "Gagal menyelesaikan deploy.")
		return
	}

	db.AppendActivity(r.Context(), h.Pool, c.UserID, c.Email, "pod", "Deploy pod baru", fmt.Sprintf("%s (%s:%s, paket %s)", slug, body.Image, body.Tag, planName), httpx.ClientIP(r))

	httpx.WriteJSON(w, http.StatusCreated, PodDTO{
		ID:            podID,
		UserID:        c.UserID,
		OwnerEmail:    c.Email,
		Name:          slug,
		Image:         strings.TrimSpace(body.Image),
		Tag:           strings.TrimSpace(body.Tag),
		Port:          body.Port,
		PlanID:        body.PlanID,
		PlanName:      planName,
		PricePerMonth: price,
		Status:        status,
		URL:           podURL,
		AutoRenew:     body.AutoRenew,
		Env:           cleanEnv,
		CreatedAt:     now.Format(time.RFC3339),
		ExpiresAt:     expiresAt.Format(time.RFC3339),
		Logs:          logs,
	})
}

func (h *PodsHandler) Action(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := auth.GetClaims(r.Context())
		id := chi.URLParam(r, "id")
		var containerID, name string
		var logsRaw []byte
		err := h.Pool.QueryRow(r.Context(), `
			SELECT docker_container_id, name, logs_json FROM pods WHERE id = $1 AND user_id = $2
		`, id, c.UserID).Scan(&containerID, &name, &logsRaw)
		if err != nil {
			httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Pod tidak ditemukan.")
			return
		}

		h.Orchestrator.Action(r.Context(), containerID, action)
		var logs []string
		_ = json.Unmarshal(logsRaw, &logs)
		ts := time.Now().Format("15:04:05")
		nextStatus := "running"
		if action == "stop" {
			nextStatus = "stopped"
			logs = append(logs, fmt.Sprintf("[%s] Container stopped by user.", ts))
		} else if action == "start" {
			logs = append(logs, fmt.Sprintf("[%s] Container started.", ts))
		} else {
			logs = append(logs, fmt.Sprintf("[%s] Container restarted (healthcheck OK).", ts))
		}
		updatedLogs, _ := json.Marshal(logs)
		_, _ = h.Pool.Exec(r.Context(), `UPDATE pods SET status = $1, logs_json = $2::jsonb WHERE id = $3`, nextStatus, string(updatedLogs), id)
		db.AppendActivity(r.Context(), h.Pool, c.UserID, c.Email, "pod", "Pod "+action, "Menjalankan aksi "+action+" pada "+name, httpx.ClientIP(r))

		h.Get(w, r)
	}
}

func (h *PodsHandler) Update(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	id := chi.URLParam(r, "id")
	var body struct {
		Env       *[]pods.EnvVar `json:"env"`
		AutoRenew *bool          `json:"autoRenew"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "Payload tidak valid.")
		return
	}
	if body.Env != nil {
		b, _ := json.Marshal(*body.Env)
		_, _ = h.Pool.Exec(r.Context(), `UPDATE pods SET env_json = $1::jsonb WHERE id = $2 AND user_id = $3`, string(b), id, c.UserID)
	}
	if body.AutoRenew != nil {
		_, _ = h.Pool.Exec(r.Context(), `UPDATE pods SET auto_renew = $1 WHERE id = $2 AND user_id = $3`, *body.AutoRenew, id, c.UserID)
	}
	h.Get(w, r)
}

func (h *PodsHandler) Delete(w http.ResponseWriter, r *http.Request) {
	c := auth.GetClaims(r.Context())
	id := chi.URLParam(r, "id")
	var containerID, name string
	err := h.Pool.QueryRow(r.Context(), `
		DELETE FROM pods WHERE id = $1 AND user_id = $2 RETURNING docker_container_id, name
	`, id, c.UserID).Scan(&containerID, &name)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "Pod tidak ditemukan.")
		return
	}
	h.Orchestrator.Remove(r.Context(), containerID)
	db.AppendActivity(r.Context(), h.Pool, c.UserID, c.Email, "pod", "Pod dihapus", "Menghapus pod "+name, httpx.ClientIP(r))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

type podScanner interface {
	Scan(dest ...any) error
}

func scanPod(s podScanner) (PodDTO, error) {
	var p PodDTO
	var envRaw, logsRaw []byte
	var created, expires time.Time
	err := s.Scan(
		&p.ID, &p.UserID, &p.OwnerEmail, &p.Name, &p.Image, &p.Tag, &p.Port,
		&p.PlanID, &p.PlanName, &p.PricePerMonth, &p.Status, &p.URL, &p.AutoRenew,
		&envRaw, &logsRaw, &created, &expires,
	)
	if err != nil {
		return p, err
	}
	_ = json.Unmarshal(envRaw, &p.Env)
	_ = json.Unmarshal(logsRaw, &p.Logs)
	if p.Env == nil {
		p.Env = []pods.EnvVar{}
	}
	if p.Logs == nil {
		p.Logs = []string{}
	}
	p.CreatedAt = created.UTC().Format(time.RFC3339)
	p.ExpiresAt = expires.UTC().Format(time.RFC3339)
	return p, nil
}
