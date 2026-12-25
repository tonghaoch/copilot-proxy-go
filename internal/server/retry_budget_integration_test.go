package server_test

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tonghaoch/copilot-proxy-go/internal/handler"
	"github.com/tonghaoch/copilot-proxy-go/internal/server"
	"github.com/tonghaoch/copilot-proxy-go/internal/service"
	"github.com/tonghaoch/copilot-proxy-go/internal/state"
)

type retryBudgetTransport struct {
	calls       int
	failures    int
	finalStatus int
}

func (c *retryBudgetTransport) Do(*http.Request) (*http.Response, error) {
	c.calls++
	if c.calls <= c.failures {
		return nil, errors.New("connection reset")
	}
	body := `{"id":"m","type":"message","role":"assistant","model":"test-model","content":[],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":4,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":4}}}`
	if c.finalStatus == http.StatusRequestTimeout {
		body = `{"error":{"message":"Timed out reading request body. Try again, or use a smaller request size."}}`
	}
	return &http.Response{StatusCode: c.finalStatus, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestBudgetAccountsEarlierUncertainAttempts(t *testing.T) {
	for _, tt := range []struct {
		name        string
		failures    int
		finalStatus int
		reported    float64
		reserved    float64
		compaction  bool
	}{
		{"success after two lost responses", 2, http.StatusOK, 0.028, 4.4, false},
		{"rejected upload after a lost response", 1, http.StatusRequestTimeout, 0, 2.2, false},
		{"compaction retry succeeds", 2, http.StatusOK, 0.028, 0, true},
		{"compaction retry rejected", 1, http.StatusRequestTimeout, 0, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			transport := &retryBudgetTransport{failures: tt.failures, finalStatus: tt.finalStatus}
			upstream := service.NewClientWithOptions(service.ClientOptions{
				HTTPClient:   transport,
				BuildHeaders: func() http.Header { return make(http.Header) },
				BuildURL:     func(path string) string { return "https://example.test" + path },
				Retry:        service.RetryPolicy{Wait: func(context.Context, time.Duration) error { return nil }},
			})
			model := pricedBudgetModel(t, []string{"/v1/messages"})
			model.Capabilities.Limits = state.ModelLimits{MaxContextWindowTokens: 1000, MaxOutputTokens: 100}
			models := &state.State{}
			models.SetModels([]state.Model{model})
			budget, err := state.NewTokenBudget(100)
			if err != nil {
				t.Fatal(err)
			}
			h := handler.New(handler.Dependencies{State: models, Metrics: &contractMetrics{}, Copilot: upstream, Budget: budget})
			srv := server.NewWithHandler(server.Options{}, h)
			body := `{"model":"test-model","max_tokens":20,"messages":[{"role":"user","content":"hello"}]}`
			wantEstimates := int64(tt.failures)
			if tt.compaction {
				body = `{"model":"test-model","max_tokens":20,"context_management":{"edits":[{"type":"compact_20260112"}]},"messages":[{"role":"user","content":"hello"}]}`
				wantEstimates = 0
			}
			response := serveBudgetRequest(srv, http.MethodPost, "/v1/messages", body)
			got := budget.Snapshot()
			if response.Code != tt.finalStatus || transport.calls != tt.failures+1 ||
				math.Abs(got.ReportedUsageUSD-tt.reported) > 1e-9 ||
				math.Abs(got.ReservedUSD-tt.reserved) > 1e-9 || got.ConservativeEstimates != wantEstimates ||
				got.AccountingPaused != tt.compaction {
				t.Fatalf("status=%d calls=%d budget=%+v body=%s", response.Code, transport.calls, got, response.Body.String())
			}
		})
	}
}

func TestBudgetIgnoresRequestsCancelledBeforeDispatch(t *testing.T) {
	padding := strings.Repeat("a", (32<<20)+1024)
	const message = `{"model":"test-model","max_tokens":20,"messages":[{"role":"user","content":"hello"}]}`
	const input = `{"model":"test-model","input":"hello"}`
	tests := []struct {
		name, path, endpoint, body string
	}{
		{"oversized responses", "/v1/responses", "/responses", strings.Replace(input, "hello", padding, 1)},
		{"oversized messages via responses", "/v1/messages", "/responses", strings.Replace(message, "hello", padding, 1)},
		{"responses", "/v1/responses", "/responses", input},
		{"messages via responses", "/v1/messages", "/responses", message},
		{"native messages", "/v1/messages", "/v1/messages", message},
		{"messages via chat", "/v1/messages", "/chat/completions", message},
		{"chat", "/v1/chat/completions", "/chat/completions", message},
		{"embeddings", "/v1/embeddings", "/embeddings", input},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := &retryBudgetTransport{finalStatus: http.StatusOK}
			upstream := service.NewClientWithOptions(service.ClientOptions{
				HTTPClient:   transport,
				BuildHeaders: func() http.Header { return make(http.Header) },
				BuildURL:     func(path string) string { return "https://example.test" + path },
			})
			model := pricedBudgetModel(t, []string{tt.endpoint})
			model.Capabilities.Limits = state.ModelLimits{MaxContextWindowTokens: 1000, MaxOutputTokens: 100}
			models := &state.State{}
			models.SetModels([]state.Model{model})
			budget, err := state.NewTokenBudget(100)
			if err != nil {
				t.Fatal(err)
			}
			h := handler.New(handler.Dependencies{State: models, Metrics: &contractMetrics{}, Copilot: upstream, Budget: budget})
			srv := server.NewWithHandler(server.Options{}, h)

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			req := httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(tt.body)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			setTestAuthorization(req)
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)

			got := budget.Snapshot()
			if transport.calls != 0 || got.EstimatedSpentUSD != 0 || got.ReservedUSD != 0 || got.ConservativeEstimates != 0 || got.Blocked {
				t.Fatalf("cancelled before dispatch changed budget: calls=%d budget=%+v", transport.calls, got)
			}
		})
	}
}

