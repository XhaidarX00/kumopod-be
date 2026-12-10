package rotator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"kumopod-backend/internal/config"
)

type ProviderSpec struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	AdapterType  string `json:"adapterType"` // gemini | openai_compat
	BaseURL      string `json:"baseUrl"`
	EnvVarPrefix string `json:"envVarPrefix"`
	Status       string `json:"status"` // active | disabled
}

type KeyEntry struct {
	ID            string `json:"id"`
	Provider      string `json:"provider"`
	Alias         string `json:"alias"`
	APIKey        string `json:"-"` // never leaked directly in JSON
	MaskedKey     string `json:"maskedKey"`
	Enabled       bool   `json:"enabled"`
	RequestsCount int64  `json:"requestsCount"`
	ErrorsCount   int64  `json:"errorsCount"`
	RateLimitHits int64  `json:"rateLimitHits"`
	CooldownUntil *int64 `json:"cooldownUntil"`
	LastUsedAt    *int64 `json:"lastUsedAt"`
	LastError     string `json:"lastError,omitempty"`
}

type RotatorConfig struct {
	Strategy              string `json:"strategy"` // round_robin | least_used | failover
	CooldownMs            int64  `json:"cooldownMs"`
	CrossProviderFallback bool   `json:"crossProviderFallback"`
	LiveMode              bool   `json:"liveMode"`
}

type TraceEvent struct {
	ID                string `json:"id"`
	Timestamp         string `json:"timestamp"`
	RequestedProvider string `json:"requestedProvider"`
	SelectedProvider  string `json:"selectedProvider"`
	KeyAlias          string `json:"keyAlias"`
	Status            string `json:"status"` // ok | rate_limited_429 | fallback_ok | exhausted
	LatencyMs         int64  `json:"latencyMs"`
	Note              string `json:"note"`
}

type Selection struct {
	Key               *KeyEntry
	FallbackUsed      bool
	RequestedProvider string
	SelectedProvider  string
	Reason            string
}

type ChatMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type CompleteOptions struct {
	RequestedProvider string
	UpstreamModelID   string
	DisplayModelName  string
	StrategyOverride  string // optional: round_robin | least_used | failover
	FallbackProvider  string // optional: specific provider ID to try first on fallback
	Messages          []ChatMsg
}

type CompletionResult struct {
	Text             string
	PromptTokens     int
	CompletionTokens int
	LatencyMs        int64
	Selection        *Selection
}

type Engine struct {
	mu        sync.RWMutex
	rdb       *redis.Client
	appCfg    *config.Config
	cfg       RotatorConfig
	providers map[string]ProviderSpec
	keys      []*KeyEntry
	rrMem     map[string]int64
	traces    []TraceEvent
	httpCli   *http.Client
}

func NewEngine(appCfg *config.Config, rdb *redis.Client) *Engine {
	e := &Engine{
		rdb:    rdb,
		appCfg: appCfg,
		cfg: RotatorConfig{
			Strategy:              appCfg.RotatorStrategy,
			CooldownMs:            int64(appCfg.RotatorCooldownSeconds) * 1000,
			CrossProviderFallback: appCfg.RotatorCrossProviderFallback,
			LiveMode:              appCfg.RotatorLiveMode,
		},
		providers: map[string]ProviderSpec{
			"gemini": {
				ID:           "gemini",
				Name:         "Gemini Free",
				AdapterType:  "gemini",
				BaseURL:      "https://generativelanguage.googleapis.com/v1beta",
				EnvVarPrefix: "GEMINI_API_KEY",
				Status:       "active",
			},
			"openrouter": {
				ID:           "openrouter",
				Name:         "OpenRouter Free",
				AdapterType:  "openai_compat",
				BaseURL:      appCfg.OpenRouterBaseURL,
				EnvVarPrefix: "OPENROUTER_API_KEY",
				Status:       "active",
			},
			"grok": {
				ID:           "grok",
				Name:         "Grok / Groq Free",
				AdapterType:  "openai_compat",
				BaseURL:      appCfg.GrokBaseURL,
				EnvVarPrefix: "GROK_API_KEY",
				Status:       "active",
			},
			"opencode": {
				ID:           "opencode",
				Name:         "OpenCode Free",
				AdapterType:  "openai_compat",
				BaseURL:      appCfg.OpenCodeBaseURL,
				EnvVarPrefix: "OPENCODE_API_KEY",
				Status:       "active",
			},
		},
		rrMem:   make(map[string]int64),
		traces:  make([]TraceEvent, 0),
		httpCli: &http.Client{Timeout: 45 * time.Second},
	}

	e.loadFromProcessEnv()
	return e
}

