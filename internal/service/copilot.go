package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tonghaoch/copilot-proxy-go/internal/api"
	"github.com/tonghaoch/copilot-proxy-go/internal/auth"
	"github.com/tonghaoch/copilot-proxy-go/internal/state"
)

// HTTPDoer is the small portion of http.Client needed by the Copilot client.
// Keeping this boundary narrow makes upstream behavior testable without a
// process-wide HTTP client replacement.
type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// Client owns the dependencies required to call Copilot APIs.
type Client struct {
	httpClient   func() HTTPDoer
	refreshToken func() error
	buildHeaders func() http.Header
	buildURL     func(string) string
	retry        RetryPolicy
}

type RetryPolicy struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
	// MaxRetryAfter bounds how long a Retry-After is worth waiting out.
	MaxRetryAfter time.Duration
	Wait          func(context.Context, time.Duration) error
}

type ClientOptions struct {
	HTTPClient   HTTPDoer
	RefreshToken func() error
	BuildHeaders func() http.Header
	BuildURL     func(string) string
	Retry        RetryPolicy
}

// NewClient creates an independently testable Copilot client.
func NewClient(httpClient HTTPDoer, refreshToken func() error) *Client {
	return NewClientWithOptions(ClientOptions{HTTPClient: httpClient, RefreshToken: refreshToken})
}

func NewClientWithOptions(opts ClientOptions) *Client {
	if opts.BuildHeaders == nil {
		opts.BuildHeaders = api.BuildCopilotHeadersFromState
	}
	if opts.BuildURL == nil {
		opts.BuildURL = api.CopilotURL
	}
	opts.Retry = normalizeRetryPolicy(opts.Retry)
	return &Client{
		httpClient: func() HTTPDoer { return opts.HTTPClient }, refreshToken: opts.RefreshToken,
		buildHeaders: opts.BuildHeaders, buildURL: opts.BuildURL, retry: opts.Retry,
	}
}

var defaultClient = &Client{
	httpClient:   func() HTTPDoer { return api.HTTPClient() },
	refreshToken: auth.RefreshCopilotTokenNow,
	buildHeaders: api.BuildCopilotHeadersFromState,
	buildURL:     api.CopilotURL,
	retry:        normalizeRetryPolicy(RetryPolicy{}),
}

// DefaultClient returns the process-wide Copilot client used by the CLI.
func DefaultClient() *Client { return defaultClient }

// isTokenExpired checks if the response indicates an expired/invalid token.
func isTokenExpired(statusCode int) bool {
	return statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden
}

// FetchModels retrieves available models from the Copilot API.
func FetchModels(ctx context.Context) ([]state.Model, error) {
	return defaultClient.FetchModels(ctx)
}

// FetchModels retrieves available models using this client's dependencies.
func (c *Client) FetchModels(ctx context.Context) ([]state.Model, error) {
	resp, err := c.doCopilotRequest(ctx, http.MethodGet, "/models", nil, nil)
	if err != nil {
		return nil, fmt.Errorf("fetching models: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, api.NewHTTPError(resp)
	}

	var result state.ModelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decoding models response: %w", err)
	}
	return result.Data, nil
}

// ProxyChatCompletion forwards a chat completion request to the Copilot API.
// Used by the /chat/completions passthrough endpoint.
func ProxyChatCompletion(ctx context.Context, body []byte, isAgent bool) (*http.Response, error) {
	return ProxyChatCompletionEx(ctx, body, isAgent, false)
}

// ProxyChatCompletionEx forwards a chat completion request with vision support.
// Used by the Messages handler when routing through Chat Completions backend.
func ProxyChatCompletionEx(ctx context.Context, body []byte, isAgent, vision bool) (*http.Response, error) {
	return defaultClient.ProxyChatCompletionEx(ctx, body, isAgent, vision)
}

func (c *Client) ProxyChatCompletionEx(ctx context.Context, body []byte, isAgent, vision bool) (*http.Response, error) {
	return c.doCopilotRequest(ctx, http.MethodPost, "/chat/completions", body, requestHeaders(ctx, isAgent, vision, ""))
}

