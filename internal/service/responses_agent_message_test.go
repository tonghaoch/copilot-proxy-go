package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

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

func TestResponsesRetriesRejectedAgentMessage(t *testing.T) {
	var calls int
	client := NewClientWithOptions(ClientOptions{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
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
		})},
		BuildHeaders: func() http.Header { return make(http.Header) },
		BuildURL:     func(path string) string { return "https://example.test" + path },
	})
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
	client := NewClientWithOptions(ClientOptions{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(agentMessageRejection))}, nil
		})},
		BuildHeaders: func() http.Header {
			if calls == 1 {
				cancel()
			}
			return make(http.Header)
		},
		BuildURL: func(path string) string { return "https://example.test" + path },
	})
	_, err := client.ProxyResponses(ctx, []byte(agentMessageRequest), true, false)
	var upstream *api.HTTPError
	if !errors.Is(err, context.Canceled) || !errors.As(err, &upstream) || upstream.Body != agentMessageRejection || calls != 1 {
		t.Fatalf("error=%v attempts=%d", err, calls)
	}
}

func TestResponsesAgentMessageRetryScope(t *testing.T) {
	const messageOnly = `{"message":"` + agentMessageError + `"}`
	const onlyEncrypted = `{"type":"agent_message","id":"amsg_bad","content":[{"type":"encrypted_content","encrypted_content":"rejected"}]}`
	for _, tt := range []struct {
		name, body, rejection  string
		maxAttempts, wantCalls int
	}{
		{"same rejection twice", agentMessageRequest, agentMessageRejection, 3, 2},
		{"top level message", agentMessageRequest, messageOnly, 3, 2},
		{"no error type", agentMessageRequest, `{"error":` + messageOnly + `}`, 3, 2},
		{"only encrypted with other input", `{"input":[` + onlyEncrypted + `,{"role":"user","content":"continue"}]}`, agentMessageRejection, 3, 2},
		{"would empty input", `{"input":[` + onlyEncrypted + `]}`, agentMessageRejection, 3, 1},
		{"different error type", agentMessageRequest, strings.Replace(agentMessageRejection, "invalid_request_error", "other", 1), 3, 1},
		{"attempt limit", agentMessageRequest, agentMessageRejection, 1, 1},
		{"unknown ID", agentMessageRequest, strings.Replace(agentMessageRejection, "amsg_bad", "amsg_absent", 1), 3, 1},
		{"different reason", agentMessageRequest, strings.Replace(agentMessageRejection, "hydration failed", "unavailable", 1), 3, 1},
		{"wrong item type", strings.ReplaceAll(agentMessageRequest, "agent_message", "message"), agentMessageRejection, 3, 1},
		{"ambiguous ID", strings.Replace(agentMessageRequest, "amsg_other", "amsg_bad", 1), agentMessageRejection, 3, 1},
		{"mismatched metadata", strings.Replace(agentMessageRequest, `{"index":1},`, "", 1), agentMessageRejection, 3, 1},
		{"no encrypted part", strings.Replace(agentMessageRequest, `{"type":"encrypted_content","encrypted_content":"rejected"}`, `{"type":"input_text","text":"ok"}`, 1), agentMessageRejection, 3, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			client := NewClientWithOptions(ClientOptions{
				HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					if calls > 1 {
						body, err := io.ReadAll(req.Body)
						if err != nil || strings.Contains(string(body), `"rejected"`) || strings.Contains(string(body), `"content":[]`) {
							t.Fatalf("invalid retry: body=%s err=%v", body, err)
						}
					}
					return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(tt.rejection))}, nil
				})},
				BuildHeaders: func() http.Header { return make(http.Header) },
				BuildURL:     func(path string) string { return "https://example.test" + path },
				Retry:        RetryPolicy{MaxAttempts: tt.maxAttempts},
			})
			_, err := client.ProxyResponses(context.Background(), []byte(tt.body), true, false)
			var upstream *api.HTTPError
			if !errors.As(err, &upstream) || upstream.StatusCode != 400 || upstream.Body != tt.rejection || calls != tt.wantCalls {
				t.Fatalf("error=%v attempts=%d", err, calls)
			}
		})
	}
}
