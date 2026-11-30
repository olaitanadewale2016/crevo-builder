package summarizer

import (
	"context"
	"fmt"
	"strings"
	"time"

	"crevo-builder/internal/client/keypool"
	"crevo-builder/internal/models"

	openai "github.com/sashabaranov/go-openai"
)

// Turn represents a single turn in the conversation
type Turn struct {
	Role    string
	Content string
}

// ConversationState contains the processed conversation
type ConversationState struct {
	Summary      string
	RecentTurns  []Turn
	FilesCreated []string
	FilesEdited  []string
	// Token usage from summarization API call (0 if no API call made)
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
}

// Summarizer handles conversation compression
type Summarizer struct {
	client              *openai.Client
	baseURL             string
	apiKeys             []string
	rotationStrategy    string
	keyCooldown         time.Duration
	model               string
	maxTokens           int // Token threshold for triggering summarization
	keepRecent          int // Number of recent turns to keep in full
	maxCompletionTokens int // Max tokens for summary output (configurable)
}

// NewSummarizer creates a new summarizer (backward compatible)
func NewSummarizer(apiKey string) *Summarizer {
	return NewSummarizerWithConfig(models.ProviderConfig{
		APIKey: apiKey,
		Model:  "gpt-4o-mini",
	})
}

func buildOpenAIClient(apiKey, baseURL string) *openai.Client {
	if cleanBase := strings.TrimRight(strings.TrimSpace(baseURL), "/"); cleanBase != "" {
		cleanBase = strings.TrimSuffix(cleanBase, "/chat/completions")
		openaiConfig := openai.DefaultConfig(apiKey)
		openaiConfig.BaseURL = cleanBase
		return openai.NewClientWithConfig(openaiConfig)
	}
	return openai.NewClient(apiKey)
}

// NewSummarizerWithConfig creates a summarizer with full configuration
func NewSummarizerWithConfig(cfg models.ProviderConfig) *Summarizer {
	keys := keypool.NormalizeKeys(cfg.APIKey, cfg.APIKeys)
	primaryKey := cfg.APIKey
	if primaryKey == "" && len(keys) > 0 {
		primaryKey = keys[0]
	}

	client := buildOpenAIClient(primaryKey, cfg.BaseURL)

	model := cfg.Model
	if model == "" {
		model = "gpt-4o-mini"
	}

	// Use configurable max tokens for summary output, default to 500
	maxCompletionTokens := cfg.MaxTokens
	if maxCompletionTokens == 0 {
		maxCompletionTokens = 500
	}

	cooldown := keypool.DefaultCooldown
	if cfg.KeyCooldownSeconds >= 5 {
		cooldown = time.Duration(cfg.KeyCooldownSeconds) * time.Second
	}

	return &Summarizer{
		client:              client,
		baseURL:             strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		apiKeys:             keys,
		rotationStrategy:    keypool.NormalizeStrategy(cfg.RotationStrategy),
		keyCooldown:         cooldown,
		model:               model,
		maxTokens:           8000, // Trigger at 8000 estimated tokens
		keepRecent:          6,    // Keep last 6 turns in full
		maxCompletionTokens: maxCompletionTokens,
	}
}

// IsContextOverflowError checks if an error is a context window overflow error
// from the LLM API. Used to trigger retry with fewer turns.
func IsContextOverflowError(err error) bool {
	if err == nil {
		return false
	}
	errStr := strings.ToLower(err.Error())
	return strings.Contains(errStr, "context length") ||
		strings.Contains(errStr, "maximum context") ||
		strings.Contains(errStr, "token limit") ||
		strings.Contains(errStr, "too long")
}

// Process analyzes conversation and returns compressed state if needed
func (s *Summarizer) Process(ctx context.Context, turns []Turn) (*ConversationState, error) {
	tokens := s.estimateTokens(turns)

	// If under threshold, return all turns as-is
	if tokens < s.maxTokens || len(turns) <= s.keepRecent {
		return &ConversationState{
			RecentTurns: turns,
		}, nil
	}

	// Split: old turns to summarize, recent to keep
	splitPoint := len(turns) - s.keepRecent
	oldTurns := turns[:splitPoint]
	recentTurns := turns[splitPoint:]

	// Guard against nil client (can happen if API key is missing)
	if s.client == nil {
		return &ConversationState{
			RecentTurns: recentTurns,
		}, nil
	}

	// Generate summary with retry on context overflow
	maxRetries := 3
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if len(oldTurns) == 0 {
			break
		}

		result, err := s.generateSummary(ctx, oldTurns)
		if err == nil {
			return &ConversationState{
				Summary:          result.Content,
				RecentTurns:      recentTurns,
				PromptTokens:     result.PromptTokens,
				CompletionTokens: result.CompletionTokens,
				TotalTokens:      result.TotalTokens,
			}, nil
		}

		// If not a context overflow error or last attempt, stop retrying
		if !IsContextOverflowError(err) || attempt == maxRetries {
			break
		}

		// Trim oldest 33% and retry
		trimCount := len(oldTurns) / 3
		if trimCount < 1 {
			trimCount = 1
		}
		oldTurns = oldTurns[trimCount:]
	}

	// Fallback: keep just recent turns
	return &ConversationState{
		RecentTurns: recentTurns,
	}, nil
}

