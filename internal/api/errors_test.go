package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestForwardInvalidRequest(t *testing.T) {
	recorder := httptest.NewRecorder()
	cause := errors.New("bad json")
	err := InvalidRequest("invalid request body", cause)
	ForwardError(recorder, err)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", recorder.Code)
	}
	if !errors.Is(err, cause) {
		t.Fatal("expected invalid request to retain its cause")
	}
	want := `{"error":{"message":"invalid request body","type":"invalid_request_error"}}`
	if got := recorder.Body.String(); len(got) == 0 || got[:len(got)-1] != want {
		t.Fatalf("unexpected response: %s", got)
	}
}

func TestForwardErrorMapsUpstreamStatusAndHeaders(t *testing.T) {
	tests := []struct {
		status int
		want   string
	}{
		{http.StatusUnauthorized, "authentication_error"},
		{http.StatusForbidden, "permission_error"},
		{http.StatusNotFound, "not_found_error"},
		{http.StatusTooManyRequests, "rate_limit_error"},
		{http.StatusBadGateway, "api_error"},
	}

	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			ForwardError(recorder, &HTTPError{
				Message: "upstream failed", StatusCode: tt.status,
				Header: http.Header{"Retry-After": []string{"3"}},
			})
			var response ErrorResponse
			if err := json.NewDecoder(recorder.Body).Decode(&response); err != nil {
				t.Fatal(err)
			}
			if response.Error.Type != tt.want {
				t.Fatalf("expected %q, got %q", tt.want, response.Error.Type)
			}
			if recorder.Header().Get("Retry-After") != "3" {
				t.Fatal("expected Retry-After to be forwarded")
			}
		})
	}
}

func TestIncompleteRequestBodyTimeout(t *testing.T) {
	tests := []struct {
		status int
		body   string
		want   bool
	}{
		{http.StatusRequestTimeout, `{"error":{"message":"Timed out reading request body. Try again, or use a smaller request size."}}`, true},
		{http.StatusRequestTimeout, `{"message":"Timed out reading request body. Try again, or use a smaller request size."}`, true},
		{http.StatusRequestTimeout, `{"error":{"message":"The model timed out"},"message":"Timed out reading request body. Try again, or use a smaller request size."}`, false},
		{http.StatusRequestTimeout, `{"error":{"message":"The model timed out"}}`, false},
		{http.StatusRequestTimeout, `not json`, false},
		{http.StatusBadRequest, `{"error":{"message":"Timed out reading request body. Try again, or use a smaller request size."}}`, false},
	}
	for _, tt := range tests {
		err := &HTTPError{StatusCode: tt.status, Body: tt.body}
		if got := err.IncompleteRequestBody(); got != tt.want {
			t.Errorf("status=%d body=%s: got %v, want %v", tt.status, tt.body, got, tt.want)
		}
	}
}

func TestForwardErrorEnvelopePrecedence(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		want ErrorDetail
	}{
		{
			name: "nested error overrides status and top level",
			body: `{"message":"outer","type":"other","error":{"message":"inner","type":"nested_error"}}`,
			want: ErrorDetail{Message: "inner", Type: "nested_error"},
		},
		{
			name: "top level message keeps status type",
			body: `{"message":"outer","type":"other","error":{"type":"unused"}}`,
			want: ErrorDetail{Message: "outer", Type: "invalid_request_error"},
		},
		{
			name: "invalid JSON keeps status and message",
			body: `not json`,
			want: ErrorDetail{Message: "bad request", Type: "invalid_request_error"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			ForwardError(recorder, &HTTPError{Message: "bad request", StatusCode: http.StatusBadRequest, Body: tt.body})
			var response ErrorResponse
			if err := json.NewDecoder(recorder.Body).Decode(&response); err != nil {
				t.Fatal(err)
			}
			if response.Error != tt.want {
				t.Fatalf("got %+v, want %+v", response.Error, tt.want)
			}
		})
	}
}
