package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tonghaoch/copilot-proxy-go/internal/api"
)

const agentMessageError = "The encrypted content for item amsg_bad could not be verified. Reason: encrypted content hydration failed: Encrypted content could not be decrypted or parsed."
const agentMessageRejection = `{"error":{"type":"invalid_request_error","message":"` + agentMessageError + `"}}`

const agentMessageRequest = `{
	"model":"test","stream":true,
	"input":[
		{"type":"reasoning","encrypted_content":"reasoning"},
		{"type":"agent_message","id":"amsg_other","content":[{"type":"encrypted_content","encrypted_content":"other"}]},
		{"type":"agent_message","id":"amsg_bad","author":"/root/helper","recipient":"/root",
		 "content":[{"type":"input_text","text":"before"},{"type":"encrypted_content","encrypted_content":"rejected"},{"type":"input_text","text":"after"}],
		 "internal_chat_message_metadata_passthrough":{"turn_id":"turn","content_item_metadata":[{"index":0},{"index":1},{"index":2}]}},
		{"type":"message","role":"user","content":"continue"}
	]
}`

func agentMessageClientOptions(transport roundTripFunc) ClientOptions {
	return ClientOptions{
		HTTPClient:   &http.Client{Transport: transport},
		BuildHeaders: func() http.Header { return make(http.Header) },
		BuildURL:     func(path string) string { return "https://example.test" + path },
	}
}

func TestResponsesRetriesRejectedAgentMessage(t *testing.T) {
	var calls int
	opts := agentMessageClientOptions(func(req *http.Request) (*http.Response, error) {
		calls++
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		if calls == 1 {
			if string(body) != agentMessageRequest {
				t.Fatal("first attempt changed the request")
			}
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(agentMessageRejection))}, nil
		}
		want := strings.Replace(agentMessageRequest, `{"type":"encrypted_content","encrypted_content":"rejected"},`, "", 1)
		want = strings.Replace(want, `{"index":1},`, "", 1)
		var gotPayload, wantPayload any
		if err := json.Unmarshal(body, &gotPayload); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(want), &wantPayload); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotPayload, wantPayload) {
			t.Fatalf("unexpected retry body: %s", body)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("event: response.completed\n\n"))}, nil
	})
	client := NewClientWithOptions(opts)
	ctx, tracker := WithRetryTracker(context.Background())
	resp, err := client.ProxyResponses(ctx, []byte(agentMessageRequest), true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || string(data) != "event: response.completed\n\n" || calls != 2 || tracker.Uncertain() != 0 {
		t.Fatalf("stream=%q err=%v attempts=%d uncertain=%d", data, err, calls, tracker.Uncertain())
	}
}

func TestResponsesAgentMessageCanceledRetryPreservesRejection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	opts := agentMessageClientOptions(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(agentMessageRejection))}, nil
	})
	opts.BuildHeaders = func() http.Header {
		if calls == 1 {
			cancel()
		}
		return make(http.Header)
	}
	client := NewClientWithOptions(opts)
	_, err := client.ProxyResponses(ctx, []byte(agentMessageRequest), true, false)
	var upstream *api.HTTPError
	if !errors.Is(err, context.Canceled) || !errors.As(err, &upstream) || upstream.Body != agentMessageRejection || calls != 1 {
		t.Fatalf("error=%v attempts=%d", err, calls)
	}
}

