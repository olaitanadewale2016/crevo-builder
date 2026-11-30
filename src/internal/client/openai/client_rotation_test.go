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

	// Verify model fallback pool ordering for official Gemini (active non-deprecated buckets)
	poolModels := getModelFallbackPool("gemini-2.5-flash", scope)
	if len(poolModels) < 2 || poolModels[0] != "gemini-2.5-flash" {
		t.Fatalf("expected primary model first in Gemini fallback pool, got %v", poolModels)
	}
	for _, m := range poolModels {
		if m == "gemini-2.0-flash" || m == "gemini-2.0-flash-lite" {
			t.Fatalf("deprecated Gemini 2.0 model must not appear in fallback pool: %v", poolModels)
		}
	}
}

func TestGeminiMixed429And402And503FailsOverToHealthyKey(t *testing.T) {
	var mu sync.Mutex
	seenAuth := []string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		seenAuth = append(seenAuth, auth)
		mu.Unlock()

		switch auth {
		case "key-rpd-429":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`[{"error":{"code":429,"message":"Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests, limit: 20"}}]`))
		case "key-prepay-402":
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`[{"error":{"code":402,"message":"Your prepayment credits are depleted.","status":"RESOURCE_EXHAUSTED"}}]`))
		case "key-overload-503":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"message":"Service temporarily experiencing high demand"}}`))
		case "key-healthy":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Generated cleanly"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	cfg := models.ProviderConfig{
		APIKey:             "key-rpd-429",
		APIKeys:            []string{"key-rpd-429", "key-prepay-402", "key-overload-503", "key-healthy"},
		RotationStrategy:   keypool.StrategyFailover,
		KeyCooldownSeconds: 60,
		BaseURL:            srv.URL,
		Model:              "gemini-2.5-flash",
		MaxTokens:          1024,
		ProviderType:       "gemini",
	}

	cli := NewClientWithConfig(cfg, nil)
	cli.keyPool = keypool.New()

	resp, err := cli.Chat(context.Background(), []models.Message{{Role: "user", Content: "Build site"}}, nil)
	if err != nil {
		t.Fatalf("expected failover across 429/402/503 to key-healthy, got err=%v", err)
	}
	if resp.Content != "Generated cleanly" {
		t.Fatalf("unexpected content: %q", resp.Content)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenAuth) != 4 || seenAuth[3] != "key-healthy" {
		t.Fatalf("expected failover sequence through 4 keys to key-healthy, got %v", seenAuth)
	}

	// Verify HTTP 402 key stays quarantined on follow-up turn
	seenAuth = nil
	if _, err := cli.Chat(context.Background(), []models.Message{{Role: "user", Content: "Turn 2"}}, nil); err != nil {
		t.Fatalf("second turn failed: %v", err)
	}
	if len(seenAuth) != 1 || seenAuth[0] != "key-healthy" {
		t.Fatalf("expected direct routing to key-healthy after 402 quarantine, got %v", seenAuth)
	}
}

func TestGeminiMalformedFunctionCallAutoRecoversWithCreateFile(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	var secondReqTools []string
	var secondReqEffort string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ReasoningEffort string `json:"reasoning_effort"`
			Tools           []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		attempts++
		cur := attempts
		if cur == 2 {
			secondReqEffort = body.ReasoningEffort
			for _, tl := range body.Tools {
				secondReqTools = append(secondReqTools, tl.Function.Name)
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if cur == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"function_call_filter: MALFORMED_FUNCTION_CALL","index":0,"message":{"role":"assistant"}}],"usage":{"prompt_tokens":100,"completion_tokens":0,"total_tokens":100}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"createFile","arguments":"{\"path\":\"src/pages/Home.tsx\",\"content\":\"export default function Home(){return null;}\"}"}}]}}],"usage":{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}}`))
	}))
	defer srv.Close()

	cli := NewClientWithConfig(models.ProviderConfig{
		APIKey:          "key-1",
		BaseURL:         srv.URL,
		Model:           "gemini-2.5-flash",
		MaxTokens:       8192,
		ReasoningEffort: "medium",
		ProviderType:    "gemini",
	}, nil)
	cli.keyPool = keypool.New()

	tools := []models.ToolDefinition{
		{Name: "writeFiles", Description: "batch write", Parameters: map[string]interface{}{"type": "object"}},
		{Name: "createFile", Description: "single write", Parameters: map[string]interface{}{"type": "object"}},
		{Name: "verifyBuild", Description: "build", Parameters: map[string]interface{}{"type": "object"}},
	}

	resp, err := cli.Chat(context.Background(), []models.Message{{Role: "user", Content: "Build home page"}}, tools)
	if err != nil {
		t.Fatalf("expected automatic recovery from MALFORMED_FUNCTION_CALL, got err=%v", err)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "createFile" {
		t.Fatalf("expected recovered createFile tool call, got %+v", resp.ToolCalls)
	}
	if secondReqEffort != "none" {
		t.Fatalf("expected reasoning_effort=none on Gemini 2.5 Flash recovery retry, got %q", secondReqEffort)
	}
	for _, tl := range secondReqTools {
		if tl == "writeFiles" {
			t.Fatalf("expected writeFiles to be pruned in favor of single-file createFile on recovery retry, got %v", secondReqTools)
		}
	}
}

