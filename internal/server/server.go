package server

import (
	"context"
	"fmt"
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/redis/go-redis/v9"

	"kumopod-backend/internal/auth"
	"kumopod-backend/internal/config"
	"kumopod-backend/internal/db"
	"kumopod-backend/internal/handlers"
	"kumopod-backend/internal/httpx"
	"kumopod-backend/internal/payment"
	"kumopod-backend/internal/pods"
	"kumopod-backend/internal/rotator"
)

// App holds the configured HTTP router, runtime config, and cleanup hook.
type App struct {
	Router           http.Handler
	Config           *config.Config
	OrchestratorMode string
	Close            func()
}

// New initializes database, Redis, and all HTTP routes for both standalone and serverless entrypoints.
func New(ctx context.Context) (*App, error) {
	cfg := config.Load()

	pool, err := db.ConnectAndMigrate(ctx, cfg.DatabaseURL, cfg.AutoMigrate, cfg.AutoSeed)
	if err != nil {
		return nil, fmt.Errorf("database init failed: %w", err)
	}

	var rdb *redis.Client
	if cfg.RedisURL != "" {
		opt, err := redis.ParseURL(cfg.RedisURL)
		if err != nil {
			log.Printf("warning: invalid REDIS_URL (%v), continuing with in-memory rotator state", err)
		} else {
			client := redis.NewClient(opt)
			if err := client.Ping(ctx).Err(); err != nil {
				log.Printf("warning: redis ping failed (%v), continuing with in-memory rotator state", err)
			} else {
				rdb = client
				log.Println("connected to Redis")
			}
		}
	}

	rotEngine := rotator.NewEngine(cfg, rdb)
	if err := handlers.SyncProvidersToRotator(ctx, pool, rotEngine); err != nil {
		log.Printf("warning: failed to sync providers from db: %v", err)
	}
	podOrch := pods.NewOrchestrator(cfg.PodsOrchestratorMode, cfg.DockerSocketPath)
	payAdapter := payment.NewAdapter(cfg.SumoPodMPBaseURL, cfg.SumoPodMPAPIKey, cfg.SumoPodMPWebhookSecret, cfg.SumoPodMPWebhookToken, cfg.SumoPodMPSuccessURL, cfg.SumoPodMPCancelURL)

	authH := &handlers.AuthHandler{Pool: pool, Cfg: cfg}
	billingH := &handlers.BillingHandler{Pool: pool, Payment: payAdapter}
	podsH := &handlers.PodsHandler{Pool: pool, Cfg: cfg, Orchestrator: podOrch}
	aiH := &handlers.AIHandler{Pool: pool, Rotator: rotEngine}
	settingsH := &handlers.SettingsHandler{Pool: pool}
	adminH := &handlers.AdminHandler{Pool: pool, Redis: rdb, Rotator: rotEngine, Orchestrator: podOrch}

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   cfg.CORSAllowedOrigins,
		AllowedMethods:   []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "Svix-Id", "Svix-Timestamp", "Svix-Signature", "X-Webhook-Token"},
		AllowCredentials: true,
		MaxAge:           300,
	}))

	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		redisStatus := "memory_fallback"
		if rdb != nil && rdb.Ping(r.Context()).Err() == nil {
			redisStatus = "connected"
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"status":           "ok",
			"postgres":         "connected",
			"redis":            redisStatus,
			"podsOrchestrator": podOrch.Mode(),
			"paymentMode":      map[bool]string{true: "sumopod_sandbox", false: "local_simulator"}[payAdapter.IsLiveConfigured()],
		})
	})

	r.Route("/api/v1", func(api chi.Router) {
		// Public Auth & Webhooks
		api.Post("/auth/register", authH.Register)
		api.Post("/auth/login", authH.Login)
		api.Post("/auth/google", authH.GoogleAuth)
		api.Post("/auth/otp/send", authH.SendOTP)
		api.Post("/auth/otp/verify", authH.VerifyOTP)
		api.Post("/auth/verify-email", authH.VerifyEmail)
		api.Post("/auth/forgot-password", authH.ForgotPassword)
		api.Post("/auth/reset-password", authH.ResetPassword)
		api.Post("/webhooks/sumopod", billingH.SumoPodWebhook)

		// OpenAI-compatible & Playground Chat endpoint (accepts JWT OR Customer API Key kp_live_...)
		api.With(auth.RequireAuthOrAPIKey(cfg.JWTSecret, pool, rdb)).Post("/chat/completions", aiH.ChatCompletions)

		// Authenticated User Routes
		api.Group(func(u chi.Router) {
			u.Use(auth.RequireAuth(cfg.JWTSecret, pool, rdb))

			u.Get("/me", authH.Me)

			// Billing
			u.Get("/billing/balance", billingH.Balance)
			u.Get("/billing/transactions", billingH.Transactions)
			u.Get("/billing/topups", billingH.TopupOrders)
			u.Post("/billing/topups", billingH.CreateTopup)
			u.Get("/billing/topups/{id}", billingH.GetTopupStatus)
			u.Post("/billing/topups/{id}/simulate", billingH.SimulateTopup)
			u.Post("/billing/redeem", billingH.Redeem)

			// Pods
			u.Get("/pod-templates", podsH.Templates)
			u.Get("/pod-plans", podsH.Plans)
			u.Get("/pods", podsH.List)
			u.Post("/pods", podsH.Create)
			u.Get("/pods/{id}", podsH.Get)
			u.Put("/pods/{id}", podsH.Update)
			u.Delete("/pods/{id}", podsH.Delete)
			u.Post("/pods/{id}/start", podsH.Action("start"))
			u.Post("/pods/{id}/stop", podsH.Action("stop"))
			u.Post("/pods/{id}/restart", podsH.Action("restart"))

			// AI & Chat Sessions
			u.Get("/ai/models", aiH.Models)
			u.Get("/ai/keys", aiH.ListKeys)
			u.Post("/ai/keys", aiH.CreateKey)
			u.Delete("/ai/keys/{id}", aiH.RevokeKey)
			u.Get("/ai/usage", aiH.Usage)
			u.Get("/chat/sessions", aiH.ListSessions)
			u.Post("/chat/sessions", aiH.CreateSession)
			u.Delete("/chat/sessions/{id}", aiH.DeleteSession)

			// Settings & Activity
			u.Put("/settings/profile", settingsH.UpdateProfile)
			u.Put("/settings/password", settingsH.ChangePassword)
			u.Get("/activity", settingsH.ActivityLogs)

			// Admin Console Routes (RBAC: RequireAdmin -> HTTP 403 for regular users)
			u.Route("/admin", func(adm chi.Router) {
				adm.Use(auth.RequireAdmin)

				adm.Get("/overview", adminH.Overview)
				adm.Get("/users", adminH.Users)
				adm.Post("/users/{id}/balance", adminH.AdjustUserBalance)
				adm.Patch("/users/{id}/status", adminH.UpdateUserStatus)

				adm.Get("/pods", adminH.GlobalPods)
				adm.Post("/pods/{id}/start", adminH.PodAction("start"))
				adm.Post("/pods/{id}/stop", adminH.PodAction("stop"))
				adm.Post("/pods/{id}/restart", adminH.PodAction("restart"))
				adm.Delete("/pods/{id}", adminH.DeletePod)

				adm.Get("/billing", adminH.GlobalBilling)
				adm.Post("/vouchers", adminH.CreateVoucher)
				adm.Patch("/vouchers/{id}", adminH.ToggleVoucher)
				adm.Delete("/vouchers/{id}", adminH.DeleteVoucher)

				// Models, Providers & Routing CRUD
				adm.Get("/providers", adminH.ListProviders)
				adm.Post("/providers", adminH.CreateProvider)
				adm.Put("/providers/{id}", adminH.UpdateProvider)
				adm.Delete("/providers/{id}", adminH.DeleteProvider)
				adm.Get("/models", adminH.ListModels)
				adm.Post("/models", adminH.CreateModel)
				adm.Put("/models/{id}", adminH.UpdateModel)
				adm.Delete("/models/{id}", adminH.DeleteModel)

				adm.Put("/pricing/models/{id}", adminH.UpdateModelPrice)
				adm.Put("/pricing/plans/{id}", adminH.UpdatePlanPrice)
				adm.Get("/audit-logs", adminH.AuditLogs)

				// Server-side Multi-Provider Key Rotator
				adm.Get("/rotator/config", adminH.GetRotatorConfig)
				adm.Put("/rotator/config", adminH.UpdateRotatorConfig)
				adm.Get("/rotator/keys", adminH.ListRotatorKeys)
				adm.Post("/rotator/keys", adminH.AddRotatorKey)
				adm.Patch("/rotator/keys/{id}", adminH.ToggleRotatorKey)
				adm.Delete("/rotator/keys/{id}", adminH.DeleteRotatorKey)
				adm.Post("/rotator/keys/{id}/cooldown", adminH.CooldownRotatorKey)
				adm.Post("/rotator/reset-cooldowns", adminH.ResetRotatorCooldowns)
				adm.Post("/rotator/import-env", adminH.ImportRotatorEnv)
				adm.Post("/rotator/test", adminH.TestRotator)
				adm.Get("/rotator/traces", adminH.ListRotatorTraces)
			})
		})
	})

	closeFn := func() {
		if rdb != nil {
			_ = rdb.Close()
		}
		pool.Close()
	}

	return &App{
		Router:           r,
		Config:           cfg,
		OrchestratorMode: podOrch.Mode(),
		Close:            closeFn,
	}, nil
}