// ProxyMessages forwards a request to the Copilot native Messages API.
func ProxyMessages(ctx context.Context, body []byte, betaHeader string, vision, isAgent bool) (*http.Response, error) {
	return defaultClient.ProxyMessages(ctx, body, betaHeader, vision, isAgent)
}

func (c *Client) ProxyMessages(ctx context.Context, body []byte, betaHeader string, vision, isAgent bool) (*http.Response, error) {
	return c.doCopilotRequest(ctx, http.MethodPost, "/v1/messages", body, requestHeaders(ctx, isAgent, vision, betaHeader))
}

// ProxyCountTokens asks Copilot's Messages endpoint for an exact input token count.
func (c *Client) ProxyCountTokens(ctx context.Context, body []byte, betaHeader string) (*http.Response, error) {
	return c.doCopilotRequest(ctx, http.MethodPost, "/v1/messages/count_tokens", body, requestHeaders(ctx, false, false, betaHeader))
}

// ProxyResponses forwards a request to the Copilot Responses API.
func ProxyResponses(ctx context.Context, body []byte, isAgent, vision bool) (*http.Response, error) {
	return defaultClient.ProxyResponses(ctx, body, isAgent, vision)
}

func (c *Client) ProxyResponses(ctx context.Context, body []byte, isAgent, vision bool) (*http.Response, error) {
	body, err := prepareResponsesBody(ctx, body)
	if err != nil {
		return nil, err
	}
	return c.doCopilotRequest(ctx, http.MethodPost, "/responses", body, requestHeaders(ctx, isAgent, vision, ""))
}

// ProxyEmbeddings forwards a request to the Copilot Embeddings API.
func ProxyEmbeddings(ctx context.Context, body []byte) (*http.Response, error) {
	return defaultClient.ProxyEmbeddings(ctx, body)
}

func (c *Client) ProxyEmbeddings(ctx context.Context, body []byte) (*http.Response, error) {
	return c.doCopilotRequest(ctx, http.MethodPost, "/embeddings", body, nil)
}

// interactionTypeKey carries the kind of interaction on a request context.
type interactionTypeKey struct{}

type retryTrackerKey struct{}

// ErrRequestNotSent identifies local failures before any HTTP attempt.
var ErrRequestNotSent = errors.New("upstream request not sent")

// RetryTracker counts earlier attempts whose token usage is unknown.
type RetryTracker struct {
	uncertain atomic.Int64
}

func WithRetryTracker(ctx context.Context) (context.Context, *RetryTracker) {
	tracker := &RetryTracker{}
	return context.WithValue(ctx, retryTrackerKey{}, tracker), tracker
}

func (t *RetryTracker) Uncertain() int64 {
	return t.uncertain.Load()
}

func recordUncertainRetry(ctx context.Context) {
	if tracker, ok := ctx.Value(retryTrackerKey{}).(*RetryTracker); ok {
		tracker.uncertain.Add(1)
	}
}

// WithSubagentInteraction marks ctx as a subagent request. The official client
// sends X-Interaction-Type: conversation-subagent for these instead of
// conversation-agent.
func WithSubagentInteraction(ctx context.Context) context.Context {
	return context.WithValue(ctx, interactionTypeKey{}, api.InteractionSubagent)
}

// interactionType returns the X-Interaction-Type for a request context.
func interactionType(ctx context.Context) string {
	if v, ok := ctx.Value(interactionTypeKey{}).(string); ok {
		return v
	}
	return api.InteractionAgent
}

func requestHeaders(ctx context.Context, isAgent, vision bool, betaHeader string) func(http.Header) {
	return func(header http.Header) {
		api.SetInitiatorHeader(header, isAgent)
		header.Set("X-Interaction-Type", interactionType(ctx))
		if vision {
			header.Set("Copilot-Vision-Request", "true")
		}
		if betaHeader != "" {
			header.Set("Anthropic-Beta", betaHeader)
		}
	}
}