// estimateTokens roughly estimates token count
// Uses word-based heuristic: ~1.3 tokens per word (more accurate than char-based)
func (s *Summarizer) estimateTokens(turns []Turn) int {
	total := 0
	for _, t := range turns {
		total += EstimateTokens(t.Content)
	}
	return total
}

// EstimateTokens estimates token count for a string using word-based heuristic
// Average is ~1.3 tokens per word for English text with code
func EstimateTokens(text string) int {
	if len(text) == 0 {
		return 0
	}
	// Count words by splitting on whitespace
	words := 0
	inWord := false
	for _, r := range text {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			if inWord {
				words++
				inWord = false
			}
		} else {
			inWord = true
		}
	}
	if inWord {
		words++
	}

	// ~1.3 tokens per word, minimum 1 token per word
	tokens := int(float64(words) * 1.3)
	if tokens < words {
		tokens = words
	}
	return tokens
}

// EstimateMessagesTokens estimates total tokens for a slice of messages
func EstimateMessagesTokens(messages []struct{ Role, Content string }) int {
	total := 0
	for _, m := range messages {
		// Add role overhead (~4 tokens per message for role and formatting)
		total += 4
		total += EstimateTokens(m.Content)
	}
	return total
}

// EstimateConversationTokens estimates total tokens for models.Message slice
func EstimateConversationTokens(messages []models.Message) int {
	total := 0
	for _, m := range messages {
		// Add role overhead (~4 tokens per message for role and formatting)
		total += 4
		total += EstimateTokens(m.Content)
		// Add overhead for tool calls (each tool call is ~20 tokens for metadata + content)
		total += len(m.ToolCalls) * 20
	}
	return total
}

// summaryResult holds the result of a summary generation including token usage
type summaryResult struct {
	Content          string
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
}

