package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"crevo-builder/internal/client/keypool"
	"crevo-builder/internal/models"

	openai "github.com/sashabaranov/go-openai"
	"github.com/sirupsen/logrus"
)

// Client implements AIProvider using OpenAI or compatible APIs
type Client struct {
	client           *openai.Client
	httpClient       *http.Client
	apiKey           string
	apiKeys          []string
	rotationStrategy string
	keyCooldown      time.Duration
	poolScope        string
	keyPool          *keypool.Pool
	baseURL          string
	model            string
	maxTokens        int
	reasoningEffort  string
	logger           *logrus.Logger
	retryConfig      models.RetryConfig
	onRetry          models.RetryCallback

	// Session-cached parameter negotiation flags (avoid re-probing rejected params every turn)
	negMu                       sync.Mutex
	minimalReasoningUnsupported bool
	reasoningStripped           bool
	tokenFieldSwapped           bool
	tokenCapStripped            bool
	extraContentStripped        bool
	visionUnsupported           bool
	forceToolCallUnsupported    bool
	resolvedEndpoint            string
}

// Ensure Client implements AIProvider
var _ models.AIProvider = (*Client)(nil)

type chatRequest struct {
	Model               string        `json:"model"`
	Messages            []chatMessage `json:"messages"`
	Tools               []chatTool    `json:"tools,omitempty"`
	ToolChoice          interface{}   `json:"tool_choice,omitempty"`
	MaxTokens           int           `json:"max_tokens,omitempty"`
	MaxCompletionTokens int           `json:"max_completion_tokens,omitempty"`
	ReasoningEffort     string        `json:"reasoning_effort,omitempty"`
	Temperature         *float64      `json:"temperature,omitempty"`
}

type chatMessage struct {
	Role       string         `json:"role"`
	Content    interface{}    `json:"content,omitempty"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type chatContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *chatImageURL `json:"image_url,omitempty"`
}

type chatImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

type chatToolCall struct {
	ID           string                 `json:"id"`
	Type         string                 `json:"type"`
	Function     chatFunctionCall       `json:"function"`
	ExtraContent map[string]interface{} `json:"extra_content,omitempty"`
}

type chatFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatTool struct {
	Type     string          `json:"type"`
	Function chatFunctionDef `json:"function"`
}

type chatFunctionDef struct {
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	Parameters  interface{} `json:"parameters,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Role      string         `json:"role"`
			Content   *string        `json:"content"`
			ToolCalls []chatToolCall `json:"tool_calls,omitempty"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

// NewClient creates a new OpenAI client (backward compatible)
func NewClient(apiKey string, model string, maxTokens int) *Client {
	return NewClientWithConfig(models.ProviderConfig{
		APIKey:    apiKey,
		Model:     model,
		MaxTokens: maxTokens,
	}, nil)
}

// NewClientWithConfig creates a client with full configuration
func NewClientWithConfig(cfg models.ProviderConfig, logger *logrus.Logger) *Client {
	return NewClientWithRetry(cfg, logger, models.DefaultRetryConfig(), nil)
}

// NewClientWithRetry creates a client with custom retry configuration
func NewClientWithRetry(cfg models.ProviderConfig, logger *logrus.Logger, retryConfig models.RetryConfig, onRetry models.RetryCallback) *Client {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	baseURL = strings.TrimRight(baseURL, "/")

	httpClient := &http.Client{
		Timeout: 300 * time.Second,
	}

	allKeys := keypool.NormalizeKeys(cfg.APIKey, cfg.APIKeys)
	primaryKey := cfg.APIKey
	if primaryKey == "" && len(allKeys) > 0 {
		primaryKey = allKeys[0]
	}

	openaiConfig := openai.DefaultConfig(primaryKey)
	openaiConfig.BaseURL = strings.TrimSuffix(baseURL, "/chat/completions")
	openaiConfig.HTTPClient = httpClient
	oaiClient := openai.NewClientWithConfig(openaiConfig)

	model := cfg.Model
	if model == "" {
		model = "gpt-4o"
	}

	maxTokens := cfg.MaxTokens
	if maxTokens == 0 {
		maxTokens = 16384
	}

	keyCooldown := keypool.DefaultCooldown
	if cfg.KeyCooldownSeconds >= 5 {
		secs := cfg.KeyCooldownSeconds
		if secs > 600 {
			secs = 600
		}
		keyCooldown = time.Duration(secs) * time.Second
	}

	return &Client{
		client:           oaiClient,
		httpClient:       httpClient,
		apiKey:           primaryKey,
		apiKeys:          allKeys,
		rotationStrategy: keypool.NormalizeStrategy(cfg.RotationStrategy),
		keyCooldown:      keyCooldown,
		poolScope:        strings.ToLower(baseURL),
		keyPool:          keypool.Global(),
		baseURL:          baseURL,
		model:            model,
		maxTokens:        maxTokens,
		reasoningEffort:  cfg.ReasoningEffort,
		logger:           logger,
		retryConfig:      retryConfig,
		onRetry:          onRetry,
	}
}

// SetRetryCallback sets the callback for retry events
func (c *Client) SetRetryCallback(callback models.RetryCallback) {
	c.onRetry = callback
}

// convertMessage converts our Message to OpenAI format (for backwards compatibility)
func (c *Client) convertMessage(msg models.Message) openai.ChatCompletionMessage {
	m := openai.ChatCompletionMessage{
		Role:    msg.Role,
		Content: msg.Content,
	}

	if msg.ToolCallID != "" {
		m.ToolCallID = msg.ToolCallID
	}
	if len(msg.ToolCalls) > 0 {
		m.ToolCalls = ConvertToolCallsToOpenAI(msg.ToolCalls)
	}
	return m
}

// getModelFallbackPool returns an ordered list of models to try.
// Always prioritizes the admin/user's exact configured model first.
// For official Google Gemini (googleapis.com), appends sibling free-tier model buckets ONLY as
// emergency failover if the primary model hits Google's 24-hour daily quota ceiling (e.g. limit: 20/day).
func getModelFallbackPool(currentModel string, baseURL string) []string {
	isOfficialGemini := strings.Contains(strings.ToLower(baseURL), "googleapis.com")
	if currentModel != "" {
		if !isOfficialGemini {
			return []string{currentModel}
		}
		pool := []string{currentModel}
		seen := map[string]bool{strings.ToLower(currentModel): true}
		for _, fallback := range []string{
			"gemini-2.5-flash-lite",
			"gemini-2.5-flash",
			"gemini-3.5-flash-lite",
			"gemini-3.5-flash",
			"gemini-3.8-flash",
		} {
			if !seen[fallback] {
				seen[fallback] = true
				pool = append(pool, fallback)
			}
		}
		return pool
	}

	// Only if no model was specified at all do we provide a sensible default:
	if isOfficialGemini || strings.Contains(strings.ToLower(baseURL), "gemini") {
		return []string{"gemini-2.5-flash-lite", "gemini-2.5-flash", "gemini-3.5-flash-lite", "gemini-3.5-flash", "gemini-3.8-flash"}
	}
	if strings.Contains(baseURL, "openrouter.ai") {
		return []string{"openrouter/free"}
	}
	return []string{"gpt-4o"}
}

// resolveChatEndpoint normalizes any OpenAI-compatible base URL into a chat completions endpoint.
// Supports: https://host/v1, https://host/v1/, https://host/v1/chat/completions, https://host/api/v1, or bare https://host
func resolveChatEndpoint(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return "https://api.openai.com/v1/chat/completions"
	}
	lower := strings.ToLower(trimmed)
	if strings.HasSuffix(lower, "/chat/completions") || strings.Contains(lower, "/chat/completions?") {
		return trimmed
	}
	return trimmed + "/chat/completions"
}

// buildV1FallbackEndpoint constructs a /v1/chat/completions fallback when a bare custom base URL returns 404
func buildV1FallbackEndpoint(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	lower := strings.ToLower(trimmed)
	if trimmed == "" || strings.HasSuffix(lower, "/chat/completions") || strings.HasSuffix(lower, "/v1") || strings.Contains(lower, "/v1/") {
		return ""
	}
	return trimmed + "/v1/chat/completions"
}

// requiresMaxCompletionTokens returns true for OpenAI reasoning/GPT-5 models that reject max_tokens on official OpenAI
func requiresMaxCompletionTokens(model string, baseURL string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	isOfficialOpenAI := baseURL == "" || strings.Contains(strings.ToLower(baseURL), "api.openai.com")
	if !isOfficialOpenAI {
		return false
	}
	return strings.HasPrefix(m, "o1") ||
		strings.HasPrefix(m, "o3") ||
		strings.HasPrefix(m, "o4") ||
		strings.HasPrefix(m, "gpt-5")
}

// parseToolCallArguments safely parses JSON tool call arguments from any OpenAI-compatible provider,
// tolerating empty strings, "null", whitespace, or markdown code fences on parameterless/noisy tools.
func parseToolCallArguments(raw string) (map[string]interface{}, error) {
	args := make(map[string]interface{})
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return args, nil
	}
	// Strip markdown fences if a custom model wrapped JSON arguments in ```json ... ```
	if strings.HasPrefix(trimmed, "```") {
		if idx := strings.Index(trimmed, "\n"); idx != -1 {
			trimmed = trimmed[idx+1:]
		}
		trimmed = strings.TrimSuffix(strings.TrimSpace(trimmed), "```")
		trimmed = strings.TrimSpace(trimmed)
	}
	if err := json.Unmarshal([]byte(trimmed), &args); err == nil {
		if args == nil {
			args = make(map[string]interface{})
		}
		return args, nil
	}
	// Try extracting the outermost JSON object if the model added trailing/leading text
	start := strings.Index(trimmed, "{")
	end := strings.LastIndex(trimmed, "}")
	if start != -1 && end > start {
		if err := json.Unmarshal([]byte(trimmed[start:end+1]), &args); err == nil {
			if args == nil {
				args = make(map[string]interface{})
			}
			return args, nil
		}
	}
	return nil, fmt.Errorf("failed to parse tool arguments: invalid JSON (%q)", raw)
}