func (e *Engine) SetProviders(specs []ProviderSpec) {
	e.mu.Lock()
	defer e.mu.Unlock()
	next := make(map[string]ProviderSpec, len(specs))
	for _, s := range specs {
		id := strings.ToLower(strings.TrimSpace(s.ID))
		if id == "" {
			continue
		}
		s.ID = id
		next[id] = s
	}
	if len(next) > 0 {
		e.providers = next
	}
}

func (e *Engine) UpsertProvider(spec ProviderSpec) {
	e.mu.Lock()
	defer e.mu.Unlock()
	spec.ID = strings.ToLower(strings.TrimSpace(spec.ID))
	if spec.ID != "" {
		e.providers[spec.ID] = spec
	}
}

func (e *Engine) RemoveProvider(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.providers, strings.ToLower(strings.TrimSpace(id)))
}

func (e *Engine) loadFromProcessEnv() {
	var lines []string
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.Contains(upper, "_API_KEY") {
			lines = append(lines, kv)
		}
	}
	parsed := e.ParseEnvText(strings.Join(lines, "\n"))
	if len(parsed) == 0 {
		parsed = e.ParseEnvText(strings.Join([]string{
			"GEMINI_API_KEYS=AIzaSyDemoGeminiAcc1_9f8a7b6c5d,AIzaSyDemoGeminiAcc2_4e3d2c1b0a",
			"OPENROUTER_API_KEYS=sk-or-v1-demoOpenRouterAcc1_a1b2c3,sk-or-v1-demoOpenRouterAcc2_d4e5f6",
			"GROK_API_KEYS=xai-demoGrokFreeAcc1_88776655",
			"OPENCODE_API_KEYS=oc-free-demoOpenCodeAcc1_112233",
		}, "\n"))
	}
	e.mu.Lock()
	e.keys = parsed
	e.mu.Unlock()
}

func MaskSecret(raw string) string {
	if raw == "" {
		return "••••••••"
	}
	if len(raw) <= 10 {
		return raw[:minInt(3, len(raw))] + "••••••"
	}
	return raw[:8] + "••••••" + raw[len(raw)-4:]
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (e *Engine) detectProvider(varName string) string {
	clean := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(varName)), "VITE_")
	// Check registered providers (supports custom providers like GROQ_API_KEY, CEREBRAS_API_KEY, DEEPSEEK_API_KEY)
	e.mu.RLock()
	for id, spec := range e.providers {
		prefix := strings.ToUpper(strings.TrimSpace(spec.EnvVarPrefix))
		if prefix != "" && strings.HasPrefix(clean, prefix) {
			e.mu.RUnlock()
			return id
		}
		if strings.HasPrefix(clean, strings.ToUpper(id)+"_API_KEY") {
			e.mu.RUnlock()
			return id
		}
	}
	e.mu.RUnlock()

	switch {
	case strings.HasPrefix(clean, "GEMINI_API_KEY"):
		return "gemini"
	case strings.HasPrefix(clean, "OPENROUTER_API_KEY"):
		return "openrouter"
	case strings.HasPrefix(clean, "GROK_API_KEY"), strings.HasPrefix(clean, "XAI_API_KEY"):
		return "grok"
	case strings.HasPrefix(clean, "OPENCODE_API_KEY"):
		return "opencode"
	default:
		return ""
	}
}