func (c *Client) doCopilotRequest(ctx context.Context, method, path string, body []byte, configure func(http.Header)) (*http.Response, error) {
	buildRequest := func() (*http.Request, error) {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.buildURL(path), reader)
		if err != nil {
			return nil, err
		}
		req.Header = c.buildHeaders()
		if configure != nil {
			configure(req.Header)
		}
		return req, nil
	}

	refreshedToken := false
	priorAttemptUncertain := false
	pendingUncertain := false
	retriedIncompleteBody := false
	var nextClient HTTPDoer
	var pendingRejection *api.HTTPError
	for attempt := 0; attempt < c.retry.MaxAttempts; attempt++ {
		req, err := buildRequest()
		client := c.httpClient()
		if nextClient != nil {
			client, nextClient = nextClient, nil
		}
		// Header construction or token refresh can outlast the caller.
		// Until Do starts, the preceding attempt is still the last one.
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			if pendingRejection != nil {
				pendingRejection.Cause = err
				return nil, pendingRejection
			}
			if attempt == 0 {
				return nil, fmt.Errorf("%w: %w", ErrRequestNotSent, err)
			}
			return nil, fmt.Errorf("preparing upstream retry: %w", err)
		}
		pendingRejection = nil
		if pendingUncertain {
			recordUncertainRetry(ctx)
			pendingUncertain = false
		}
		started := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			// Dropped connections are replayable (the body is rebuilt each
			// attempt); a cancelled context is not — the caller is gone.
			if ctx.Err() != nil || attempt+1 >= c.retry.MaxAttempts {
				return nil, fmt.Errorf("sending upstream request: %w", err)
			}
			delay := min(c.retry.BaseDelay<<attempt, c.retry.MaxDelay)
			slog.Warn("retrying upstream transport error", "path", path, "attempt", attempt+1,
				"delay", delay, "error", err)
			if waitErr := c.retry.Wait(ctx, delay); waitErr != nil {
				return nil, fmt.Errorf("waiting to retry upstream request: %w", waitErr)
			}
			priorAttemptUncertain = true
			pendingUncertain = true
			continue
		}
		slog.Debug("upstream response", "method", method, "path", path, "status", resp.StatusCode,
			"attempt", attempt+1, "latency", time.Since(started).Round(time.Millisecond),
			"request_id", resp.Header.Get("X-Request-ID"))
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			return resp, nil
		}
		if isTokenExpired(resp.StatusCode) && !refreshedToken {
			httpErr := api.NewHTTPError(resp)
			resp.Body.Close()
			httpErr.PriorAttemptUncertain = priorAttemptUncertain
			refreshedToken = true
			slog.Warn("upstream auth error; refreshing token", "path", path, "status", resp.StatusCode)
			if c.refreshToken == nil {
				httpErr.Cause = fmt.Errorf("token refresh is not configured")
				slog.Error("upstream token refresh failed", "error", httpErr.Cause)
				return nil, httpErr
			}
			if err := c.refreshToken(); err != nil {
				httpErr.Cause = fmt.Errorf("token refresh failed: %w", err)
				slog.Error("upstream token refresh failed", "error", httpErr.Cause)
				return nil, httpErr
			}
			// With no attempt left, the definite rejection is the result; the
			// refreshed token still serves the next request.
			if attempt+1 >= c.retry.MaxAttempts {
				return nil, httpErr
			}
			pendingRejection = httpErr
			continue
		}
		if resp.StatusCode == http.StatusRequestTimeout {
			httpErr := api.NewHTTPError(resp)
			resp.Body.Close()
			httpErr.PriorAttemptUncertain = priorAttemptUncertain
			if httpErr.IncompleteRequestBody() && !retriedIncompleteBody && !priorAttemptUncertain && attempt+1 < c.retry.MaxAttempts {
				delay := retryDelay(resp, attempt, c.retry)
				if delay <= c.retry.MaxRetryAfter {
					retriedIncompleteBody = true
					var ok bool
					nextClient, ok = freshConnectionClient(c.httpClient())
					if !ok {
						return nil, httpErr
					}
					slog.Warn("retrying incomplete upstream upload", "path", path, "attempt", attempt+1, "delay", delay)
					if err := c.retry.Wait(ctx, delay); err != nil {
						httpErr.Cause = fmt.Errorf("waiting to retry upstream request: %w", err)
						return nil, httpErr
					}
					pendingRejection = httpErr
					continue
				}
			}
			return nil, httpErr
		}
		if isRetryableStatus(resp.StatusCode) && attempt+1 < c.retry.MaxAttempts {
			delay := retryDelay(resp, attempt, c.retry)
			// Retrying inside the window spends a premium request on another 429.
			if resp.StatusCode == http.StatusTooManyRequests && delay > c.retry.MaxRetryAfter {
				httpErr := api.NewHTTPError(resp)
				resp.Body.Close()
				httpErr.PriorAttemptUncertain = priorAttemptUncertain
				slog.Warn("rate limited beyond retry window; returning to caller",
					"path", path, "retry_after", delay)
				return nil, httpErr
			}
			var rejected *api.HTTPError
			if resp.StatusCode >= 400 && resp.StatusCode < 500 {
				rejected = api.NewHTTPError(resp)
				rejected.PriorAttemptUncertain = priorAttemptUncertain
				resp.Body.Close()
			} else {
				drainAndClose(resp.Body)
			}
			slog.Warn("retrying transient upstream response", "path", path, "status", resp.StatusCode,
				"attempt", attempt+1, "delay", delay)
			if err := c.retry.Wait(ctx, delay); err != nil {
				if rejected != nil {
					rejected.Cause = fmt.Errorf("waiting to retry upstream request: %w", err)
					return nil, rejected
				}
				return nil, fmt.Errorf("waiting to retry upstream request: %w", err)
			}
			pendingRejection = rejected
			if resp.StatusCode >= http.StatusInternalServerError {
				priorAttemptUncertain = true
				pendingUncertain = true
			}
			continue
		}
		httpErr := api.NewHTTPError(resp)
		resp.Body.Close()
		httpErr.PriorAttemptUncertain = priorAttemptUncertain
		if path != "/responses" || httpErr.StatusCode != http.StatusBadRequest ||
			priorAttemptUncertain || attempt+1 >= c.retry.MaxAttempts || ctx.Err() != nil {
			return nil, httpErr
		}
		// A corrected request can be sent immediately unless the upstream asks us to wait.
		delay, _ := retryAfterDelay(resp.Header)
		if delay > c.retry.MaxRetryAfter {
			return nil, httpErr
		}
		repaired, ok := withoutRejectedAgentContent(body, httpErr.Body)
		if !ok {
			return nil, httpErr
		}
		if delay > 0 {
			if err := c.retry.Wait(ctx, delay); err != nil {
				httpErr.Cause = fmt.Errorf("waiting to retry upstream request: %w", err)
				return nil, httpErr
			}
		}
		body = repaired
		pendingRejection = httpErr
		slog.Warn("retrying Responses without rejected encrypted agent content", "attempt", attempt+1, "delay", delay)
	}
	return nil, fmt.Errorf("upstream request retry exhausted")
}