func normalizeOpenAIImageMime(mimeType string) string {
	clean := strings.TrimSpace(strings.ToLower(strings.Split(mimeType, ";")[0]))
	switch clean {
	case "image/jpg", "image/jpeg", "image/jfif", "image/pjpeg":
		return "image/jpeg"
	case "image/png", "image/webp", "image/gif":
		return clean
	default:
		return ""
	}
}

func buildOpenAIUserContentParts(text string, images []models.ImageAttachment) []chatContentPart {
	parts := make([]chatContentPart, 0, 1+len(images))
	hasImagePart := false
	if text != "" {
		parts = append(parts, chatContentPart{
			Type: "text",
			Text: text,
		})
	}
	for _, img := range images {
		if img.DataBase64 == "" {
			continue
		}
		mime := normalizeOpenAIImageMime(img.MimeType)
		if mime == "" {
			continue
		}
		hasImagePart = true
		parts = append(parts, chatContentPart{
			Type: "image_url",
			ImageURL: &chatImageURL{
				URL: fmt.Sprintf("data:%s;base64,%s", mime, img.DataBase64),
			},
		})
	}
	if !hasImagePart {
		return nil
	}
	return parts
}

func hasMultipartUserImages(msgs []chatMessage) bool {
	for _, cm := range msgs {
		if parts, ok := cm.Content.([]chatContentPart); ok && len(parts) > 0 {
			return true
		}
	}
	return false
}

func downgradeChatMessagesToText(msgs []chatMessage) []chatMessage {
	out := make([]chatMessage, len(msgs))
	copy(out, msgs)
	for i, cm := range out {
		if parts, ok := cm.Content.([]chatContentPart); ok {
			var txt strings.Builder
			for _, p := range parts {
				if p.Type == "text" && p.Text != "" {
					if txt.Len() > 0 {
						txt.WriteString("\n")
					}
					txt.WriteString(p.Text)
				}
			}
			s := txt.String()
			cm.Content = &s
			out[i] = cm
		}
	}
	return out
}

func isVisionUnsupportedError(lowerErr string) bool {
	if strings.Contains(lowerErr, "image_url") ||
		strings.Contains(lowerErr, "vision") ||
		strings.Contains(lowerErr, "multimodal") ||
		strings.Contains(lowerErr, "does not support image") ||
		strings.Contains(lowerErr, "not support image") ||
		strings.Contains(lowerErr, "images are not supported") ||
		strings.Contains(lowerErr, "image input") {
		return true
	}
	if strings.Contains(lowerErr, "image") &&
		(strings.Contains(lowerErr, "unsupported") || strings.Contains(lowerErr, "not supported") || strings.Contains(lowerErr, "invalid")) {
		return true
	}
	if strings.Contains(lowerErr, "content") &&
		(strings.Contains(lowerErr, "expected a string") ||
			strings.Contains(lowerErr, "expected string") ||
			strings.Contains(lowerErr, "must be a string") ||
			strings.Contains(lowerErr, "cannot unmarshal array")) {
		return true
	}
	return false
}