func (e *Engine) ParseEnvText(envText string) []*KeyEntry {
	var out []*KeyEntry
	counters := map[string]int{}
	for _, rawLine := range strings.Split(envText, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:eq])
		v := strings.Trim(strings.TrimSpace(line[eq+1:]), `"'`)
		if v == "" {
			continue
		}
		provider := e.detectProvider(k)
		if provider == "" {
			continue
		}
		for _, part := range strings.Split(v, ",") {
			secret := strings.TrimSpace(part)
			if secret == "" {
				continue
			}
			counters[provider]++
			idx := counters[provider]
			out = append(out, &KeyEntry{
				ID:        fmt.Sprintf("rk_%s_%d_%d", provider, time.Now().UnixNano(), idx),
				Provider:  provider,
				Alias:     fmt.Sprintf("%s-akun-%d", provider, idx),
				APIKey:    secret,
				MaskedKey: MaskSecret(secret),
				Enabled:   true,
			})
		}
	}
	return out
}

func (e *Engine) GetConfig() RotatorConfig {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.cfg
}

func (e *Engine) UpdateConfig(next RotatorConfig) RotatorConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	if next.Strategy == "round_robin" || next.Strategy == "least_used" || next.Strategy == "failover" {
		e.cfg.Strategy = next.Strategy
	}
	if next.CooldownMs >= 5000 {
		e.cfg.CooldownMs = next.CooldownMs
	}
	e.cfg.CrossProviderFallback = next.CrossProviderFallback
	e.cfg.LiveMode = next.LiveMode
	return e.cfg
}

func (e *Engine) ListKeys(ctx context.Context) []KeyEntry {
	e.mu.Lock()
	defer e.mu.Unlock()
	nowMs := time.Now().UnixMilli()
	res := make([]KeyEntry, 0, len(e.keys))
	for _, k := range e.keys {
		e.syncKeyCooldownLocked(ctx, k, nowMs)
		res = append(res, *k)
	}
	return res
}

func (e *Engine) AddKey(provider, alias, secret string) (*KeyEntry, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	e.mu.Lock()
	defer e.mu.Unlock()

	if _, ok := e.providers[provider]; !ok {
		return nil, fmt.Errorf("provider %q belum terdaftar. Tambahkan di menu Models & Routing -> Providers terlebih dahulu", provider)
	}
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return nil, errors.New("API key tidak boleh kosong")
	}

	count := 1
	for _, k := range e.keys {
		if k.Provider == provider {
			count++
		}
	}
	if strings.TrimSpace(alias) == "" {
		alias = fmt.Sprintf("%s-akun-%d", provider, count)
	}
	entry := &KeyEntry{
		ID:        fmt.Sprintf("rk_%s_%d", provider, time.Now().UnixNano()),
		Provider:  provider,
		Alias:     strings.TrimSpace(alias),
		APIKey:    secret,
		MaskedKey: MaskSecret(secret),
		Enabled:   true,
	}
	e.keys = append(e.keys, entry)
	cp := *entry
	return &cp, nil
}

func (e *Engine) ToggleKey(id string) (*KeyEntry, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, k := range e.keys {
		if k.ID == id {
			k.Enabled = !k.Enabled
			cp := *k
			return &cp, nil
		}
	}
	return nil, errors.New("key tidak ditemukan")
}

func (e *Engine) DeleteKey(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, k := range e.keys {
		if k.ID == id {
			e.keys = append(e.keys[:i], e.keys[i+1:]...)
			return nil
		}
	}
	return errors.New("key tidak ditemukan")
}

func (e *Engine) ReplaceFromEnvText(envText string) (int, error) {
	parsed := e.ParseEnvText(envText)
	if len(parsed) == 0 {
		return 0, errors.New("tidak ditemukan variabel API key yang valid")
	}
	e.mu.Lock()
	e.keys = parsed
	e.mu.Unlock()
	return len(parsed), nil
}

func (e *Engine) MarkCooldown(ctx context.Context, keyID, reason string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, k := range e.keys {
		if k.ID == keyID {
			until := time.Now().UnixMilli() + e.cfg.CooldownMs
			k.CooldownUntil = &until
			k.RateLimitHits++
			k.ErrorsCount++
			k.LastError = reason
			if e.rdb != nil {
				ttl := time.Duration(e.cfg.CooldownMs) * time.Millisecond
				_ = e.rdb.Set(ctx, fmt.Sprintf("rotator:cd:%s:%s", k.Provider, k.ID), reason, ttl).Err()
			}
			e.appendTraceLocked(TraceEvent{
				RequestedProvider: k.Provider,
				SelectedProvider:  k.Provider,
				KeyAlias:          k.Alias,
				Status:            "rate_limited_429",
				LatencyMs:         0,
				Note:              fmt.Sprintf("%s. Cooldown %d detik.", reason, e.cfg.CooldownMs/1000),
			})
			return nil
		}
	}
	return errors.New("key tidak ditemukan")
}

