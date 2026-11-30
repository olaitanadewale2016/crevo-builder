package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/shared/constant"

	"crevo-builder/internal/client/keypool"
	"crevo-builder/internal/models"

	"github.com/sirupsen/logrus"
)

// RetryConfig configures retry behavior with exponential backoff
type RetryConfig struct {
	// MaxRetries is the maximum number of retry attempts (0 = no retries)
	MaxRetries int
	// InitialDelay is the delay before the first retry
	InitialDelay time.Duration
	// BackoffFactor is the multiplier for each subsequent retry delay
	BackoffFactor float64
	// Jitter is the random variance factor (0.1 = ±10%)
	Jitter float64
}

// RetryCallback is called when a retry is about to happen
type RetryCallback func(attempt, maxRetries int, delay time.Duration, reason string)

// Model constants for Anthropic API (matching SDK v1.19.0+)
const (
	ModelClaudeOpus45   = "claude-opus-4-5-20251101"
	ModelClaudeSonnet45 = "claude-sonnet-4-5"
	ModelClaudeHaiku45  = "claude-haiku-4-5"
)

// Model mappings from Laravel names to SDK model names
var modelMappings = map[string]string{
	"claude-opus-4-5":   ModelClaudeOpus45,
	"claude-sonnet-4-5": ModelClaudeSonnet45,
	"claude-haiku-4-5":  ModelClaudeHaiku45,
}

// Client implements AIProvider using Anthropic API
type Client struct {
	client           *anthropic.Client
	baseURL          string
	apiKeys          []string
	rotationStrategy string
	keyCooldown      time.Duration
	poolScope        string
	model            string
	maxTokens        int
	logger           *logrus.Logger
	retryConfig      RetryConfig
	onRetry          RetryCallback
	enableCaching    bool
	providerName     string
}

// Ensure Client implements AIProvider
var _ models.AIProvider = (*Client)(nil)

// normalizeAnthropicBaseURL strips trailing slashes and /v1/messages or /v1 suffixes
// because anthropic-sdk-go automatically appends /v1/messages to the configured BaseURL.
func normalizeAnthropicBaseURL(raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	lower := strings.ToLower(u)
	switch {
	case strings.HasSuffix(lower, "/v1/messages"):
		u = u[:len(u)-len("/v1/messages")]
	case strings.HasSuffix(lower, "/messages"):
		u = u[:len(u)-len("/messages")]
	case strings.HasSuffix(lower, "/v1"):
		u = u[:len(u)-len("/v1")]
	}
	return strings.TrimRight(u, "/")
}

func buildAnthropicSDKClient(apiKey, normalizedBaseURL string) *anthropic.Client {
	opts := []option.RequestOption{}
	if apiKey != "" {
		opts = append(opts, option.WithAPIKey(apiKey))
	}
	if normalizedBaseURL != "" {
		opts = append(opts, option.WithBaseURL(normalizedBaseURL))
	}
	opts = append(opts, option.WithRequestTimeout(300*time.Second))
	c := anthropic.NewClient(opts...)
	return &c
}

// NewClientWithRetry creates a client with custom retry configuration
func NewClientWithRetry(cfg models.ProviderConfig, logger *logrus.Logger, retryConfig RetryConfig, onRetry RetryCallback) *Client {
	allKeys := keypool.NormalizeKeys(cfg.APIKey, cfg.APIKeys)
	primaryKey := cfg.APIKey
	if primaryKey == "" && len(allKeys) > 0 {
		primaryKey = allKeys[0]
	}

	normalizedBaseURL := normalizeAnthropicBaseURL(cfg.BaseURL)
	anthropicClient := buildAnthropicSDKClient(primaryKey, normalizedBaseURL)

	// Resolve model name
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = ModelClaudeSonnet45 // Default to sonnet 4.5
	}
	// Only remap short Anthropic aliases when talking directly to official api.anthropic.com;
	// preserve exact model IDs for custom base URLs and third-party proxies.
	isOfficialAnthropic := normalizedBaseURL == "" || strings.Contains(strings.ToLower(normalizedBaseURL), "api.anthropic.com")
	if isOfficialAnthropic {
		if mappedModel, ok := modelMappings[model]; ok {
			model = mappedModel
		}
	}

	maxTokens := cfg.MaxTokens
	if maxTokens == 0 {
		maxTokens = 16384
	}

	// Determine provider name for logging
	providerName := cfg.ProviderType
	if providerName == "" {
		providerName = "anthropic"
	}

	cooldown := keypool.DefaultCooldown
	if cfg.KeyCooldownSeconds >= 5 {
		cooldown = time.Duration(cfg.KeyCooldownSeconds) * time.Second
	}
	scope := strings.ToLower(normalizedBaseURL)
	if scope == "" {
		scope = "https://api.anthropic.com"
	}

	return &Client{
		client:           anthropicClient,
		baseURL:          normalizedBaseURL,
		apiKeys:          allKeys,
		rotationStrategy: keypool.NormalizeStrategy(cfg.RotationStrategy),
		keyCooldown:      cooldown,
		poolScope:        scope,
		model:            model,
		maxTokens:        maxTokens,
		logger:           logger,
		retryConfig:      retryConfig,
		onRetry:          onRetry,
		enableCaching:    cfg.EnablePromptCaching,
		providerName:     providerName,
	}
}

