package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"crevo-builder/internal/client/keypool"
	"crevo-builder/internal/models"
)

func TestGeminiMultiKeyInstantFailoverOn429And401(t *testing.T) {
	var mu sync.Mutex
	seenAuth := []string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		seenAuth = append(seenAuth, auth)
		mu.Unlock()

		switch auth {
		case "key-invalid":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`[{"error":{"code":401,"message":"API_KEY_INVALID"}}]`))
		case "key-ratelimited":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`[{"error":{"code":429,"message":"Resource exhausted. Please retry in 20s.","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"20s"}]}}]`))
		case "key-healthy":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Built cleanly!"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	cfg := models.ProviderConfig{
		APIKey:             "key-invalid",
		APIKeys:            []string{"key-invalid", "key-ratelimited", "key-healthy"},
		RotationStrategy:   keypool.StrategyFailover,
		KeyCooldownSeconds: 60,
		BaseURL:            srv.URL,
		Model:              "gemini-2.5-flash",
		MaxTokens:          1024,
		ProviderType:       "gemini",
	}

	cli := NewClientWithConfig(cfg, nil)
	cli.keyPool = keypool.New() // isolate test pool

	start := time.Now()
	resp, err := cli.Chat(context.Background(), []models.Message{{Role: "user", Content: "Build site"}}, nil)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("expected failover success, got error: %v", err)
	}
	if resp.Content != "Built cleanly!" {
		t.Fatalf("unexpected content: %q", resp.Content)
	}
	// Instant 0ms failover — must NOT sleep 20s waiting on the rate-limited key!
	if elapsed > 2*time.Second {
		t.Fatalf("expected instant failover without sleeping, took %v", elapsed)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenAuth) != 3 || seenAuth[0] != "key-invalid" || seenAuth[1] != "key-ratelimited" || seenAuth[2] != "key-healthy" {
		t.Fatalf("unexpected key rotation order: %v", seenAuth)
	}

	// Second request must go STRAIGHT to key-healthy without re-hitting invalid/rate-limited keys!
	seenAuth = nil
	resp2, err2 := cli.Chat(context.Background(), []models.Message{{Role: "user", Content: "Second turn"}}, nil)
	if err2 != nil || resp2.Content != "Built cleanly!" {
		t.Fatalf("second turn failed: err=%v resp=%+v", err2, resp2)
	}
	if len(seenAuth) != 1 || seenAuth[0] != "key-healthy" {
		t.Fatalf("expected direct routing to healthy key on second turn, got %v", seenAuth)
	}
}

func TestGeminiMultiKeyRoundRobinSpreadsAcrossPool(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		hits[auth]++
		mu.Unlock()

		var reqBody map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		if reqBody["reasoning_effort"] == "minimal" {
			t.Errorf("gemini-2.5-flash must not send reasoning_effort=minimal")
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":5,"total_tokens":10}}`))
	}))
	defer srv.Close()

	sharedPool := keypool.New()
	keys := []string{"k1", "k2", "k3"}

	for i := 0; i < 9; i++ {
		cli := NewClientWithConfig(models.ProviderConfig{
			APIKeys:          keys,
			RotationStrategy: keypool.StrategyRoundRobin,
			BaseURL:          srv.URL,
			Model:            "gemini-2.5-flash",
			ReasoningEffort:  "low",
			ProviderType:     "gemini",
		}, nil)
		cli.keyPool = sharedPool

		if _, err := cli.Chat(context.Background(), []models.Message{{Role: "user", Content: "hi"}}, nil); err != nil {
			t.Fatalf("turn %d failed: %v", i, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	for _, k := range keys {
		if hits[k] != 3 {
			t.Fatalf("expected 3 hits per key for 9 calls across 3 keys, got %v", hits)
		}
	}
}

func TestExtractRetryDelayUnwrapsGeminiArrayPayload(t *testing.T) {
	body := []byte(`[{"error":{"code":429,"message":"Quota exceeded","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"17s"}]}}]`)
	dur := extractRetryDelay("", body, 0)
	if dur < 18*time.Second || dur > 19*time.Second {
		t.Fatalf("expected ~18.5s retry delay from Gemini array payload, got %v", dur)
	}
}

func TestIsDailyQuotaErrorBodyDistinguishesRPMFromRPD(t *testing.T) {
	rpmBody := []byte(`[{"error":{"code":429,"message":"Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests (Requests per minute)","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerMinutePerProjectPerModel-FreeTier"}]}]}}]`)
	if isDailyQuotaErrorBody("Quota exceeded", rpmBody) {
		t.Fatalf("expected Gemini RPM error NOT to be classified as 24h daily exhaustion")
	}

	rpdDetailsOnly := []byte(`[{"error":{"code":429,"message":"Quota exceeded","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier"}]}]}}]`)
	if !isDailyQuotaErrorBody("Quota exceeded", rpdDetailsOnly) {
		t.Fatalf("expected Gemini PerDayPerProject violation in JSON details to be classified as daily exhaustion")
	}
}

func TestGeminiDailyQuotaFailoverToSiblingModel(t *testing.T) {
	// Verify 24h daily quota exhaustion isolates only the exhausted (key, model) bucket
	// while preserving sibling Gemini models and resetting cleanly at/after Pacific midnight.
	pool := keypool.New()
	scope := "https://generativelanguage.googleapis.com/v1beta/openai"
	now := time.Now()
	pool.MarkDailyExhausted(scope, "k1", "gemini-2.5-flash", now)
	pool.MarkDailyExhausted(scope, "k2", "gemini-2.5-flash", now)

	primarySel := pool.SelectOrdered(scope, "gemini-2.5-flash", keypool.StrategyRoundRobin, []string{"k1", "k2"}, now.Add(time.Second))
	if !primarySel[0].Degraded || !primarySel[1].Degraded {
		t.Fatalf("expected all keys degraded on gemini-2.5-flash")
	}
	siblingSel := pool.SelectOrdered(scope, "gemini-2.5-flash-lite", keypool.StrategyRoundRobin, []string{"k1", "k2"}, now.Add(time.Second))
	if siblingSel[0].Degraded || siblingSel[1].Degraded {
		t.Fatalf("expected sibling model gemini-2.5-flash-lite to remain healthy when primary model RPD exhausted")
	}

	// Verify model fallback pool ordering for official Gemini
	poolModels := getModelFallbackPool("gemini-2.5-flash", scope)
	if len(poolModels) < 2 || poolModels[0] != "gemini-2.5-flash" {
		t.Fatalf("expected primary model first in Gemini fallback pool, got %v", poolModels)
	}
}

