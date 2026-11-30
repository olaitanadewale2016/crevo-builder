package models

import (
	"context"
	"errors"
	"net"
	"strings"
)

// ErrorCategory represents the category of an error for retry decisions
type ErrorCategory int

const (
	// ErrorCategoryRetryable indicates the error is transient and can be retried
	ErrorCategoryRetryable ErrorCategory = iota
	// ErrorCategoryFatal indicates the error is permanent and should not be retried
	ErrorCategoryFatal
	// ErrorCategoryCancelled indicates the operation was cancelled
	ErrorCategoryCancelled
)

// String returns a string representation of the error category
func (c ErrorCategory) String() string {
	switch c {
	case ErrorCategoryRetryable:
		return "retryable"
	case ErrorCategoryFatal:
		return "fatal"
	case ErrorCategoryCancelled:
		return "cancelled"
	default:
		return "unknown"
	}
}

// ClassifyError categorizes an error for retry decisions
// Retryable: 429 (rate limit), 500-504 (server errors), timeouts, connection errors
// Fatal: 401, 403, 400, context length exceeded
// Cancelled: user-initiated context.Canceled (but not timeout errors)
func ClassifyError(err error) ErrorCategory {
	if err == nil {
		return ErrorCategoryFatal
	}

	errStr := strings.ToLower(err.Error())

	// Check for timeout errors FIRST (before cancellation check)
	// Per-request HTTP / tool timeouts (DeadlineExceeded) are retryable, NOT user cancellations.
	if errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(errStr, "deadline exceeded") ||
		strings.Contains(errStr, "timeout") ||
		strings.Contains(errStr, "timed out") {
		return ErrorCategoryRetryable
	}

	// Check for explicit context cancellation (user clicked Stop / shutdown)
	if errors.Is(err, context.Canceled) {
		return ErrorCategoryCancelled
	}

	// Check for rate limiting (429)
	if strings.Contains(errStr, "429") ||
		strings.Contains(errStr, "rate limit") ||
		strings.Contains(errStr, "too many requests") {
		return ErrorCategoryRetryable
	}

	// Check for server / overloaded errors (500-504, 529)
	if strings.Contains(errStr, "500") ||
		strings.Contains(errStr, "501") ||
		strings.Contains(errStr, "502") ||
		strings.Contains(errStr, "503") ||
		strings.Contains(errStr, "504") ||
		strings.Contains(errStr, "529") ||
		strings.Contains(errStr, "overloaded") ||
		strings.Contains(errStr, "peak capacity") ||
		strings.Contains(errStr, "high demand") ||
		strings.Contains(errStr, "internal server error") ||
		strings.Contains(errStr, "bad gateway") ||
		strings.Contains(errStr, "service unavailable") ||
		strings.Contains(errStr, "temporarily unavailable") ||
		strings.Contains(errStr, "gateway timeout") {
		return ErrorCategoryRetryable
	}

	// Check for connection/network errors
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return ErrorCategoryRetryable
		}
		// Other network errors are typically retryable
		return ErrorCategoryRetryable
	}

	// Check for connection errors by string matching (excluding "timeout" - handled above)
	if strings.Contains(errStr, "connection reset") ||
		strings.Contains(errStr, "connection refused") ||
		strings.Contains(errStr, "eof") ||
		strings.Contains(errStr, "broken pipe") {
		return ErrorCategoryRetryable
	}

	// Check for fatal errors
	// 401 Unauthorized
	if strings.Contains(errStr, "401") ||
		strings.Contains(errStr, "unauthorized") {
		return ErrorCategoryFatal
	}

	// 403 Forbidden
	if strings.Contains(errStr, "403") ||
		strings.Contains(errStr, "forbidden") {
		return ErrorCategoryFatal
	}

	// 400 Bad Request
	if strings.Contains(errStr, "400") ||
		strings.Contains(errStr, "bad request") {
		return ErrorCategoryFatal
	}

	// Context length exceeded
	if strings.Contains(errStr, "context length") ||
		strings.Contains(errStr, "maximum context") ||
		strings.Contains(errStr, "token limit") ||
		strings.Contains(errStr, "too long") {
		return ErrorCategoryFatal
	}

	// Invalid API key
	if strings.Contains(errStr, "invalid api key") ||
		strings.Contains(errStr, "invalid_api_key") {
		return ErrorCategoryFatal
	}

	// Model not found
	if strings.Contains(errStr, "model not found") ||
		strings.Contains(errStr, "does not exist") {
		return ErrorCategoryFatal
	}

	// Default: treat unknown errors as fatal to avoid infinite retries
	return ErrorCategoryFatal
}

// IsRetryable returns true if the error can be retried
func IsRetryable(err error) bool {
	return ClassifyError(err) == ErrorCategoryRetryable
}

// IsFatal returns true if the error is permanent
func IsFatal(err error) bool {
	return ClassifyError(err) == ErrorCategoryFatal
}

// IsCancelled returns true if the operation was cancelled
func IsCancelled(err error) bool {
	return ClassifyError(err) == ErrorCategoryCancelled
}