func freshConnectionClient(doer HTTPDoer) (HTTPDoer, bool) {
	client, ok := doer.(*http.Client)
	if !ok {
		return nil, false
	}
	roundTripper := client.Transport
	if roundTripper == nil {
		roundTripper = http.DefaultTransport
	}
	transport, ok := roundTripper.(*http.Transport)
	if !ok {
		return nil, false
	}
	fresh := *client
	freshTransport := transport.Clone()
	freshTransport.DisableKeepAlives = true
	fresh.Transport = freshTransport
	return &fresh, true
}

func normalizeRetryPolicy(policy RetryPolicy) RetryPolicy {
	if policy.MaxAttempts <= 0 {
		policy.MaxAttempts = 3
	}
	if policy.BaseDelay <= 0 {
		policy.BaseDelay = 200 * time.Millisecond
	}
	if policy.MaxDelay <= 0 {
		policy.MaxDelay = 5 * time.Second
	}
	if policy.MaxRetryAfter <= 0 {
		policy.MaxRetryAfter = 10 * time.Second
	}
	if policy.Wait == nil {
		policy.Wait = func(ctx context.Context, delay time.Duration) error {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		}
	}
	return policy
}

func isRetryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusBadGateway ||
		status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// retryDelay honours Retry-After when present, else exponential backoff. It is