func (e *Engine) ResetAllCooldowns(ctx context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, k := range e.keys {
		k.CooldownUntil = nil
		k.LastError = ""
		if e.rdb != nil {
			_ = e.rdb.Del(ctx, fmt.Sprintf("rotator:cd:%s:%s", k.Provider, k.ID)).Err()
		}
	}
}

func (e *Engine) ListTraces() []TraceEvent {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]TraceEvent, len(e.traces))
	copy(out, e.traces)
	return out
}

func (e *Engine) appendTraceLocked(ev TraceEvent) {
	ev.ID = fmt.Sprintf("tr_%d", time.Now().UnixNano())
	ev.Timestamp = time.Now().UTC().Format(time.RFC3339)
	e.traces = append([]TraceEvent{ev}, e.traces...)
	if len(e.traces) > 50 {
		e.traces = e.traces[:50]
	}
}

func (e *Engine) syncKeyCooldownLocked(ctx context.Context, k *KeyEntry, nowMs int64) {
	if e.rdb != nil {
		ttl, err := e.rdb.PTTL(ctx, fmt.Sprintf("rotator:cd:%s:%s", k.Provider, k.ID)).Result()
		if err == nil && ttl > 0 {
			until := nowMs + ttl.Milliseconds()
			k.CooldownUntil = &until
			return
		}
	}
	if k.CooldownUntil != nil && *k.CooldownUntil <= nowMs {
		k.CooldownUntil = nil
	}
}

func (e *Engine) nextRRIndex(ctx context.Context, provider string) int64 {
	if e.rdb != nil {
		n, err := e.rdb.Incr(ctx, "rotator:rr:"+provider).Result()
		if err == nil {
			return n - 1
		}
	}
	idx := e.rrMem[provider]
	e.rrMem[provider] = idx + 1
	return idx
}

func (e *Engine) AcquireKey(ctx context.Context, requestedProvider, strategyOverride, preferredFallback string, exclude map[string]bool) (*Selection, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	requestedProvider = strings.ToLower(strings.TrimSpace(requestedProvider))
	strategy := e.cfg.Strategy
	if strategyOverride == "round_robin" || strategyOverride == "least_used" || strategyOverride == "failover" {
		strategy = strategyOverride
	}

	nowMs := time.Now().UnixMilli()
	pick := func(provider string) *KeyEntry {
		if spec, exists := e.providers[provider]; exists && spec.Status == "disabled" {
			return nil
		}
		var cands []*KeyEntry
		for _, k := range e.keys {
			if k.Provider != provider || !k.Enabled || exclude[k.ID] {
				continue
			}
			e.syncKeyCooldownLocked(ctx, k, nowMs)
			if k.CooldownUntil != nil && *k.CooldownUntil > nowMs {
				continue
			}
			cands = append(cands, k)
		}
		if len(cands) == 0 {
			return nil
		}
		switch strategy {
		case "least_used":
			sort.Slice(cands, func(i, j int) bool { return cands[i].RequestsCount < cands[j].RequestsCount })
			return cands[0]
		case "failover":
			return cands[0]
		default:
			idx := e.nextRRIndex(ctx, provider)
			return cands[int(idx)%len(cands)]
		}
	}

	if primary := pick(requestedProvider); primary != nil {
		return &Selection{
			Key:               primary,
			FallbackUsed:      false,
			RequestedProvider: requestedProvider,
			SelectedProvider:  requestedProvider,
			Reason:            fmt.Sprintf("Strategi %s memilih %s", strategy, primary.Alias),
		}, nil
	}

	// Build fallback provider order: preferredFallback first (if configured on model), then all active providers
	if e.cfg.CrossProviderFallback || preferredFallback != "" {
		var order []string
		seen := map[string]bool{requestedProvider: true}
		if pf := strings.ToLower(strings.TrimSpace(preferredFallback)); pf != "" && !seen[pf] {
			order = append(order, pf)
			seen[pf] = true
		}
		if e.cfg.CrossProviderFallback {
			var others []string
			for id := range e.providers {
				if !seen[id] {
					others = append(others, id)
				}
			}
			sort.Strings(others)
			order = append(order, others...)
		}
		for _, fbProv := range order {
			if fb := pick(fbProv); fb != nil {
				return &Selection{
					Key:               fb,
					FallbackUsed:      true,
					RequestedProvider: requestedProvider,
					SelectedProvider:  fbProv,
					Reason:            fmt.Sprintf("Semua key %s sedang cooldown/nonaktif, otomatis dialihkan ke %s", requestedProvider, fb.Alias),
				}, nil
			}
		}
	}

	e.appendTraceLocked(TraceEvent{
		RequestedProvider: requestedProvider,
		SelectedProvider:  requestedProvider,
		KeyAlias:          "-",
		Status:            "exhausted",
		LatencyMs:         0,
		Note:              fmt.Sprintf("Seluruh API key untuk %s habis atau sedang cooldown.", requestedProvider),
	})
	return nil, fmt.Errorf("semua API key untuk provider %s sedang cooldown atau nonaktif", requestedProvider)
}