// SanitizePublicError maps raw upstream AI / HTTP errors into calm, user-friendly
// messages without ever exposing provider names, upstream URLs, API keys, request IDs,
// raw JSON error bodies, or underlying AI model identifiers.
func SanitizePublicError(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return "Something interrupted your generation. Please wait a moment and try your prompt again."
	}

	// User's platform build credits exhausted (keep distinct from upstream provider billing)
	if strings.Contains(lower, "credit_limit") ||
		strings.Contains(lower, "credits ran out") ||
		strings.Contains(lower, "credits exhausted") ||
		strings.Contains(lower, "out of build credits") ||
		strings.Contains(lower, "out of credits") ||
		strings.Contains(lower, "insufficient build credits") ||
		strings.Contains(lower, "insufficient credits") ||
		strings.Contains(lower, "run out of build credits") {
		return "You've run out of build credits. Please upgrade your plan or buy more credits to continue."
	}

	// Overloaded / peak capacity / 529
	if strings.Contains(lower, "529") ||
		strings.Contains(lower, "overloaded") ||
		strings.Contains(lower, "peak capacity") ||
		strings.Contains(lower, "at capacity") ||
		strings.Contains(lower, "high demand") ||
		strings.Contains(lower, "too busy") {
		return "Our AI service is temporarily experiencing high demand. Your prompt is safe — please wait a moment and try again."
	}

	// Rate limit / 429
	if strings.Contains(lower, "429") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "rate_limit") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "resource_exhausted") ||
		strings.Contains(lower, "quota exhausted") ||
		strings.Contains(lower, "free tier") ||
		strings.Contains(lower, "free-tier") {
		return "Our AI service is momentarily busy right now. Please wait a few seconds and retry your prompt."
	}

	// Context / token limit
	if strings.Contains(lower, "context length") ||
		strings.Contains(lower, "maximum context") ||
		strings.Contains(lower, "token limit") ||
		strings.Contains(lower, "input too long") ||
		strings.Contains(lower, "prompt too long") ||
		strings.Contains(lower, "max tokens") ||
		strings.Contains(lower, "too many tokens") {
		return "This conversation has grown a bit too long to process at once. Try shortening your prompt or starting a fresh project chat."
	}

	// Safety / content filter
	if strings.Contains(lower, "content filter") ||
		strings.Contains(lower, "content_filter") ||
		strings.Contains(lower, "safety") ||
		strings.Contains(lower, "moderation") ||
		strings.Contains(lower, "flagged") {
		return "We couldn't process that request due to safety guidelines. Please rephrase your prompt and try again."
	}

	// Timeouts
	if strings.Contains(lower, "timeout") ||
		strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "deadline exceeded") {
		return "The request took longer than expected to complete. Please try sending your prompt again."
	}

	// Connection errors
	if strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "no such host") ||
		strings.Contains(lower, "enotfound") ||
		strings.Contains(lower, "unreachable") ||
		strings.Contains(lower, "tls") ||
		strings.Contains(lower, "certificate") ||
		strings.Contains(lower, "eof") {
		return "We briefly lost connection while generating your response. Please try your prompt again in a moment."
	}

	// AI returned without writing website files
	if strings.Contains(lower, "without writing website code") ||
		strings.Contains(lower, "did not generate any website code") ||
		strings.Contains(lower, "without customizing") ||
		strings.Contains(lower, "did not generate a customized") ||
		strings.Contains(lower, "starter template was not updated") {
		return "We couldn't generate the page changes on that attempt. Please try rephrasing or retrying your prompt."
	}

	// Upstream provider / HTTP / auth / billing / model errors
	if strings.Contains(lower, "500") ||
		strings.Contains(lower, "501") ||
		strings.Contains(lower, "502") ||
		strings.Contains(lower, "503") ||
		strings.Contains(lower, "504") ||
		strings.Contains(lower, "400") ||
		strings.Contains(lower, "401") ||
		strings.Contains(lower, "402") ||
		strings.Contains(lower, "403") ||
		strings.Contains(lower, "404") ||
		strings.Contains(lower, "422") ||
		strings.Contains(lower, "internal server error") ||
		strings.Contains(lower, "bad gateway") ||
		strings.Contains(lower, "service unavailable") ||
		strings.Contains(lower, "temporarily unavailable") ||
		strings.Contains(lower, "gateway timeout") ||
		strings.Contains(lower, "payment required") ||
		strings.Contains(lower, "prepayment") ||
		strings.Contains(lower, "credits are depleted") ||
		strings.Contains(lower, "insufficient_quota") ||
		strings.Contains(lower, "insufficient quota") ||
		strings.Contains(lower, "insufficient balance") ||
		strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "forbidden") ||
		strings.Contains(lower, "invalid api key") ||
		strings.Contains(lower, "invalid_api_key") ||
		strings.Contains(lower, "model not found") ||
		strings.Contains(lower, "bad request") ||
		strings.Contains(lower, "malformed function call") ||
		strings.Contains(lower, "malformed_function_call") ||
		strings.Contains(lower, "function_call_filter") ||
		strings.Contains(lower, "ai provider filtered") ||
		strings.Contains(lower, "anthropic") ||
		strings.Contains(lower, "openai") ||
		strings.Contains(lower, "openrouter") ||
		strings.Contains(lower, "abhibots") ||
		strings.Contains(lower, "deepseek") ||
		strings.Contains(lower, "zhipu") ||
		strings.Contains(lower, "generativelanguage") ||
		strings.Contains(lower, "request-id") ||
		strings.Contains(lower, "ai provider error") ||
		strings.Contains(lower, "freemodel") ||
		strings.Contains(lower, "http://") ||
		strings.Contains(lower, "https://") ||
		strings.Contains(lower, `"type":"error"`) {
		return "Our AI service is temporarily unavailable right now. Please wait a moment and retry your prompt."
	}

	return "Something interrupted your generation. Please wait a moment and try your prompt again."
}