// Chat sends messages and returns response with potential tool calls
func (c *Client) Chat(ctx context.Context, messages []models.Message, tools []models.ToolDefinition) (*models.Response, error) {
	// Snapshot session-cached negotiation state so rejected parameters are never re-sent
	c.negMu.Lock()
	cachedModel := c.model
	cachedMinimalUnsupported := c.minimalReasoningUnsupported
	cachedReasoningStripped := c.reasoningStripped
	cachedTokenFieldSwapped := c.tokenFieldSwapped
	cachedTokenCapStripped := c.tokenCapStripped
	cachedExtraContentStripped := c.extraContentStripped
	cachedVisionUnsupported := c.visionUnsupported
	cachedForceToolCallUnsupported := c.forceToolCallUnsupported
	cachedResolvedEndpoint := c.resolvedEndpoint
	c.negMu.Unlock()

	isGeminiEndpoint := strings.Contains(strings.ToLower(c.baseURL), "googleapis.com") ||
		strings.Contains(strings.ToLower(cachedModel), "gemini")

	chatMessages := make([]chatMessage, 0, len(messages))
	for _, msg := range messages {
		cm := chatMessage{
			Role: msg.Role,
		}
		multipartSet := false
		if msg.Role == "user" && len(msg.Images) > 0 && !cachedVisionUnsupported {
			if parts := buildOpenAIUserContentParts(msg.Content, msg.Images); len(parts) > 0 {
				cm.Content = parts
				multipartSet = true
			}
		}
		if !multipartSet && (msg.Content != "" || (msg.Role != "assistant" && len(msg.ToolCalls) == 0)) {
			cCopy := msg.Content
			cm.Content = &cCopy
		}
		if msg.ToolCallID != "" {
			cm.ToolCallID = msg.ToolCallID
		}
		if len(msg.ToolCalls) > 0 {
			cm.ToolCalls = make([]chatToolCall, len(msg.ToolCalls))
			for i, tc := range msg.ToolCalls {
				argsBytes, _ := json.Marshal(tc.Arguments)
				var extra map[string]interface{}
				if isGeminiEndpoint && !cachedExtraContentStripped && len(tc.ExtraContent) > 0 {
					extra = tc.ExtraContent
				}
				cm.ToolCalls[i] = chatToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: chatFunctionCall{
						Name:      tc.Name,
						Arguments: string(argsBytes),
					},
					ExtraContent: extra,
				}
			}
		}
		chatMessages = append(chatMessages, cm)
	}

	chatTools := make([]chatTool, len(tools))
	for i, tool := range tools {
		chatTools[i] = chatTool{
			Type: "function",
			Function: chatFunctionDef{
				Name:        tool.Name,
				Description: tool.Description,
				Parameters:  tool.Parameters,
			},
		}
	}

	modelsToTry := getModelFallbackPool(cachedModel, c.baseURL)
	endpoint := resolveChatEndpoint(c.baseURL)
	if cachedResolvedEndpoint != "" {
		endpoint = cachedResolvedEndpoint
	}
	v1Fallback := buildV1FallbackEndpoint(c.baseURL)
	hasAttachedImages := hasMultipartUserImages(chatMessages)
	forceToolCall := models.ShouldForceToolCall(ctx) && len(chatTools) > 0 && !cachedForceToolCallUnsupported

	startTime := time.Now()

	var finalResp chatResponse
	var lastErr error
	var primaryDailyQuotaErr error
	success := false

	for modelIdx, candidateModel := range modelsToTry {
		reqPayload := chatRequest{
			Model:    candidateModel,
			Messages: chatMessages,
			Tools:    chatTools,
		}
		if forceToolCall {
			reqPayload.ToolChoice = "required"
		}
		if !cachedTokenCapStripped && c.maxTokens > 0 {
			effectiveMaxTokens := c.maxTokens
			// Gemini 2.0 Flash / Flash-Lite hard cap output at 8192 tokens; clamp on failover to avoid a wasted 400 probe
			if strings.Contains(strings.ToLower(candidateModel), "gemini-2.0") && effectiveMaxTokens > 8192 {
				effectiveMaxTokens = 8192
			}
			useMaxCompletion := requiresMaxCompletionTokens(candidateModel, c.baseURL)
			if cachedTokenFieldSwapped {
				useMaxCompletion = !useMaxCompletion
			}
			if useMaxCompletion {
				reqPayload.MaxCompletionTokens = effectiveMaxTokens
			} else {
				reqPayload.MaxTokens = effectiveMaxTokens
			}
		}

		if !cachedReasoningStripped {
			effortLower := strings.ToLower(strings.TrimSpace(c.reasoningEffort))
			if isGeminiOrThinkingModel(candidateModel) {
				// Prevent thinking models (gemini-2.5/3/4, gemma-4, thinking, hydrogen) from burning
				// 20-50s of hidden reasoning tokens or corrupting large JSON tool call arguments.
				// Gemini 2.5 Flash/Flash-Lite support "none" (zero thinking overhead on tool calls when not high effort);
				// Gemini 2.5 Pro and Gemini 3+ keep "low"/"minimal".
				lowerCand := strings.ToLower(candidateModel)
				isGemini25 := strings.Contains(lowerCand, "gemini-2.5")
				isGemini25Pro := isGemini25 && strings.Contains(lowerCand, "pro")
				switch effortLower {
				case "high":
					reqPayload.ReasoningEffort = "high"
				case "low":
					if isGemini25 && !isGemini25Pro && len(chatTools) > 0 && !hasAttachedImages {
						reqPayload.ReasoningEffort = "none"
					} else if cachedMinimalUnsupported || isGemini25 {
						reqPayload.ReasoningEffort = "low"
					} else {
						reqPayload.ReasoningEffort = "minimal"
					}
				default: // "medium" or ""
					if isGemini25 && !isGemini25Pro && len(chatTools) > 0 && !hasAttachedImages {
						reqPayload.ReasoningEffort = "none"
					} else {
						reqPayload.ReasoningEffort = "low"
					}
				}
			} else if supportsReasoningEffort(candidateModel) {
				// OpenAI/DeepSeek/xAI reasoning models: keep "low" on routine/follow-up turns unless "high" is explicitly requested
				if effortLower == "high" {
					reqPayload.ReasoningEffort = "high"
				} else {
					reqPayload.ReasoningEffort = "low"
				}
			}
		}

		// Gemini tool-calling reliability: use low sampling temperature (0.2) to avoid malformed JSON quotes/escaping
		// on large TSX/CSS createFile/writeFiles payloads while preserving UI copy quality.
		if isGeminiEndpoint && len(chatTools) > 0 {
			geminiToolTemp := 0.2
			reqPayload.Temperature = &geminiToolTemp
		}

		reqBodyBytes, err := json.Marshal(reqPayload)
		if err != nil {
			return nil, fmt.Errorf("failed to serialize request: %w", err)
		}

		if c.logger != nil {
			c.logger.WithFields(logrus.Fields{
				"model":      candidateModel,
				"endpoint":   endpoint,
				"messages":   len(messages),
				"max_tokens": c.maxTokens,
				"key_pool":   len(c.apiKeys),
			}).Debug("Sending chat request")
		}

		minimalUnsupported := cachedMinimalUnsupported
		reasoningStripped := cachedReasoningStripped
		tokenFieldSwapped := cachedTokenFieldSwapped
		tokenCapStripped := cachedTokenCapStripped
		extraContentStripped := cachedExtraContentStripped
		visionUnsupported := cachedVisionUnsupported
		forceToolCallUnsupported := cachedForceToolCallUnsupported
		v1Retried := v1Fallback != "" && endpoint == v1Fallback
		activeEndpoint := endpoint

		pool := c.keyPool
		if pool == nil {
			pool = keypool.Global()
		}
		candidateKeys := c.apiKeys
		if len(candidateKeys) == 0 {
			candidateKeys = []string{c.apiKey}
		}
		hasMultiKeyPool := len(candidateKeys) > 1
		maxWaves := 2
		if !hasMultiKeyPool {
			maxWaves = 4
		}
		allKeysDailyExhausted := false

		for wave := 0; wave < maxWaves && !success; wave++ {
			selections := pool.SelectOrdered(c.poolScope, candidateModel, c.rotationStrategy, candidateKeys, time.Now())
			if len(selections) == 0 {
				selections = []keypool.Selection{{Key: c.apiKey}}
			}

			// Partition selections: try all immediately healthy keys first (0ms failover!).
			// If NO keys are healthy on this model:
			// - If all keys are daily-exhausted / invalid (Degraded), skip immediately to the next sibling model!
			// - If some keys are only in short RPM cooldown, sleep once for the earliest cooldown (capped at 10s) and try them.
			var keysThisWave []keypool.Selection
			var earliestCooling *keypool.Selection
			allDegraded := true
			for i := range selections {
				sel := selections[i]
				if !sel.Degraded {
					allDegraded = false
				}
				if !sel.Cooling && !sel.Degraded {
					keysThisWave = append(keysThisWave, sel)
				} else if sel.Cooling && earliestCooling == nil {
					sCopy := sel
					earliestCooling = &sCopy
				}
			}

			if len(keysThisWave) == 0 {
				if allDegraded && modelIdx < len(modelsToTry)-1 {
					allKeysDailyExhausted = true
					break
				}
				if earliestCooling != nil {
					waitDur := earliestCooling.WaitDuration
					if waitDur > 10*time.Second {
						waitDur = 10 * time.Second
					}
					if waitDur > 0 && wave > 0 {
						if c.logger != nil {
							c.logger.Warnf("All %d key(s) cooling on %s; waiting %v before wave %d/%d", len(selections), candidateModel, waitDur, wave+1, maxWaves)
						}
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-time.After(waitDur):
						}
					}
					// Try all non-degraded cooling keys (or single-key fallback)
					for _, sel := range selections {
						if !sel.Degraded || !hasMultiKeyPool {
							keysThisWave = append(keysThisWave, sel)
						}
					}
				}
				if len(keysThisWave) == 0 {
					if modelIdx < len(modelsToTry)-1 {
						allKeysDailyExhausted = true
						break
					}
					keysThisWave = selections[:1]
				}
			}

			fatalModelErr := false
			malformedHintAdded := false
			for keyStep, sel := range keysThisWave {
				if success || fatalModelErr {
					break
				}

				malformedRetries := 0
				// Allow up to 4 in-place parameter self-healing retries (400/422/404 v1Fallback/MALFORMED_FUNCTION_CALL) on the same key
				for negAttempt := 0; negAttempt < 5; negAttempt++ {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					default:
					}

					activeKey := sel.Key
					if activeKey != "" {
						pool.Acquire(c.poolScope, activeKey, time.Now())
					}

					httpReq, reqErr := http.NewRequestWithContext(ctx, "POST", activeEndpoint, bytes.NewReader(reqBodyBytes))
					if reqErr != nil {
						if activeKey != "" {
							pool.Release(c.poolScope, activeKey)
						}
						lastErr = reqErr
						fatalModelErr = true
						break
					}
					httpReq.Header.Set("Content-Type", "application/json")
					httpReq.Header.Set("Accept", "application/json")
					httpReq.Header.Set("User-Agent", models.HTTPUserAgent)
					if activeKey != "" {
						httpReq.Header.Set("Authorization", "Bearer "+activeKey)
					}
					if strings.Contains(strings.ToLower(activeEndpoint), "openrouter.ai") {
						httpReq.Header.Set("HTTP-Referer", "https://crevoai.com")
						httpReq.Header.Set("X-Title", "Crevo")
					}

					httpResp, doErr := c.httpClient.Do(httpReq)
					if activeKey != "" {
						pool.Release(c.poolScope, activeKey)
					}
					if doErr != nil {
						lastErr = doErr
						if activeKey != "" {
							pool.MarkRateLimited(c.poolScope, activeKey, 10*time.Second, time.Now())
						}
						if !hasMultiKeyPool {
							time.Sleep(time.Duration(wave+1) * 500 * time.Millisecond)
						}
						break // Rotate to next key immediately
					}

					bodyBytes, readErr := io.ReadAll(httpResp.Body)
					httpResp.Body.Close()
					if readErr != nil {
						lastErr = readErr
						break
					}

					if httpResp.StatusCode >= 200 && httpResp.StatusCode < 300 {
						trimmedBody := strings.TrimSpace(string(bodyBytes))
						if strings.HasPrefix(strings.ToLower(trimmedBody), "<!doctype") || strings.HasPrefix(strings.ToLower(trimmedBody), "<html") {
							lastErr = fmt.Errorf("invalid API base URL (%s): endpoint returned HTML instead of JSON", activeEndpoint)
							if !v1Retried && v1Fallback != "" {
								v1Retried = true
								activeEndpoint = v1Fallback
								c.negMu.Lock()
								c.resolvedEndpoint = activeEndpoint
								c.negMu.Unlock()
								continue
							}
							fatalModelErr = true
							break
						}
						var cr chatResponse
						if unmarshalErr := json.Unmarshal(bodyBytes, &cr); unmarshalErr != nil {
							lastErr = fmt.Errorf("failed to decode response from %s: %w", activeEndpoint, unmarshalErr)
							break
						}

						// Check if the AI provider filtered out tool calls due to malformed call format
						if len(cr.Choices) > 0 {
							finishReason := cr.Choices[0].FinishReason
							if strings.Contains(finishReason, "MALFORMED_FUNCTION_CALL") && len(cr.Choices[0].Message.ToolCalls) == 0 {
								lastErr = fmt.Errorf("AI provider filtered malformed function call: %s", finishReason)
								if malformedRetries < 2 {
									malformedRetries++
									zeroTemp := 0.0
									reqPayload.Temperature = &zeroTemp
									if !reasoningStripped {
										lowerCand := strings.ToLower(candidateModel)
										if strings.Contains(lowerCand, "gemini-2.5") && !strings.Contains(lowerCand, "pro") {
											reqPayload.ReasoningEffort = "none"
										} else if !minimalUnsupported && !strings.Contains(lowerCand, "gemini-2.5") {
											reqPayload.ReasoningEffort = "minimal"
										}
									}
									reqPayload.Tools = pruneWriteFilesIfCreateFileExists(reqPayload.Tools)
									if !malformedHintAdded {
										malformedHintAdded = true
										hintText := "SYSTEM RECOVERY: Your previous tool call failed JSON validation (MALFORMED_FUNCTION_CALL). Call createFile for ONE single file at a time (e.g., src/pages/Home.tsx first) with strictly valid JSON-escaped strings (properly escape quotes as \\\", backslashes as \\\\, and newlines as \\n). Never bundle huge multi-file code blobs into one call."
										reqPayload.Messages = append(reqPayload.Messages, chatMessage{
											Role:    "system",
											Content: &hintText,
										})
									}
									if reBytes, mErr := json.Marshal(reqPayload); mErr == nil {
										reqBodyBytes = reBytes
										if c.logger != nil {
											c.logger.Warnf("Model %s returned %s on attempt %d, retrying cleanly with createFile + temp=0", candidateModel, finishReason, malformedRetries)
										}
										continue
									}
								}
								if c.logger != nil {
									c.logger.Warnf("Model %s returned malformed function call (%s), failing over", candidateModel, finishReason)
								}
								fatalModelErr = true
								break // Try next model in pool
							}
						}

						if activeKey != "" {
							pool.MarkSuccess(c.poolScope, activeKey)
						}
						finalResp = cr
						success = true
						c.negMu.Lock()
						c.resolvedEndpoint = activeEndpoint
						prevModel := c.model
						if candidateModel != c.model {
							c.model = candidateModel
						}
						c.negMu.Unlock()
						if candidateModel != prevModel && c.logger != nil {
							c.logger.WithFields(logrus.Fields{
								"previous_model": prevModel,
								"new_model":      candidateModel,
							}).Info("Successfully switched to fallback model")
						}
						break
					}

					// Parse error from upstream (handles both standard JSON objects and Gemini's JSON array wrapper)
					type upstreamErrStruct struct {
						Error struct {
							Message string `json:"message"`
						} `json:"error"`
						Message string `json:"message"`
						Detail  string `json:"detail"`
					}
					var errObj upstreamErrStruct
					_ = json.Unmarshal(bodyBytes, &errObj)
					errMsg := errObj.Error.Message
					if errMsg == "" {
						var errArr []upstreamErrStruct
						if json.Unmarshal(bodyBytes, &errArr) == nil && len(errArr) > 0 {
							errMsg = errArr[0].Error.Message
							if errMsg == "" {
								errMsg = errArr[0].Message
							}
						}
					}
					if errMsg == "" {
						errMsg = errObj.Message
					}
					if errMsg == "" {
						errMsg = errObj.Detail
					}
					if errMsg == "" {
						errMsg = string(bodyBytes)
						if len(errMsg) > 400 {
							errMsg = errMsg[:400] + "..."
						}
					}
					lastErr = fmt.Errorf("HTTP %d (%s): %s", httpResp.StatusCode, candidateModel, errMsg)
					lowerErr := strings.ToLower(errMsg)

					// If bare custom base URL returned 404 (missing /v1), automatically retry with /v1/chat/completions
					if httpResp.StatusCode == 404 && !v1Retried && v1Fallback != "" {
						v1Retried = true
						activeEndpoint = v1Fallback
						c.negMu.Lock()
						c.resolvedEndpoint = activeEndpoint
						c.negMu.Unlock()
						if c.logger != nil {
							c.logger.Warnf("Endpoint %s returned 404, retrying with %s", endpoint, activeEndpoint)
						}
						continue
					}

					// Automatic parameter negotiation on HTTP 400 / 422 for custom OpenAI-compatible gateways
					if httpResp.StatusCode == 400 || httpResp.StatusCode == 422 {
						// Treat per-key API key / billing errors returned with HTTP 400 as per-key quarantine + instant failover
						if strings.Contains(lowerErr, "api_key_invalid") ||
							strings.Contains(lowerErr, "api key not valid") ||
							strings.Contains(lowerErr, "invalid api key") ||
							strings.Contains(lowerErr, "prepayment") ||
							strings.Contains(lowerErr, "credits are depleted") {
							if activeKey != "" {
								pool.MarkInvalid(c.poolScope, activeKey, keypool.DefaultInvalidDuration, time.Now())
							}
							if hasMultiKeyPool && keyStep < len(keysThisWave)-1 {
								if c.logger != nil {
									c.logger.Warnf("Key %s returned key/billing error (%d) on %s; quarantined 15m and failing over to next key", sel.Fingerprint, httpResp.StatusCode, candidateModel)
								}
								break
							}
							if !hasMultiKeyPool {
								return nil, lastErr
							}
							break
						}

						mutated := false

						if !visionUnsupported && hasMultipartUserImages(reqPayload.Messages) && isVisionUnsupportedError(lowerErr) {
							visionUnsupported = true
							reqPayload.Messages = downgradeChatMessagesToText(reqPayload.Messages)
							mutated = true
							c.negMu.Lock()
							c.visionUnsupported = true
							c.negMu.Unlock()
							if c.logger != nil {
								c.logger.Warnf("Model %s rejected multimodal image input (%d), retrying text-only", candidateModel, httpResp.StatusCode)
							}
						} else if !forceToolCallUnsupported && reqPayload.ToolChoice != nil &&
							(strings.Contains(lowerErr, "tool_choice") || strings.Contains(lowerErr, "function_calling") || strings.Contains(lowerErr, "required")) {
							forceToolCallUnsupported = true
							reqPayload.ToolChoice = nil
							mutated = true
							c.negMu.Lock()
							c.forceToolCallUnsupported = true
							c.negMu.Unlock()
							if c.logger != nil {
								c.logger.Warnf("Model %s rejected tool_choice=required (%d), retrying with default tool_choice", candidateModel, httpResp.StatusCode)
							}
						} else if reqPayload.ReasoningEffort == "minimal" && !minimalUnsupported {
							minimalUnsupported = true
							reqPayload.ReasoningEffort = "low"
							mutated = true
							c.negMu.Lock()
							c.minimalReasoningUnsupported = true
							c.negMu.Unlock()
							if c.logger != nil {
								c.logger.Warnf("Model %s rejected reasoning_effort=minimal (%d), retrying with low", candidateModel, httpResp.StatusCode)
							}
						} else if reqPayload.ReasoningEffort != "" && !reasoningStripped {
							reasoningStripped = true
							reqPayload.ReasoningEffort = ""
							mutated = true
							c.negMu.Lock()
							c.reasoningStripped = true
							c.negMu.Unlock()
							if c.logger != nil {
								c.logger.Warnf("Model %s rejected reasoning_effort (%d), retrying without it", candidateModel, httpResp.StatusCode)
							}
						} else if !tokenFieldSwapped && reqPayload.MaxTokens > 0 && strings.Contains(lowerErr, "max_completion_tokens") {
							tokenFieldSwapped = true
							reqPayload.MaxCompletionTokens = reqPayload.MaxTokens
							reqPayload.MaxTokens = 0
							mutated = true
							c.negMu.Lock()
							c.tokenFieldSwapped = true
							c.negMu.Unlock()
							if c.logger != nil {
								c.logger.Warnf("Model %s requires max_completion_tokens, switching from max_tokens", candidateModel)
							}
						} else if !tokenFieldSwapped && reqPayload.MaxCompletionTokens > 0 &&
							(strings.Contains(lowerErr, "max_completion_tokens") || strings.Contains(lowerErr, "unrecognized") || strings.Contains(lowerErr, "unknown") || strings.Contains(lowerErr, "extra_forbidden") || strings.Contains(lowerErr, "additional properties")) {
							tokenFieldSwapped = true
							reqPayload.MaxTokens = reqPayload.MaxCompletionTokens
							reqPayload.MaxCompletionTokens = 0
							mutated = true
							c.negMu.Lock()
							c.tokenFieldSwapped = true
							c.negMu.Unlock()
							if c.logger != nil {
								c.logger.Warnf("Model %s rejected max_completion_tokens, switching to max_tokens", candidateModel)
							}
						} else if !tokenCapStripped && (reqPayload.MaxTokens > 0 || reqPayload.MaxCompletionTokens > 0) &&
							(strings.Contains(lowerErr, "max_tokens") || strings.Contains(lowerErr, "max_completion_tokens") || strings.Contains(lowerErr, "max output") || strings.Contains(lowerErr, "at most") || strings.Contains(lowerErr, "must be <=") || strings.Contains(lowerErr, "exceeds")) {
							tokenCapStripped = true
							reqPayload.MaxTokens = 0
							reqPayload.MaxCompletionTokens = 0
							mutated = true
							c.negMu.Lock()
							c.tokenCapStripped = true
							c.negMu.Unlock()
							if c.logger != nil {
								c.logger.Warnf("Model %s rejected max_tokens value (%d), retrying without explicit token cap", candidateModel, c.maxTokens)
							}
						} else if !extraContentStripped && strings.Contains(lowerErr, "extra_content") {
							extraContentStripped = true
							for mi := range reqPayload.Messages {
								for ti := range reqPayload.Messages[mi].ToolCalls {
									reqPayload.Messages[mi].ToolCalls[ti].ExtraContent = nil
								}
							}
							mutated = true
							c.negMu.Lock()
							c.extraContentStripped = true
							c.negMu.Unlock()
						}

						if mutated {
							if reBytes, mErr := json.Marshal(reqPayload); mErr == nil {
								reqBodyBytes = reBytes
								continue
							}
						}
						// Non-recoverable 400/422: do not burn remaining keys on a schema error
						fatalModelErr = true
						break
					}

					if httpResp.StatusCode == 429 {
						isTrueDailyLimit := isDailyQuotaErrorBody(errMsg, bodyBytes)

						if isTrueDailyLimit {
							if activeKey != "" {
								pool.MarkDailyExhausted(c.poolScope, activeKey, candidateModel, time.Now())
							}
							quotaErr := fmt.Errorf("HTTP 429: Daily quota exhausted for %s (free-tier limit reached). Add more project API keys, enable billing, or switch AI provider/model in Admin → AI Providers", candidateModel)
							if primaryDailyQuotaErr == nil {
								primaryDailyQuotaErr = quotaErr
							}
							lastErr = quotaErr
							if c.logger != nil {
								c.logger.Warnf("Key %s exhausted daily quota on %s; rotating immediately to next healthy key (%d/%d in wave)", sel.Fingerprint, candidateModel, keyStep+1, len(keysThisWave))
							}
							// Instant 0ms failover to next key in pool!
							break
						}

						// Short RPM/TPM burst limit
						cooldown := extractRetryDelay(httpResp.Header.Get("Retry-After"), bodyBytes, wave)
						keyCooldown := cooldown
						if keyCooldown < c.keyCooldown && hasMultiKeyPool {
							// Keep throttled key out of rotation for at least the parsed retryDelay (min 15s)
							if keyCooldown < 15*time.Second {
								keyCooldown = 15 * time.Second
							}
						}
						if activeKey != "" {
							pool.MarkRateLimited(c.poolScope, activeKey, keyCooldown, time.Now())
						}

						if hasMultiKeyPool && keyStep < len(keysThisWave)-1 {
							if c.logger != nil {
								c.logger.Warnf("Key %s rate limited (429) on %s (cooldown %v); rotating immediately to next key", sel.Fingerprint, candidateModel, keyCooldown)
							}
							// Instant 0ms failover to next healthy key in pool!
							break
						}

						// Single key (or last key in wave): respect backoff before next wave
						if c.onRetry != nil {
							c.onRetry(wave+1, maxWaves, cooldown, lastErr)
						}
						sleepDuration := cooldown
						if sleepDuration > 10*time.Second {
							sleepDuration = 10 * time.Second
						}
						if wave < maxWaves-1 {
							if c.logger != nil {
								c.logger.Warnf("Model %s rate limited (429). Waiting %v before wave %d/%d", candidateModel, sleepDuration, wave+2, maxWaves)
							}
							select {
							case <-ctx.Done():
								return nil, ctx.Err()
							case <-time.After(sleepDuration):
							}
						}
						break
					}

					// Fatal auth or per-key billing/prepayment errors (401/402/403): quarantine THIS bad key and rotate immediately if more keys exist!
					if httpResp.StatusCode == 401 || httpResp.StatusCode == 402 || httpResp.StatusCode == 403 {
						if activeKey != "" {
							pool.MarkInvalid(c.poolScope, activeKey, keypool.DefaultInvalidDuration, time.Now())
						}
						if hasMultiKeyPool && keyStep < len(keysThisWave)-1 {
							if c.logger != nil {
								c.logger.Warnf("Key %s rejected/billing-depleted (HTTP %d) on %s; quarantined 15m and failing over to next key", sel.Fingerprint, httpResp.StatusCode, candidateModel)
							}
							break
						}
						if !hasMultiKeyPool {
							return nil, lastErr
						}
						break
					}

					// For 500-504 / 529 server overload: put key on brief cooldown and rotate immediately!
					if (httpResp.StatusCode >= 500 && httpResp.StatusCode <= 504) || httpResp.StatusCode == 529 {
						if activeKey != "" {
							pool.MarkRateLimited(c.poolScope, activeKey, 15*time.Second, time.Now())
						}
						if c.onRetry != nil {
							c.onRetry(wave+1, maxWaves, time.Second, lastErr)
						}
						if hasMultiKeyPool && keyStep < len(keysThisWave)-1 {
							if c.logger != nil {
								c.logger.Warnf("Key %s got HTTP %d on %s; rotating immediately to next key", sel.Fingerprint, httpResp.StatusCode, candidateModel)
							}
							break
						}
						if modelIdx < len(modelsToTry)-1 && wave >= maxWaves-1 {
							fatalModelErr = true
							break
						}
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-time.After(time.Duration(wave+1) * time.Second):
						}
						break
					}

					// Other fatal errors (404 invalid model, context length, etc.) -> move to next model
					fatalModelErr = true
					break
				}
			}

			if fatalModelErr || allKeysDailyExhausted {
				break
			}
		}

		if success {
			break
		}
		if allKeysDailyExhausted && modelIdx < len(modelsToTry)-1 && c.logger != nil {
			c.logger.Warnf("All keys exhausted daily quota on %s; failing over to sibling model %s", candidateModel, modelsToTry[modelIdx+1])
		}
	}

	duration := time.Since(startTime)

	if !success {
		// If the primary model hit a 24h daily quota limit and fallback sibling models returned 404/etc.,
		// return the original daily quota error so the user sees the real root cause.
		if primaryDailyQuotaErr != nil {
			lastErr = primaryDailyQuotaErr
		}
		if c.logger != nil {
			c.logger.WithFields(logrus.Fields{
				"model":    cachedModel,
				"duration": fmt.Sprintf("%.2fs", duration.Seconds()),
				"error":    lastErr.Error(),
			}).Debug("AI request failed")
		}
		return nil, lastErr
	}

	if len(finalResp.Choices) == 0 {
		return nil, fmt.Errorf("no response from OpenAI")
	}

	resp := finalResp

	c.negMu.Lock()
	activeLogModel := c.model
	c.negMu.Unlock()

	if c.logger != nil {
		c.logger.WithFields(logrus.Fields{
			"model":         activeLogModel,
			"duration":      fmt.Sprintf("%.2fs", duration.Seconds()),
			"prompt_tokens": resp.Usage.PromptTokens,
			"comp_tokens":   resp.Usage.CompletionTokens,
			"total_tokens":  resp.Usage.TotalTokens,
		}).Debug("AI response received")
	}

	choice := resp.Choices[0]
	var respContent string
	if choice.Message.Content != nil {
		respContent = *choice.Message.Content
	}
	result := &models.Response{
		Content:          respContent,
		StopReason:       choice.FinishReason,
		TokensUsed:       resp.Usage.TotalTokens,
		PromptTokens:     resp.Usage.PromptTokens,
		CompletionTokens: resp.Usage.CompletionTokens,
	}

	for idx, tc := range choice.Message.ToolCalls {
		args, err := parseToolCallArguments(tc.Function.Arguments)
		if err != nil {
			return nil, err
		}
		tcID := strings.TrimSpace(tc.ID)
		if tcID == "" {
			tcID = fmt.Sprintf("call_%d_%d", time.Now().UnixNano(), idx)
		}
		result.ToolCalls = append(result.ToolCalls, models.ToolCall{
			ID:           tcID,
			Name:         tc.Function.Name,
			Arguments:    args,
			ExtraContent: tc.ExtraContent,
		})
	}

	return result, nil
}

