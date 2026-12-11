package db

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

//go:embed migrations/001_init.sql
var initMigrationSQL string

//go:embed migrations/002_models_routing.sql
var modelsRoutingMigrationSQL string

//go:embed migrations/003_sumopod_payment.sql
var sumopodPaymentMigrationSQL string

//go:embed migrations/004_auth_oauth_otp.sql
var authOAuthOTPMigrationSQL string

func ConnectAndMigrate(ctx context.Context, databaseURL string, autoMigrate, autoSeed bool) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}

	// Wajib untuk Supabase Transaction Pooler (PgBouncer port 6543) agar tidak error
	// "prepared statement already exists", sekaligus aman untuk Direct/Session (port 5432).
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	cfg.MaxConns = 10
	cfg.MinConns = 1
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pgx pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping supabase postgres: %w", err)
	}

	if autoMigrate {
		if _, err := pool.Exec(ctx, initMigrationSQL); err != nil {
			pool.Close()
			return nil, fmt.Errorf("run migration 001_init.sql: %w", err)
		}
		if _, err := pool.Exec(ctx, modelsRoutingMigrationSQL); err != nil {
			pool.Close()
			return nil, fmt.Errorf("run migration 002_models_routing.sql: %w", err)
		}
		if _, err := pool.Exec(ctx, sumopodPaymentMigrationSQL); err != nil {
			pool.Close()
			return nil, fmt.Errorf("run migration 003_sumopod_payment.sql: %w", err)
		}
		if _, err := pool.Exec(ctx, authOAuthOTPMigrationSQL); err != nil {
			pool.Close()
			return nil, fmt.Errorf("run migration 004_auth_oauth_otp.sql: %w", err)
		}
	}

	if autoSeed {
		if err := seedDefaults(ctx, pool); err != nil {
			pool.Close()
			return nil, fmt.Errorf("seed defaults: %w", err)
		}
	}

	return pool, nil
}

func seedDefaults(ctx context.Context, pool *pgxpool.Pool) error {
	userPass, err := bcrypt.GenerateFromPassword([]byte("demo1234"), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	adminPass, err := bcrypt.GenerateFromPassword([]byte("admin1234"), bcrypt.DefaultCost)
	if err != nil {
		return err
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, name, email, password_hash, role, status, email_verified, balance, company, website, billing_address, phone)
		VALUES
			('usr_01kumo', 'Raka Pratama', 'user@kumopod.dev', $1, 'user', 'active', TRUE, 120000, 'Studio Raka Digital', 'https://raka.dev', 'Jl. Kemang Raya No. 18, Jakarta Selatan', '+62 812-8840-2190'),
			('usr_admin_01', 'Ariaseta Operator', 'admin@kumopod.dev', $2, 'admin', 'active', TRUE, 0, 'KumoPod Operations', 'https://kumopod.dev', 'Menara KumoPod Lt. 8, Jakarta Pusat', '+62 811-2000-0001')
		ON CONFLICT (email) DO NOTHING
	`, string(userPass), string(adminPass))
	if err != nil {
		return err
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO pod_plans (id, name, vcpu, memory, storage, price_per_month)
		VALUES
			('small', 'Small', '0,5 vCPU', '512 MB RAM', '5 GB SSD', 25000),
			('medium', 'Medium', '1 vCPU', '1 GB RAM', '15 GB SSD', 55000),
			('large', 'Large', '2 vCPU', '2 GB RAM', '30 GB SSD', 110000)
		ON CONFLICT (id) DO NOTHING
	`)
	if err != nil {
		return err
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO ai_providers (id, name, adapter_type, base_url, env_var_prefix, status, is_builtin)
		VALUES
			('gemini', 'Gemini Free', 'gemini', 'https://generativelanguage.googleapis.com/v1beta', 'GEMINI_API_KEY', 'active', TRUE),
			('openrouter', 'OpenRouter Free', 'openai_compat', 'https://openrouter.ai/api/v1', 'OPENROUTER_API_KEY', 'active', TRUE),
			('grok', 'Grok / Groq Free', 'openai_compat', 'https://api.x.ai/v1', 'GROK_API_KEY', 'active', TRUE),
			('opencode', 'OpenCode Free', 'openai_compat', 'https://api.opencode.ai/v1', 'OPENCODE_API_KEY', 'active', TRUE)
		ON CONFLICT (id) DO NOTHING
	`)
	if err != nil {
		return err
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO ai_models (id, name, provider, provider_label, upstream_model_id, context_window, input_credit_per_1m, output_credit_per_1m, tier, description, status, allow_playground, allow_external_api)
		VALUES
			('gemini-2.5-flash-free', 'Gemini 2.5 Flash', 'gemini', 'Gemini Free', 'gemini-2.5-flash', 1000000, 1200, 3600, 'free_pool', 'Cepat untuk chat umum, ringkasan, dan ekstraksi data terstruktur.', 'active', TRUE, TRUE),
			('gemini-2.0-flash-lite-free', 'Gemini 2.0 Flash Lite', 'gemini', 'Gemini Free', 'gemini-2.0-flash-lite', 1000000, 800, 2400, 'free_pool', 'Biaya kredit paling hemat untuk beban kerja bervolume tinggi.', 'active', TRUE, TRUE),
			('openrouter-llama-3.3-70b-free', 'Llama 3.3 70B Instruct', 'openrouter', 'OpenRouter Free', 'meta-llama/llama-3.3-70b-instruct:free', 131072, 1000, 3000, 'free_pool', 'Model open-weight kuat untuk penalaran dan penulisan teknis.', 'active', TRUE, TRUE),
			('openrouter-qwen-2.5-coder-free', 'Qwen 2.5 Coder 32B', 'openrouter', 'OpenRouter Free', 'qwen/qwen-2.5-coder-32b-instruct:free', 32768, 1100, 3200, 'free_pool', 'Optimal untuk debugging, refactor, dan endpoint Golang/TypeScript.', 'active', TRUE, TRUE),
			('grok-free-fast', 'Grok 3 Mini Fast', 'grok', 'Grok / Groq Free', 'grok-3-mini-fast', 131072, 1400, 4000, 'free_pool', 'Latensi sangat rendah untuk respons instan dan otomasi chat.', 'active', TRUE, TRUE),
			('opencode-coder-free', 'OpenCode Coder v1', 'opencode', 'OpenCode Free', 'opencode/coder-free-v1', 65536, 900, 2800, 'free_pool', 'Model ringan khusus review kode, SQL query, dan Dockerfile.', 'active', TRUE, TRUE)
		ON CONFLICT (id) DO NOTHING
	`)
	if err != nil {
		return err
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO vouchers (id, code, credits, active, max_uses, used_count)
		VALUES
			('vch_1', 'KUMO50K', 50000, TRUE, 100, 0),
			('vch_2', 'WELCOME25K', 25000, TRUE, 250, 0),
			('vch_3', 'DEV100K', 100000, TRUE, 50, 0)
		ON CONFLICT (code) DO NOTHING
	`)
	return err
}

func AppendActivity(ctx context.Context, pool *pgxpool.Pool, userID, email, actType, action, detail, ip string) {
	id := fmt.Sprintf("act_%d", time.Now().UnixNano())
	_, _ = pool.Exec(ctx, `
		INSERT INTO activity_logs (id, user_id, actor_email, type, action, detail, ip_address)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, id, userID, email, actType, action, detail, ip)
}
