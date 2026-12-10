package config

import (
	"os"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

type Config struct {
	Port               string
	AppEnv             string
	CORSAllowedOrigins []string
	DatabaseURL        string
	AutoMigrate        bool
	AutoSeed           bool
	RedisURL           string
	JWTSecret          string
	JWTExpiryHours     int

	// Rotator defaults
	RotatorStrategy              string
	RotatorCooldownSeconds       int
	RotatorCrossProviderFallback bool
	RotatorLiveMode              bool
	OpenRouterBaseURL            string
	GrokBaseURL                  string
	OpenCodeBaseURL              string

	// SumoPod Payment Gateway (Sandbox / Production)
	SumoPodMPBaseURL       string
	SumoPodMPAPIKey        string
	SumoPodMPWebhookSecret string
	SumoPodMPWebhookToken  string
	SumoPodMPSuccessURL    string
	SumoPodMPCancelURL     string

	// Pods Orchestrator
	PodsOrchestratorMode string // auto | docker | simulator
	DockerSocketPath     string
	PodsBaseDomain       string
}

func Load() *Config {
	_ = godotenv.Load()

	originsRaw := envOr("CORS_ALLOWED_ORIGINS", "http://localhost:5173,http://127.0.0.1:5173")
	var origins []string
	for _, o := range strings.Split(originsRaw, ",") {
		o = strings.TrimSpace(o)
		if o != "" {
			origins = append(origins, o)
		}
	}

	return &Config{
		Port:                         envOr("PORT", "8080"),
		AppEnv:                       envOr("APP_ENV", "development"),
		CORSAllowedOrigins:           origins,
		DatabaseURL:                  envOr("DATABASE_URL", "postgres://kumopod:kumopod_secret@localhost:5432/kumopod?sslmode=disable"),
		AutoMigrate:                  envBool("AUTO_MIGRATE", false),
		AutoSeed:                     envBool("AUTO_SEED", false),
		RedisURL:                     strings.TrimSpace(os.Getenv("REDIS_URL")),
		JWTSecret:                    envOr("JWT_SECRET", "dev-only-kumopod-secret-change-in-production"),
		JWTExpiryHours:               envInt("JWT_EXPIRY_HOURS", 72),
		RotatorStrategy:              envOr("ROTATOR_STRATEGY", "round_robin"),
		RotatorCooldownSeconds:       envInt("ROTATOR_COOLDOWN_SECONDS", 60),
		RotatorCrossProviderFallback: envBool("ROTATOR_CROSS_PROVIDER_FALLBACK", false),
		RotatorLiveMode:              envBool("ROTATOR_LIVE_MODE", false),
		OpenRouterBaseURL:            envOr("OPENROUTER_BASE_URL", "https://openrouter.ai/api/v1"),
		GrokBaseURL:                  envOr("GROK_BASE_URL", "https://api.x.ai/v1"),
		OpenCodeBaseURL:              envOr("OPENCODE_BASE_URL", "https://api.opencode.ai/v1"),
		SumoPodMPBaseURL:             envOr("SUMOPOD_MP_BASE_URL", "https://api-pay-sandbox.sumopod.com/api/v1"),
		SumoPodMPAPIKey:              strings.TrimSpace(os.Getenv("SUMOPOD_MP_API_KEY")),
		SumoPodMPWebhookSecret:       strings.TrimSpace(os.Getenv("SUMOPOD_MP_WEBHOOK_SECRET")),
		SumoPodMPWebhookToken:        strings.TrimSpace(os.Getenv("SUMOPOD_MP_WEBHOOK_TOKEN")),
		SumoPodMPSuccessURL:          envOr("SUMOPOD_MP_SUCCESS_URL", "http://localhost:5173/billing?topup=success"),
		SumoPodMPCancelURL:           envOr("SUMOPOD_MP_CANCEL_URL", "http://localhost:5173/billing?topup=cancel"),
		PodsOrchestratorMode:         envOr("PODS_ORCHESTRATOR_MODE", "auto"),
		DockerSocketPath:             envOr("DOCKER_SOCKET_PATH", "/var/run/docker.sock"),
		PodsBaseDomain:               envOr("PODS_BASE_DOMAIN", "pods.kumopod.dev"),
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}