// convertMessages converts our Message format to Anthropic format,
// merging consecutive tool results (and adjacent user messages) into a single
func normalizeAnthropicImageMediaType(mimeType string) string {
	clean := strings.TrimSpace(strings.ToLower(strings.Split(mimeType, ";")[0]))
	switch clean {
	case "image/jpg", "image/jpeg":
		return "image/jpeg"
	case "image/png", "image/gif", "image/webp":
		return clean
	default:
		return ""
	}
}

func hasUserImages(messages []models.Message) bool {
	for _, m := range messages {
		if m.Role == "user" && len(m.Images) > 0 {
			return true
		}
	}
	return false
}

func isVisionUnsupportedAnthropicErr(errStr string) bool {
	lower := strings.ToLower(errStr)
	return strings.Contains(lower, "does not support image") ||
		strings.Contains(lower, "images are not supported") ||
		strings.Contains(lower, "vision") ||
		strings.Contains(lower, "multimodal") ||
		(strings.Contains(lower, "image") && (strings.Contains(lower, "unsupported") || strings.Contains(lower, "not supported") || strings.Contains(lower, "invalid block")))
}

// user message so Anthropic's alternating user/assistant turn constraint is always honored.
func (c *Client) convertMessages(messages []models.Message) []anthropic.MessageParam {
	return c.convertMessagesWithVision(messages, true)
}

func (c *Client) convertMessagesWithVision(messages []models.Message, includeImages bool) []anthropic.MessageParam {
	var contentMsgs []anthropic.MessageParam

	appendToUserMsg := func(block anthropic.ContentBlockParamUnion) {
		if n := len(contentMsgs); n > 0 && contentMsgs[n-1].Role == anthropic.MessageParamRoleUser {
			contentMsgs[n-1].Content = append(contentMsgs[n-1].Content, block)
			return
		}
		contentMsgs = append(contentMsgs, anthropic.MessageParam{
			Role:    anthropic.MessageParamRoleUser,
			Content: []anthropic.ContentBlockParamUnion{block},
		})
	}

	for _, msg := range messages {
		switch msg.Role {
		case "system":
			// System messages are extracted separately
			continue
		case "user":
			attachedImgCount := 0
			if includeImages {
				for _, img := range msg.Images {
					if img.DataBase64 == "" {
						continue
					}
					mediaType := normalizeAnthropicImageMediaType(img.MimeType)
					if mediaType == "" {
						continue
					}
					appendToUserMsg(anthropic.NewImageBlockBase64(mediaType, img.DataBase64))
					attachedImgCount++
				}
			}
			if msg.Content != "" || attachedImgCount == 0 {
				appendToUserMsg(anthropic.NewTextBlock(msg.Content))
			}
		case "assistant":
			// Check if there are tool calls
			if len(msg.ToolCalls) > 0 {
				blocks := []anthropic.ContentBlockParamUnion{}
				if msg.Content != "" {
					blocks = append(blocks, anthropic.ContentBlockParamUnion{
						OfText: &anthropic.TextBlockParam{Text: msg.Content},
					})
				}
				for _, tc := range msg.ToolCalls {
					blocks = append(blocks, anthropic.ContentBlockParamUnion{
						OfToolUse: &anthropic.ToolUseBlockParam{
							ID:    tc.ID,
							Name:  tc.Name,
							Input: tc.Arguments,
						},
					})
				}
				contentMsgs = append(contentMsgs, anthropic.MessageParam{
					Role:    anthropic.MessageParamRoleAssistant,
					Content: blocks,
				})
			} else if msg.Content != "" {
				contentMsgs = append(contentMsgs, anthropic.NewAssistantMessage(anthropic.NewTextBlock(msg.Content)))
			}
		case "tool":
			// Merge consecutive tool result messages into a single user message with multiple tool_result blocks
			appendToUserMsg(anthropic.ContentBlockParamUnion{
				OfToolResult: &anthropic.ToolResultBlockParam{
					ToolUseID: msg.ToolCallID,
					Content: []anthropic.ToolResultBlockParamContentUnion{
						{
							OfText: &anthropic.TextBlockParam{Text: msg.Content},
						},
					},
				},
			})
		}
	}

	return contentMsgs
}