func TestResponsesAgentMessageRetryScope(t *testing.T) {
	const messageOnly = `{"message":"` + agentMessageError + `"}`
	const onlyEncrypted = `{"type":"agent_message","id":"amsg_bad","content":[{"type":"encrypted_content","encrypted_content":"rejected"}]}`
	const metadata = `[{"index":0},{"index":1},{"index":2}]`
	const passthrough = `{"turn_id":"turn","content_item_metadata":` + metadata + `}`
	for _, tt := range []struct {
		name        string
		body        string
		rejection   string
		maxAttempts int
		wantCalls   int
	}{
		{name: "same rejection twice", wantCalls: 2},
		{name: "top level message", rejection: messageOnly, wantCalls: 2},
		{name: "no error type", rejection: `{"error":` + messageOnly + `}`, wantCalls: 2},
		{name: "only encrypted with other input", body: `{"input":[` + onlyEncrypted + `,{"role":"user","content":"continue"}]}`, wantCalls: 2},
		{name: "would empty input", body: `{"input":[` + onlyEncrypted + `]}`},
		{name: "different error type", rejection: strings.Replace(agentMessageRejection, "invalid_request_error", "other", 1)},
		{name: "different top level type", rejection: `{"type":"other","message":"` + agentMessageError + `"}`},
		{name: "attempt limit", maxAttempts: 1},
		{name: "unknown ID", rejection: strings.Replace(agentMessageRejection, "amsg_bad", "amsg_absent", 1)},
		{name: "different reason", rejection: strings.Replace(agentMessageRejection, "hydration failed", "unavailable", 1)},
		{name: "wrong item type", body: strings.ReplaceAll(agentMessageRequest, "agent_message", "message")},
		{name: "ambiguous ID", body: strings.Replace(agentMessageRequest, "amsg_other", "amsg_bad", 1)},
		{name: "absent positional metadata", body: strings.Replace(agentMessageRequest, passthrough, `{"turn_id":"turn"}`, 1), wantCalls: 2},
		{name: "mismatched metadata", body: strings.Replace(agentMessageRequest, `{"index":1},`, "", 1)},
		{name: "object metadata", body: strings.Replace(agentMessageRequest, metadata, `{"1":{"index":1}}`, 1)},
		{name: "null metadata", body: strings.Replace(agentMessageRequest, metadata, "null", 1)},
		{name: "malformed metadata container", body: strings.Replace(agentMessageRequest, passthrough, `[]`, 1)},
		{name: "no encrypted part", body: strings.Replace(agentMessageRequest, `{"type":"encrypted_content","encrypted_content":"rejected"}`, `{"type":"input_text","text":"ok"}`, 1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := cmp.Or(tt.body, agentMessageRequest)
			rejection := cmp.Or(tt.rejection, agentMessageRejection)
			wantCalls := cmp.Or(tt.wantCalls, 1)
			calls := 0
			opts := agentMessageClientOptions(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls > 1 {
					body, err := io.ReadAll(req.Body)
					if err != nil || strings.Contains(string(body), `"rejected"`) || strings.Contains(string(body), `"content":[]`) {
						t.Fatalf("invalid retry: body=%s err=%v", body, err)
					}
				}
				return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(rejection))}, nil
			})
			opts.Retry.MaxAttempts = tt.maxAttempts
			client := NewClientWithOptions(opts)
			_, err := client.ProxyResponses(context.Background(), []byte(request), true, false)
			var upstream *api.HTTPError
			if !errors.As(err, &upstream) || upstream.StatusCode != 400 || upstream.Body != rejection || calls != wantCalls {
				t.Fatalf("error=%v attempts=%d, want %d", err, calls, wantCalls)
			}
		})
	}
}

func TestResponsesAgentMessageRetryAfter(t *testing.T) {
	for _, tt := range []struct {
		name       string
		retryAfter string
		wantWaits  []time.Duration
		waitErr    error
		wantCalls  int
	}{
		{name: "immediate without header", wantCalls: 2},
		{name: "zero delay", retryAfter: "0", wantCalls: 2},
		{name: "malformed delay", retryAfter: "invalid", wantCalls: 2},
		{name: "short delay", retryAfter: "2", wantWaits: []time.Duration{2 * time.Second}, wantCalls: 2},
		{name: "at limit", retryAfter: "10", wantWaits: []time.Duration{10 * time.Second}, wantCalls: 2},
		{name: "beyond limit", retryAfter: "60", wantCalls: 1},
		{name: "duration overflow", retryAfter: "9223372037", wantCalls: 1},
		{name: "future date beyond limit", retryAfter: time.Now().Add(time.Hour).UTC().Format(http.TimeFormat), wantCalls: 1},
		{name: "canceled wait", retryAfter: "2", wantWaits: []time.Duration{2 * time.Second}, waitErr: context.Canceled, wantCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var waits []time.Duration
			calls := 0
			header := make(http.Header)
			if tt.retryAfter != "" {
				header.Set("Retry-After", tt.retryAfter)
			}
			opts := agentMessageClientOptions(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 400, Header: header, Body: io.NopCloser(strings.NewReader(agentMessageRejection))}, nil
			})
			opts.Retry.Wait = func(_ context.Context, delay time.Duration) error {
				waits = append(waits, delay)
				return tt.waitErr
			}
			client := NewClientWithOptions(opts)
			ctx, tracker := WithRetryTracker(context.Background())
			_, err := client.ProxyResponses(ctx, []byte(agentMessageRequest), true, false)
			var upstream *api.HTTPError
			if !errors.As(err, &upstream) || upstream.Body != agentMessageRejection || upstream.Header.Get("Retry-After") != tt.retryAfter {
				t.Fatalf("lost upstream rejection: %v", err)
			}
			if tt.waitErr != nil && !errors.Is(err, tt.waitErr) {
				t.Fatalf("lost wait error: %v", err)
			}
			if calls != tt.wantCalls || !slices.Equal(waits, tt.wantWaits) || tracker.Uncertain() != 0 {
				t.Fatalf("calls=%d waits=%v uncertain=%d", calls, waits, tracker.Uncertain())
			}
		})
	}
}