// generateSummary creates a concise summary of older conversation turns
func (s *Summarizer) generateSummary(ctx context.Context, turns []Turn) (*summaryResult, error) {
	// Add explicit timeout for summarization (30 seconds max)
	summarizeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Build conversation text
	var conversation strings.Builder
	for _, t := range turns {
		content := t.Content
		// Truncate very long messages
		if len(content) > 1000 {
			content = content[:1000] + "..."
		}
		fmt.Fprintf(&conversation, "%s: %s\n\n", t.Role, content)
	}

	prompt := fmt.Sprintf(`Compress this website builder conversation (max 300 words):

%s

Format your response EXACTLY as:
GOAL: [what user wanted in one sentence]
FILES: [comma-separated file paths that were created/edited]
DESIGN: [key visual decisions - colors, layout, features]
STATUS: [completed/in-progress/blocked]
NOTES: [any issues or pending items]

Be concise. Preserve all file names and specific design choices.`, conversation.String())

	req := openai.ChatCompletionRequest{
		Model: s.model,
		Messages: []openai.ChatCompletionMessage{
			{
				Role:    "system",
				Content: "You compress website builder conversations into structured summaries. Preserve all file paths and design specifics. Use the exact format requested.",
			},
			{
				Role:    "user",
				Content: prompt,
			},
		},
	}
	// Official OpenAI o-series / gpt-5 prefer MaxCompletionTokens; Gemini and other OpenAI-compat APIs prefer MaxTokens
	lowerModel := strings.ToLower(s.model)
	isOfficialOpenAI := s.baseURL == "" || strings.Contains(strings.ToLower(s.baseURL), "api.openai.com")
	if isOfficialOpenAI && (strings.HasPrefix(lowerModel, "o1") || strings.HasPrefix(lowerModel, "o3") || strings.HasPrefix(lowerModel, "o4") || strings.HasPrefix(lowerModel, "gpt-5")) {
		req.MaxCompletionTokens = s.maxCompletionTokens
	} else {
		summaryTokenBudget := s.maxCompletionTokens
		// Gemini 2.5/3+ includes internal reasoning tokens inside max_tokens; ensure enough room for the full summary
		if (strings.Contains(lowerModel, "gemini-2.5") || strings.Contains(lowerModel, "gemini-3") || strings.Contains(lowerModel, "gemini-4")) && summaryTokenBudget < 1500 {
			summaryTokenBudget = 1500
		}
		req.MaxTokens = summaryTokenBudget
	}

	// Rotate through API key pool on 429 / 401 / 5xx so summarization never fails on a single rate-limited key
	pool := keypool.Global()
	scope := strings.ToLower(s.baseURL)
	if scope == "" {
		scope = "https://api.openai.com/v1"
	}
	var resp openai.ChatCompletionResponse
	var err error

	if len(s.apiKeys) > 1 {
		selections := pool.SelectOrdered(scope, s.model, s.rotationStrategy, s.apiKeys, time.Now())
		for _, sel := range selections {
			pool.Acquire(scope, sel.Key, time.Now())
			cli := buildOpenAIClient(sel.Key, s.baseURL)
			resp, err = cli.CreateChatCompletion(summarizeCtx, req)
			pool.Release(scope, sel.Key)
			if err == nil {
				pool.MarkSuccess(scope, sel.Key)
				break
			}
			lowerErr := strings.ToLower(err.Error())
			if strings.Contains(lowerErr, "per day") || strings.Contains(lowerErr, "dayperproject") || strings.Contains(lowerErr, "daily limit") || strings.Contains(lowerErr, "limit: 20") {
				pool.MarkDailyExhausted(scope, sel.Key, s.model, time.Now())
				continue
			}
			if strings.Contains(lowerErr, "429") || strings.Contains(lowerErr, "rate") || strings.Contains(lowerErr, "quota") {
				pool.MarkRateLimited(scope, sel.Key, s.keyCooldown, time.Now())
				continue
			}
			if strings.Contains(lowerErr, "401") || strings.Contains(lowerErr, "402") || strings.Contains(lowerErr, "403") || strings.Contains(lowerErr, "api_key_invalid") || strings.Contains(lowerErr, "payment required") || strings.Contains(lowerErr, "prepayment") || strings.Contains(lowerErr, "credits are depleted") {
				pool.MarkInvalid(scope, sel.Key, keypool.DefaultInvalidDuration, time.Now())
				continue
			}
			if strings.Contains(lowerErr, "500") || strings.Contains(lowerErr, "502") || strings.Contains(lowerErr, "503") || strings.Contains(lowerErr, "504") {
				pool.MarkRateLimited(scope, sel.Key, 15*time.Second, time.Now())
				continue
			}
			break
		}
	} else {
		resp, err = s.client.CreateChatCompletion(summarizeCtx, req)
	}

	if err != nil {
		if summarizeCtx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("summarization timed out after 30s")
		}
		return nil, fmt.Errorf("summarization error: %w", err)
	}

	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("no summary response")
	}

	// Capture token usage from response (was previously discarded)
	return &summaryResult{
		Content:          resp.Choices[0].Message.Content,
		PromptTokens:     resp.Usage.PromptTokens,
		CompletionTokens: resp.Usage.CompletionTokens,
		TotalTokens:      resp.Usage.TotalTokens,
	}, nil
}

// ShouldSummarize checks if conversation needs summarization
func (s *Summarizer) ShouldSummarize(turns []Turn) bool {
	return s.estimateTokens(turns) >= s.maxTokens && len(turns) > s.keepRecent
}

// GetKeepRecent returns the number of recent turns to keep in full
func (s *Summarizer) GetKeepRecent() int {
	return s.keepRecent
}

// BuildMessages creates the message array with summary included
func BuildMessagesWithSummary(systemPrompt string, state *ConversationState) []struct{ Role, Content string } {
	messages := []struct{ Role, Content string }{
		{Role: "system", Content: systemPrompt},
	}

	// Add summary if exists
	if state.Summary != "" {
		messages = append(messages, struct{ Role, Content string }{
			Role:    "system",
			Content: "CONVERSATION HISTORY:\n" + state.Summary,
		})
	}

	// Add recent turns
	for _, turn := range state.RecentTurns {
		messages = append(messages, struct{ Role, Content string }{
			Role:    turn.Role,
			Content: turn.Content,
		})
	}

	return messages
}