// extractSystemMessages extracts system messages from the message list
// and attaches ephemeral prompt caching to the last system block when enabled.
func (c *Client) extractSystemMessages(messages []models.Message) []anthropic.TextBlockParam {
	var systemContents []anthropic.TextBlockParam
	for _, msg := range messages {
		if msg.Role == "system" {
			systemContents = append(systemContents, anthropic.TextBlockParam{Text: msg.Content})
		}
	}
	if c.enableCaching && len(systemContents) > 0 {
		systemContents[len(systemContents)-1].CacheControl = anthropic.NewCacheControlEphemeralParam()
	}
	return systemContents
}

// convertTools converts our ToolDefinition to Anthropic format
// and attaches ephemeral prompt caching to the last tool definition when enabled.
func (c *Client) convertTools(tools []models.ToolDefinition) []anthropic.ToolUnionParam {
	anthropicTools := make([]anthropic.ToolUnionParam, len(tools))
	for i, tool := range tools {
		// Extract properties and required from tool.Parameters
		properties, _ := tool.Parameters["properties"].(map[string]interface{})
		required, _ := tool.Parameters["required"].([]string)
		typeVal, _ := tool.Parameters["type"].(string)

		anthropicTools[i] = anthropic.ToolUnionParam{
			OfTool: &anthropic.ToolParam{
				Name:        tool.Name,
				Description: anthropic.String(tool.Description),
				InputSchema: anthropic.ToolInputSchemaParam{
					Properties: properties,
					Required:   required,
					Type:       constant.Object(typeVal),
				},
			},
		}
	}
	if c.enableCaching && len(anthropicTools) > 0 && anthropicTools[len(anthropicTools)-1].OfTool != nil {
		anthropicTools[len(anthropicTools)-1].OfTool.CacheControl = anthropic.NewCacheControlEphemeralParam()
	}
	return anthropicTools
}