// BuildToolResultMessage creates a message for tool result
func BuildToolResultMessage(toolCallID, content string) models.Message {
	return models.Message{
		Role:       "tool",
		Content:    content,
		ToolCallID: toolCallID,
	}
}

// BuildAssistantMessageWithToolCalls creates assistant message with tool calls
func BuildAssistantMessageWithToolCalls(content string, toolCalls []models.ToolCall) models.Message {
	return models.Message{
		Role:      "assistant",
		Content:   content,
		ToolCalls: toolCalls,
	}
}

// isGeminiOrThinkingModel returns true for Gemini/Gemma/thinking models that spend
// heavy hidden reasoning tokens unless explicitly capped via reasoning_effort.
func isGeminiOrThinkingModel(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "gemini-2.5") ||
		strings.Contains(m, "gemini-3") ||
		strings.Contains(m, "gemini-4") ||
		strings.Contains(m, "gemma-4") ||
		strings.Contains(m, "thinking") ||
		strings.Contains(m, "hydrogen")
}

// supportsReasoningEffort returns true for models that accept the reasoning_effort field
func supportsReasoningEffort(model string) bool {
	m := strings.ToLower(model)
	if strings.Contains(m, "non-reasoning") {
		return false
	}
	return isGeminiOrThinkingModel(m) ||
		strings.HasPrefix(m, "o1") ||
		strings.HasPrefix(m, "o3") ||
		strings.HasPrefix(m, "o4") ||
		strings.HasPrefix(m, "gpt-5") ||
		strings.Contains(m, "deepseek-reasoner") ||
		strings.Contains(m, "grok-4") ||
		strings.Contains(m, "grok-3-mini") ||
		strings.Contains(m, "reasoning") ||
		strings.Contains(m, "reasoner")
}

