package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	maxRetryAttempts = 3
	maxErrorBodyLen  = 4096
)

// APIError represents a non-2xx HTTP response returned by an upstream LLM API.
type APIError struct {
	Provider   string
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	msg := extractAPIErrorMessage(e.Body)
	runes := []rune(msg)
	if len(runes) > 360 {
		msg = string(runes[:360]) + "..."
	}
	if msg == "" {
		return fmt.Sprintf("%s API error (HTTP %d)", e.Provider, e.StatusCode)
	}
	return fmt.Sprintf("%s API error (HTTP %d): %s", e.Provider, e.StatusCode, msg)
}

// extractAPIErrorMessage parses common provider JSON error envelopes into a concise message.
func extractAPIErrorMessage(body string) string {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "[") {
		var arr []json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &arr); err == nil && len(arr) > 0 {
			if msg := extractAPIErrorMessage(string(arr[0])); msg != "" {
				return msg
			}
		}
		return trimmed
	}
	if !strings.HasPrefix(trimmed, "{") {
		return trimmed
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return trimmed
	}
	if errField, ok := env["error"]; ok {
		switch v := errField.(type) {
		case string:
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		case map[string]any:
			var kind string
			if typ, _ := v["type"].(string); strings.TrimSpace(typ) != "" {
				kind = strings.TrimSpace(typ)
			} else if status, _ := v["status"].(string); strings.TrimSpace(status) != "" {
				kind = strings.TrimSpace(status)
			}
			if m, _ := v["message"].(string); strings.TrimSpace(m) != "" {
				if kind != "" {
					return kind + ": " + strings.TrimSpace(m)
				}
				return strings.TrimSpace(m)
			}
			if kind != "" {
				return kind
			}
		}
	}
	if m, _ := env["message"].(string); strings.TrimSpace(m) != "" {
		return strings.TrimSpace(m)
	}
	return trimmed
}

// BuildHeaders merges default and override HTTP headers using canonical header names
// so overrides deterministically win regardless of casing.
func BuildHeaders(defaults, overrides map[string]string) map[string]string {
	out := make(map[string]string, len(defaults)+len(overrides))
	for k, v := range defaults {
		out[http.CanonicalHeaderKey(k)] = v
	}
	for k, v := range overrides {
		out[http.CanonicalHeaderKey(k)] = v
	}
	return out
}

// DrainAndClose drains a bounded tail from r before closing so Go's HTTP transport
// can reuse persistent keep-alive connections after non-streaming JSON decodes.
func DrainAndClose(r io.ReadCloser) {
	if r == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(r, 64*1024))
	_ = r.Close()
}

// Retryable reports whether the error status code warrants an automatic retry.
func (e *APIError) Retryable() bool {
	switch e.StatusCode {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		529: // Anthropic overloaded
		return true
	default:
		return false
	}
}

// MergeExtraBody shallow-merges extra JSON fields onto base without mutating inputs.
func MergeExtraBody(base, extra map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(extra))
	maps.Copy(out, base)
	maps.Copy(out, extra)
	return out
}

// NewHTTPClient builds an HTTP client with sensible defaults for streaming APIs.
// Per-request timeout is managed via context so long SSE streams aren't prematurely aborted.
func NewHTTPClient() *http.Client {
	return &http.Client{
		Transport: http.DefaultTransport,
	}
}

// DoJSONRequest posts a JSON payload with retries before the response stream starts.
func DoJSONRequest(ctx context.Context, client *http.Client, provider, method, url string, headers map[string]string, body []byte) (*http.Response, error) {
	if client == nil {
		client = NewHTTPClient()
	}

	var lastErr error
	for attempt := 0; attempt < maxRetryAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("%s build request: %w", provider, err)
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = fmt.Errorf("%s request failed: %w", provider, err)
			if attempt+1 < maxRetryAttempts {
				if waitErr := sleepWithContext(ctx, backoffDelay(attempt, 0)); waitErr != nil {
					return nil, waitErr
				}
			}
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}

		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyLen))
		DrainAndClose(resp.Body)

		apiErr := &APIError{
			Provider:   provider,
			StatusCode: resp.StatusCode,
			Body:       string(rawErr),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
		lastErr = apiErr

		if !apiErr.Retryable() || attempt+1 >= maxRetryAttempts {
			return nil, apiErr
		}
		if waitErr := sleepWithContext(ctx, backoffDelay(attempt, apiErr.RetryAfter)); waitErr != nil {
			return nil, waitErr
		}
	}

	if lastErr == nil {
		lastErr = errors.New("request failed")
	}
	return nil, lastErr
}

func backoffDelay(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		if retryAfter > 30*time.Second {
			return 30 * time.Second
		}
		return retryAfter
	}
	base := time.Duration(1<<attempt) * 500 * time.Millisecond
	jitter := time.Duration(rand.IntN(250)) * time.Millisecond
	return base + jitter
}

func parseRetryAfter(header string) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	if secs, err := strconv.Atoi(header); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(header); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