// Chat sends messages and returns response with potential tool calls
func (c *Client) Chat(ctx context.Context, messages []models.Message, tools []models.ToolDefinition) (*models.Response, error) {
	// Extract system messages
	systemBlocks := c.extractSystemMessages(messages)

	// Convert messages to Anthropic format
	anthropicMessages := c.convertMessages(messages)

	// Convert tools to Anthropic format
	var anthropicTools []anthropic.ToolUnionParam
	if len(tools) > 0 {
		anthropicTools = c.convertTools(tools)
	}

	// Build request params
	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(c.model),
		MaxTokens: int64(c.maxTokens),
		Messages:  anthropicMessages,
	}

	if len(systemBlocks) > 0 {
		params.System = systemBlocks
	}

	if len(anthropicTools) > 0 {
		params.Tools = anthropicTools
	}

	// Log before request
	if c.logger != nil {
		c.logger.WithFields(logrus.Fields{
			"model":      c.model,
			"messages":   len(messages),
			"max_tokens": c.maxTokens,
			"tools":      len(tools),
		}).Debug("Sending " + c.providerName + " chat request")
	}

	startTime := time.Now()

	// Convert anthropic.RetryConfig to models.RetryConfig for retry logic
	modelsRetryConfig := models.RetryConfig{
		MaxRetries:    c.retryConfig.MaxRetries,
		InitialDelay:  c.retryConfig.InitialDelay,
		BackoffFactor: c.retryConfig.BackoffFactor,
		Jitter:        c.retryConfig.Jitter,
	}

	// Convert anthropic.RetryCallback to models.RetryCallback
	var modelsRetryCallback models.RetryCallback
	if c.onRetry != nil {
		modelsRetryCallback = func(attempt, maxRetries int, delay time.Duration, err error) {
			c.onRetry(attempt, maxRetries, delay, err.Error())
		}
	}

	// Execute with multi-key rotation if multiple keys are configured, else single-key retry
	callMessages := func(reqParams anthropic.MessageNewParams) (*anthropic.Message, error) {
		if len(c.apiKeys) <= 1 {
			return models.RetryWithCallback(ctx, modelsRetryConfig, func() (*anthropic.Message, error) {
				return c.client.Messages.New(ctx, reqParams)
			}, modelsRetryCallback, c.logger)
		}
		pool := keypool.Global()
		selections := pool.SelectOrdered(c.poolScope, c.model, c.rotationStrategy, c.apiKeys, time.Now())
		var lastResp *anthropic.Message
		var lastErr error
		for _, sel := range selections {
			pool.Acquire(c.poolScope, sel.Key, time.Now())
			cli := buildAnthropicSDKClient(sel.Key, c.baseURL)
			lastResp, lastErr = cli.Messages.New(ctx, reqParams)
			pool.Release(c.poolScope, sel.Key)
			if lastErr == nil {
				pool.MarkSuccess(c.poolScope, sel.Key)
				return lastResp, nil
			}
			lowerErr := strings.ToLower(lastErr.Error())
			if strings.Contains(lowerErr, "429") || strings.Contains(lowerErr, "rate_limit") || strings.Contains(lowerErr, "overloaded") || strings.Contains(lowerErr, "529") {
				pool.MarkRateLimited(c.poolScope, sel.Key, c.keyCooldown, time.Now())
				continue
			}
			if strings.Contains(lowerErr, "401") || strings.Contains(lowerErr, "402") || strings.Contains(lowerErr, "403") || strings.Contains(lowerErr, "authentication_error") || strings.Contains(lowerErr, "payment required") || strings.Contains(lowerErr, "prepayment") || strings.Contains(lowerErr, "credits are depleted") {
				pool.MarkInvalid(c.poolScope, sel.Key, keypool.DefaultInvalidDuration, time.Now())
				continue
			}
			if strings.Contains(lowerErr, "500") || strings.Contains(lowerErr, "502") || strings.Contains(lowerErr, "503") || strings.Contains(lowerErr, "504") {
				pool.MarkRateLimited(c.poolScope, sel.Key, 15*time.Second, time.Now())
				continue
			}
			break
		}
		return lastResp, lastErr
	}

	resp, err := callMessages(params)

	if err != nil && hasUserImages(messages) && isVisionUnsupportedAnthropicErr(err.Error()) {
		if c.logger != nil {
			c.logger.WithError(err).Warnf("%s model %s rejected vision image blocks, retrying text-only", c.providerName, c.model)
		}
		params.Messages = c.convertMessagesWithVision(messages, false)
		resp, err = callMessages(params)
	}

	duration := time.Since(startTime)

	if err != nil {
		if c.logger != nil {
			c.logger.WithFields(logrus.Fields{
				"model":    c.model,
				"duration": fmt.Sprintf("%.2fs", duration.Seconds()),
				"error":    err.Error(),
			}).Debug(c.providerName + " request failed")
		}
		return nil, fmt.Errorf("%s error: %w", c.providerName, err)
	}

	// Log after response
	if c.logger != nil {
		c.logger.WithFields(logrus.Fields{
			"model":         c.model,
			"duration":      fmt.Sprintf("%.2fs", duration.Seconds()),
			"prompt_tokens": resp.Usage.InputTokens,
			"comp_tokens":   resp.Usage.OutputTokens,
			"total_tokens":  resp.Usage.InputTokens + resp.Usage.OutputTokens,
		}).Debug(c.providerName + " response received")
	}

	// Build response
	result := &models.Response{
		StopReason:       string(resp.StopReason),
		TokensUsed:       int(resp.Usage.InputTokens + resp.Usage.OutputTokens),
		PromptTokens:     int(resp.Usage.InputTokens),
		CompletionTokens: int(resp.Usage.OutputTokens),
	}

	// Parse content blocks
	for _, blockUnion := range resp.Content {
		switch block := blockUnion.AsAny().(type) {
		case anthropic.TextBlock:
			if result.Content == "" {
				result.Content = block.Text
			} else {
				result.Content += "\n\n" + block.Text
			}
		case anthropic.ToolUseBlock:
			args := make(map[string]interface{})
			if err := json.Unmarshal(block.Input, &args); err != nil {
				return nil, fmt.Errorf("failed to parse tool arguments: %w", err)
			}
			result.ToolCalls = append(result.ToolCalls, models.ToolCall{
				ID:        string(block.ID),
				Name:      block.Name,
				Arguments: args,
			})
		}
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