// ConvertToolCallsToOpenAI converts our ToolCall to openai.ToolCall
func ConvertToolCallsToOpenAI(calls []models.ToolCall) []openai.ToolCall {
	result := make([]openai.ToolCall, len(calls))
	for i, tc := range calls {
		args, _ := json.Marshal(tc.Arguments)
		result[i] = openai.ToolCall{
			ID:   tc.ID,
			Type: openai.ToolTypeFunction,
			Function: openai.FunctionCall{
				Name:      tc.Name,
				Arguments: string(args),
			},
		}
	}
	return result
}

// isDailyQuotaErrorBody checks both the parsed message and raw JSON error details (including Gemini RPC QuotaFailure quotaId)
// to distinguish 24-hour daily quota exhaustion (RPD) from temporary per-minute (RPM/TPM) bursts.
func isDailyQuotaErrorBody(errMsg string, bodyBytes []byte) bool {
	combined := strings.ToLower(errMsg + " " + string(bodyBytes))
	if strings.Contains(combined, "per day") ||
		strings.Contains(combined, "per-day") ||
		strings.Contains(combined, "dayperproject") ||
		strings.Contains(combined, "perday") ||
		strings.Contains(combined, "daily limit") ||
		strings.Contains(combined, "limit: 20") {
		return true
	}
	if strings.Contains(combined, "per minute") ||
		strings.Contains(combined, "per-minute") ||
		strings.Contains(combined, "perminute") ||
		strings.Contains(combined, "minuteperproject") ||
		strings.Contains(combined, "tokens per min") ||
		strings.Contains(combined, "rpm") ||
		strings.Contains(combined, "tpm") {
		return false
	}
	return strings.Contains(combined, "generate_content_free_tier_requests")
}