func (e *Engine) RecordSuccess(sel *Selection, latencyMs int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	nowMs := time.Now().UnixMilli()
	sel.Key.RequestsCount++
	sel.Key.LastUsedAt = &nowMs
	sel.Key.LastError = ""

	status := "ok"
	if sel.FallbackUsed {
		status = "fallback_ok"
	}
	e.appendTraceLocked(TraceEvent{
		RequestedProvider: sel.RequestedProvider,
		SelectedProvider:  sel.SelectedProvider,
		KeyAlias:          sel.Key.Alias,
		Status:            status,
		LatencyMs:         latencyMs,
		Note:              sel.Reason,
	})
}

func (e *Engine) getProviderSpec(id string) ProviderSpec {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if spec, ok := e.providers[id]; ok {
		return spec
	}
	return ProviderSpec{ID: id, AdapterType: "openai_compat", BaseURL: e.appCfg.OpenRouterBaseURL}
}

func (e *Engine) Complete(ctx context.Context, opts CompleteOptions) (*CompletionResult, error) {
	start := time.Now()
	exclude := map[string]bool{}
	cfg := e.GetConfig()

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		sel, err := e.AcquireKey(ctx, opts.RequestedProvider, opts.StrategyOverride, opts.FallbackProvider, exclude)
		if err != nil {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, err
		}

		if !cfg.LiveMode {
			lastUser := ""
			if len(opts.Messages) > 0 {
				lastUser = opts.Messages[len(opts.Messages)-1].Content
			}
			text := buildMockReply(lastUser, opts.DisplayModelName)
			promptTok := maxInt(24, len(lastUser)/3)
			compTok := maxInt(48, len(text)/3)
			lat := maxInt64(160, time.Since(start).Milliseconds()+180)
			e.RecordSuccess(sel, lat)
			return &CompletionResult{
				Text:             text,
				PromptTokens:     promptTok,
				CompletionTokens: compTok,
				LatencyMs:        lat,
				Selection:        sel,
			}, nil
		}

		spec := e.getProviderSpec(sel.SelectedProvider)
		var text string
		var pTok, cTok int
		var callErr error
		var is429 bool

		if spec.AdapterType == "gemini" {
			text, pTok, cTok, is429, callErr = e.callGemini(ctx, spec.BaseURL, opts.UpstreamModelID, sel.Key.APIKey, opts.Messages)
		} else {
			text, pTok, cTok, is429, callErr = e.callOpenAICompat(ctx, spec.BaseURL, opts.UpstreamModelID, sel.Key.APIKey, opts.Messages)
		}

		if callErr == nil {
			lat := maxInt64(100, time.Since(start).Milliseconds())
			e.RecordSuccess(sel, lat)
			return &CompletionResult{
				Text:             text,
				PromptTokens:     pTok,
				CompletionTokens: cTok,
				LatencyMs:        lat,
				Selection:        sel,
			}, nil
		}

		lastErr = callErr
		exclude[sel.Key.ID] = true
		if is429 {
			_ = e.MarkCooldown(ctx, sel.Key.ID, "HTTP 429 dari upstream "+sel.SelectedProvider)
			continue
		}
	}

	return nil, fmt.Errorf("upstream AI gagal setelah 3 percobaan: %w", lastErr)
}