type embeddingsRetryTransport struct {
	calls int
}

func (c *embeddingsRetryTransport) Do(*http.Request) (*http.Response, error) {
	c.calls++
	if c.calls == 1 {
		return nil, errors.New("connection reset")
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{"data":[],"usage":{"prompt_tokens":10,"total_tokens":10}}`)),
	}, nil
}

func TestBudgetRecordsKnownEmbeddingsChargeWhenUncertainRetryCannotBePriced(t *testing.T) {
	transport := &embeddingsRetryTransport{}
	upstream := service.NewClientWithOptions(service.ClientOptions{
		HTTPClient:   transport,
		BuildHeaders: func() http.Header { return make(http.Header) },
		BuildURL:     func(path string) string { return "https://example.test" + path },
		Retry:        service.RetryPolicy{Wait: func(context.Context, time.Duration) error { return nil }},
	})
	model := pricedBudgetModel(t, []string{"/embeddings"})
	models := &state.State{}
	models.SetModels([]state.Model{model})
	budget, err := state.NewTokenBudget(100)
	if err != nil {
		t.Fatal(err)
	}
	h := handler.New(handler.Dependencies{State: models, Metrics: &contractMetrics{}, Copilot: upstream, Budget: budget})
	srv := server.NewWithHandler(server.Options{}, h)
	res := serveBudgetRequest(srv, http.MethodPost, "/v1/embeddings", `{"model":"test-model","input":"hello"}`)
	if res.Code != http.StatusOK || transport.calls != 2 {
		t.Fatalf("status=%d calls=%d body=%s", res.Code, transport.calls, res.Body.String())
	}
	got := budget.Snapshot()
	if !got.Blocked || !got.AccountingPaused || math.Abs(got.ReportedUsageUSD-0.01) > 1e-9 || math.Abs(got.EstimatedSpentUSD-0.01) > 1e-9 || got.ReservedUSD != 0 {
		t.Fatalf("budget = %+v, want paused with reported_usage_usd=0.01", got)
	}
}

func TestBudgetCancellationDuringDispatchPreparation(t *testing.T) {
	for _, tt := range []struct {
		name                               string
		firstStatus, wantCalls, wantStatus int
		wantReserve                        float64
	}{
		{"before first dispatch", 200, 0, 500, 0},
		{"after rejected attempt", 401, 1, 401, 0},
		{"after uncertain attempt", 503, 1, 500, 2.2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			transport := &retryBudgetTransport{finalStatus: tt.firstStatus}
			upstream := service.NewClientWithOptions(service.ClientOptions{
				HTTPClient: transport,
				BuildHeaders: func() http.Header {
					if transport.calls == tt.wantCalls && tt.firstStatus != 401 {
						cancel()
					}
					return make(http.Header)
				},
				BuildURL:     func(path string) string { return "https://example.test" + path },
				RefreshToken: func() error { cancel(); return nil },
				Retry:        service.RetryPolicy{Wait: func(context.Context, time.Duration) error { return nil }},
			})
			model := pricedBudgetModel(t, []string{"/v1/messages"})
			model.Capabilities.Limits = state.ModelLimits{MaxContextWindowTokens: 1000, MaxOutputTokens: 100}
			models := &state.State{}
			models.SetModels([]state.Model{model})
			budget, _ := state.NewTokenBudget(100)
			h := handler.New(handler.Dependencies{State: models, Metrics: &contractMetrics{}, Copilot: upstream, Budget: budget})
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages",
				strings.NewReader(`{"model":"test-model","max_tokens":20,"messages":[{"role":"user","content":"hello"}]}`))
			w := httptest.NewRecorder()
			h.Messages(w, req)
			got := budget.Snapshot()
			if transport.calls != tt.wantCalls || w.Code != tt.wantStatus || got.InFlight != 0 ||
				got.Blocked || got.ReportedUsageUSD != 0 || math.Abs(got.ReservedUSD-tt.wantReserve) > 1e-9 {
				t.Fatalf("calls=%d status=%d budget=%+v", transport.calls, w.Code, got)
			}
		})
	}
}