// extractRetryDelay attempts to parse retry delay from headers or Gemini/OpenAI error body
func extractRetryDelay(headerVal string, bodyBytes []byte, attempt int) time.Duration {
	// 1. Check HTTP header (standard Retry-After)
	if headerVal != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(headerVal)); err == nil && secs > 0 {
			return time.Duration(secs+1) * time.Second
		}
	}

	bodyStr := string(bodyBytes)

	// 2. Check JSON details for Google RPC RetryInfo: "retryDelay": "23s"
	// Handles BOTH standard JSON objects AND Gemini's OpenAI-compat JSON array wrapper!
	type geminiErrShape struct {
		Error struct {
			Message string `json:"message"`
			Details []struct {
				Type       string `json:"@type"`
				RetryDelay string `json:"retryDelay"`
			} `json:"details"`
		} `json:"error"`
	}
	checkGeminiErr := func(ge geminiErrShape) (time.Duration, bool) {
		for _, d := range ge.Error.Details {
			if d.RetryDelay != "" {
				clean := strings.TrimSuffix(strings.TrimSpace(d.RetryDelay), "s")
				if secs, parseErr := strconv.ParseFloat(clean, 64); parseErr == nil && secs > 0 {
					return time.Duration((secs+1.5)*float64(time.Second)), true
				}
			}
		}
		if ge.Error.Message != "" {
			bodyStr = ge.Error.Message + " " + bodyStr
		}
		return 0, false
	}
	var geminiObj geminiErrShape
	if err := json.Unmarshal(bodyBytes, &geminiObj); err == nil {
		if dur, ok := checkGeminiErr(geminiObj); ok {
			return dur
		}
	} else {
		var geminiArr []geminiErrShape
		if err := json.Unmarshal(bodyBytes, &geminiArr); err == nil {
			for _, item := range geminiArr {
				if dur, ok := checkGeminiErr(item); ok {
					return dur
				}
			}
		}
	}

	// 3. Search for "retry after X" or "retry in X"
	lower := strings.ToLower(bodyStr)
	if idx := strings.Index(lower, "retry after "); idx != -1 {
		sub := lower[idx+len("retry after "):]
		var secs int
		if _, err := fmt.Sscanf(sub, "%d", &secs); err == nil && secs > 0 {
			return time.Duration(secs+2) * time.Second
		}
	}
	if idx := strings.Index(lower, "retry in "); idx != -1 {
		sub := lower[idx+len("retry in "):]
		var secs int
		if _, err := fmt.Sscanf(sub, "%d", &secs); err == nil && secs > 0 {
			return time.Duration(secs+2) * time.Second
		}
	}

	// 4. Default fast adaptive backoff capped at 10s to keep builds responsive
	backoffs := []int{2, 4, 8, 10}
	if attempt < len(backoffs) {
		return time.Duration(backoffs[attempt]) * time.Second
	}
	return 10 * time.Second
}

// pruneWriteFilesIfCreateFileExists drops multi-file writeFiles when createFile is available
// so malformed-function-call recovery writes one clean file at a time.
func pruneWriteFilesIfCreateFileExists(tools []chatTool) []chatTool {
	hasCreateFile := false
	for _, t := range tools {
		if t.Function.Name == "createFile" {
			hasCreateFile = true
			break
		}
	}
	if !hasCreateFile {
		return tools
	}
	filtered := make([]chatTool, 0, len(tools))
	for _, t := range tools {
		if t.Function.Name == "writeFiles" {
			continue
		}
		filtered = append(filtered, t)
	}
	return filtered
}