func (e *Engine) callGemini(ctx context.Context, baseURL, modelID, apiKey string, messages []ChatMsg) (string, int, int, bool, error) {
	type part struct {
		Text string `json:"text"`
	}
	type content struct {
		Role  string `json:"role"`
		Parts []part `json:"parts"`
	}
	var contents []content
	for _, m := range messages {
		role := "user"
		if m.Role == "assistant" {
			role = "model"
		}
		contents = append(contents, content{Role: role, Parts: []part{{Text: m.Content}}})
	}

	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://generativelanguage.googleapis.com/v1beta"
	}
	bodyBytes, _ := json.Marshal(map[string]any{"contents": contents})
	endpoint := fmt.Sprintf("%s/models/%s:generateContent?key=%s", strings.TrimRight(baseURL, "/"), modelID, apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", 0, 0, false, err
	}
	req.Header.Set("Content-Type", "application/json")

	log.Printf("[UPSTREAM:gemini] base=%s model=%s key=%s", baseURL, modelID, MaskSecret(apiKey))

	resp, err := e.httpCli.Do(req)
	if err != nil {
		return "", 0, 0, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		return "", 0, 0, true, fmt.Errorf("gemini HTTP %d", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return "", 0, 0, false, fmt.Errorf("gemini HTTP %d: %s", resp.StatusCode, string(raw))
	}

	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		UsageMetadata struct {
			PromptTokenCount     int `json:"promptTokenCount"`
			CandidatesTokenCount int `json:"candidatesTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", 0, 0, false, err
	}
	var sb strings.Builder
	if len(parsed.Candidates) > 0 {
		for _, p := range parsed.Candidates[0].Content.Parts {
			sb.WriteString(p.Text)
		}
	}
	out := sb.String()
	if out == "" {
		out = "Tidak ada respons teks dari Gemini."
	}
	pTok := maxInt(parsed.UsageMetadata.PromptTokenCount, 80)
	cTok := maxInt(parsed.UsageMetadata.CandidatesTokenCount, len(out)/4)
	return out, pTok, cTok, false, nil
}

func (e *Engine) callOpenAICompat(ctx context.Context, baseURL, modelID, apiKey string, messages []ChatMsg) (string, int, int, bool, error) {
	bodyBytes, _ := json.Marshal(map[string]any{
		"model":    modelID,
		"messages": messages,
	})
	endpoint := strings.TrimRight(baseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", 0, 0, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("X-Title", "KumoPod AI Gateway")

	log.Printf("[UPSTREAM:openai_compat] endpoint=%s model=%s key=%s", endpoint, modelID, MaskSecret(apiKey))

	resp, err := e.httpCli.Do(req)
	if err != nil {
		return "", 0, 0, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		return "", 0, 0, true, fmt.Errorf("upstream HTTP %d", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return "", 0, 0, false, fmt.Errorf("upstream HTTP %d: %s", resp.StatusCode, string(raw))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", 0, 0, false, err
	}
	out := ""
	if len(parsed.Choices) > 0 {
		out = parsed.Choices[0].Message.Content
	}
	if out == "" {
		out = "Tidak ada respons teks dari model."
	}
	pTok := maxInt(parsed.Usage.PromptTokens, 80)
	cTok := maxInt(parsed.Usage.CompletionTokens, len(out)/4)
	return out, pTok, cTok, false, nil
}

func buildMockReply(prompt, modelName string) string {
	trimmed := strings.TrimSpace(prompt)
	if len(trimmed) > 140 {
		trimmed = trimmed[:140] + "..."
	}
	return fmt.Sprintf(
		"Respons dari %s (KumoPod Backend Sandbox):\n\nPermintaan Anda (\"%s\") telah diproses oleh backend Golang melalui Multi-Provider Key Rotator. Aktifkan ROTATOR_LIVE_MODE=true di .env dan masukkan API key asli untuk memanggil upstream secara live.",
		modelName, trimmed,
	)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