// returned unclamped; clamping would retry while the window is still open.
func retryDelay(resp *http.Response, attempt int, policy RetryPolicy) time.Duration {
	if delay, ok := retryAfterDelay(resp.Header); ok {
		return delay
	}
	delay := policy.BaseDelay << attempt
	return min(delay, policy.MaxDelay)
}

func retryAfterDelay(header http.Header) (time.Duration, bool) {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return 0, false
	}
	seconds, err := strconv.ParseUint(value, 10, 64)
	if err == nil || errors.Is(err, strconv.ErrRange) {
		// A large delay must not wrap into an immediate retry.
		if seconds > math.MaxInt64/uint64(time.Second) {
			return math.MaxInt64, true
		}
		return time.Duration(seconds) * time.Second, true
	}
	if when, err := http.ParseTime(value); err == nil {
		return max(time.Until(when), 0), true
	}
	return 0, false
}

func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
	_ = body.Close()
}

// ChatCompletionPayload contains the fields we need to inspect/modify
// in a chat completion request. We use a partial struct to avoid
// defining the entire OpenAI spec.
type ChatCompletionPayload struct {
	Model     string           `json:"model"`
	Stream    bool             `json:"stream"`
	MaxTokens *int             `json:"max_tokens,omitempty"`
	Messages  []map[string]any `json:"messages"`
}

// ParseAndPatchChatCompletion reads the request body, patches max_tokens if
// missing, and determines the initiator. Returns the patched body bytes,
// whether streaming is requested, and whether this is an agent-initiated request.
func ParseAndPatchChatCompletion(body io.Reader) ([]byte, bool, bool, error) {
	return ParseAndPatchChatCompletionWithModels(body, state.Global)
}

// ModelFinder supplies model capabilities without coupling parsing to global state.
type ModelFinder interface {
	FindModel(string) *state.Model
}

func ParseAndPatchChatCompletionWithModels(body io.Reader, models ModelFinder) ([]byte, bool, bool, error) {
	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, false, false, fmt.Errorf("reading request body: %w", err)
	}

	// Parse into a generic map so we can patch without losing fields
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, false, false, fmt.Errorf("parsing request body: %w", err)
	}

	// Parse the fields we care about
	var parsed ChatCompletionPayload
	json.Unmarshal(raw, &parsed)

	isStream := parsed.Stream

	// Auto-fill max_tokens from model capabilities if missing
	if parsed.MaxTokens == nil {
		if model := models.FindModel(parsed.Model); model != nil {
			maxOut := model.Capabilities.Limits.MaxOutputTokens
			if maxOut > 0 {
				payload["max_tokens"] = maxOut
			}
		}
	}

	// Detect initiator: if last message is from assistant or tool, it's agent-initiated
	isAgent := false
	if len(parsed.Messages) > 0 {
		lastMsg := parsed.Messages[len(parsed.Messages)-1]
		if role, ok := lastMsg["role"].(string); ok {
			isAgent = role == "assistant" || role == "tool"
		}
	}

	// Re-marshal the patched payload
	patched, err := json.Marshal(payload)
	if err != nil {
		return nil, false, false, fmt.Errorf("marshaling patched payload: %w", err)
	}

	return patched, isStream, isAgent, nil
}