func TestGeminiForceToolCallAndVisionReasoning(t *testing.T) {
	var mu sync.Mutex
	var capturedToolChoice interface{}
	var capturedEffort string
	var capturedHasImage bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ToolChoice      interface{} `json:"tool_choice"`
			ReasoningEffort string      `json:"reasoning_effort"`
			Messages        []struct {
				Content interface{} `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		capturedToolChoice = body.ToolChoice
		capturedEffort = body.ReasoningEffort
		for _, m := range body.Messages {
			if arr, ok := m.Content.([]interface{}); ok && len(arr) > 1 {
				capturedHasImage = true
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_img_1","type":"function","function":{"name":"createFile","arguments":"{\"path\":\"src/pages/Home.tsx\",\"content\":\"export default function Home(){return null;}\"}"}}]}}],"usage":{"prompt_tokens":50,"completion_tokens":20,"total_tokens":70}}`))
	}))
	defer srv.Close()

	cli := NewClientWithConfig(models.ProviderConfig{
		APIKey:          "key-1",
		BaseURL:         srv.URL,
		Model:           "gemini-2.5-flash",
		MaxTokens:       8192,
		ReasoningEffort: "medium",
		ProviderType:    "gemini",
	}, nil)
	cli.keyPool = keypool.New()

	ctx := models.WithForceToolCall(context.Background())
	msgs := []models.Message{{
		Role:    "user",
		Content: "Clone this UI screenshot",
		Images: []models.ImageAttachment{{
			Filename:   "ui.png",
			MimeType:   "image/png",
			DataBase64: "iVBORw0KGgo=",
		}},
	}}
	tools := []models.ToolDefinition{
		{Name: "createFile", Description: "write file", Parameters: map[string]interface{}{"type": "object"}},
	}

	resp, err := cli.Chat(ctx, msgs, tools)
	if err != nil {
		t.Fatalf("expected vision + force tool call to succeed, got %v", err)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "createFile" {
		t.Fatalf("expected createFile tool call, got %+v", resp.ToolCalls)
	}
	if capturedToolChoice != "required" {
		t.Fatalf("expected tool_choice=required when WithForceToolCall set, got %v", capturedToolChoice)
	}
	if capturedEffort != "low" {
		t.Fatalf("expected reasoning_effort=low when reference image attached, got %q", capturedEffort)
	}
	if !capturedHasImage {
		t.Fatalf("expected multipart image_url payload to be sent to Gemini")
	}
}

