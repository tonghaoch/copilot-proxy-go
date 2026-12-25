package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tonghaoch/copilot-proxy-go/internal/state"
)

func TestShutdownWaitsForInFlightRequest(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		io.WriteString(w, "finished")
	})}
	signals := make(chan os.Signal, 1)
	canceled := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- serveUntilShutdown(srv, listener, signals, func() { close(canceled) })
	}()
	response := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + listener.Addr().String())
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		response <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not start")
	}
	signals <- syscall.SIGTERM
	<-canceled
	select {
	case err := <-done:
		t.Fatalf("server exited before request completed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-response; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not stop after the request completed")
	}
}

// A request still running at the shutdown timeout is cancelled and allowed to
// finish, so it records its usage before the final budget is logged.
func TestShutdownCancelsRequestsAfterTimeout(t *testing.T) {
	oldTimeout, oldGrace := shutdownTimeout, shutdownCancelGrace
	shutdownTimeout, shutdownCancelGrace = 50*time.Millisecond, 2*time.Second
	t.Cleanup(func() { shutdownTimeout, shutdownCancelGrace = oldTimeout, oldGrace })

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started, recorded := make(chan struct{}), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(recorded)
	})}
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		done <- serveUntilShutdown(srv, listener, signals, func() {})
	}()
	go func() {
		if resp, err := http.Get("http://" + listener.Addr().String()); err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not start")
	}
	signals <- syscall.SIGTERM
	select {
	case err := <-done:
		select {
		case <-recorded:
		default:
			t.Fatal("shutdown returned before the cancelled request finished")
		}
		if err != nil {
			t.Fatalf("shutdown after cancelling requests: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not cancel the remaining request")
	}
}

func TestShutdownReturnsListenErrors(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener.Close()
	srv := &http.Server{}
	if err := serveUntilShutdown(srv, listener, make(chan os.Signal), context.CancelFunc(func() {})); err == nil {
		t.Fatal("closed listener should return an error")
	}
}

func budgetModelWithoutLimits(t *testing.T) *state.Model {
	t.Helper()
	var model state.Model
	err := json.Unmarshal([]byte(`{"id":"test-model","billing":{"token_prices":{"batch_size":1000,
		"default":{"max_prompt_tokens":100,"input_price":100,"output_price":200,"cache_read_price":10,"cache_write_price":125,"cache_write_1h_price":200}}}}`), &model)
	if err != nil {
		t.Fatal(err)
	}
	return &model
}

func captureFinalBudgetLog(t *testing.T, budget *state.TokenBudget) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	logFinalTokenBudget(log, budget)
	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("unmarshal log %q: %v", buf.String(), err)
	}
	return entry
}

func TestFinalBudgetLogDistinguishesPausedAccountingFromNormalExhaustion(t *testing.T) {
	t.Run("cancelled request with missing usage and no model limits logs INCOMPLETE warning", func(t *testing.T) {
		oldTimeout, oldGrace := shutdownTimeout, shutdownCancelGrace
		shutdownTimeout, shutdownCancelGrace = 50*time.Millisecond, 2*time.Second
		t.Cleanup(func() { shutdownTimeout, shutdownCancelGrace = oldTimeout, oldGrace })

		budget, err := state.NewTokenBudget(10)
		if err != nil {
			t.Fatal(err)
		}
		model := budgetModelWithoutLimits(t)

		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{})
		srv := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			admission, err := budget.Admit(model, "messages")
			if err != nil {
				t.Errorf("admit: %v", err)
				return
			}
			close(started)
			<-r.Context().Done()
			// Upstream never returned usage and the model has no output limit,
			// so Complete pauses accounting and decrements in_flight to 0.
			budget.Complete(admission, state.RequestRecord{
				Backend:           "messages",
				UpstreamAttempted: true,
			})
		})}
		signals := make(chan os.Signal, 1)
		done := make(chan error, 1)
		go func() {
			done <- serveUntilShutdown(srv, listener, signals, func() {})
		}()
		clientDone := make(chan struct{})
		go func() {
			defer close(clientDone)
			if resp, err := http.Get("http://" + listener.Addr().String()); err == nil {
				resp.Body.Close()
			}
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("request did not start")
		}
		signals <- syscall.SIGTERM
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("shutdown: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("shutdown did not finish")
		}
		<-clientDone

		snap := budget.Snapshot()
		if snap.InFlight != 0 || !snap.Blocked || !snap.AccountingPaused || snap.Reason == "" {
			t.Fatalf("unexpected snapshot after cancelled incomplete request: %+v", snap)
		}

		entry := captureFinalBudgetLog(t, budget)
		if entry["level"] != "WARN" {
			t.Fatalf("level = %v, want WARN (entry: %v)", entry["level"], entry)
		}
		msg, _ := entry["msg"].(string)
		if !strings.Contains(msg, "INCOMPLETE") || !strings.Contains(msg, "--budget-spent-usd") {
			t.Fatalf("msg = %q, want INCOMPLETE and unsafe-to-restore warning", msg)
		}
		if entry["reason"] != snap.Reason {
			t.Fatalf("reason = %v, want %q", entry["reason"], snap.Reason)
		}
		if entry["accounting_paused"] != true {
			t.Fatalf("accounting_paused = %v, want true", entry["accounting_paused"])
		}
	})

	t.Run("normally exhausted budget logs complete final total", func(t *testing.T) {
		budget, err := state.NewTokenBudget(0.05)
		if err != nil {
			t.Fatal(err)
		}
		model := budgetModelWithoutLimits(t)
		admission, err := budget.Admit(model, "messages")
		if err != nil {
			t.Fatal(err)
		}
		budget.Complete(admission, state.RequestRecord{
			Backend:           "messages",
			UpstreamAttempted: true,
			InputUsageKnown:   true,
			OutputUsageKnown:  true,
			InputTokens:       50,
			OutputTokens:      5,
		})

		snap := budget.Snapshot()
		if snap.InFlight != 0 || !snap.Blocked || snap.AccountingPaused {
			t.Fatalf("unexpected snapshot after normal exhaustion: %+v", snap)
		}

		entry := captureFinalBudgetLog(t, budget)
		if entry["level"] != "INFO" {
			t.Fatalf("level = %v, want INFO (entry: %v)", entry["level"], entry)
		}
		msg, _ := entry["msg"].(string)
		if msg != "final token budget" {
			t.Fatalf("msg = %q, want %q", msg, "final token budget")
		}
		if _, hasReason := entry["reason"]; hasReason {
			t.Fatalf("unexpected reason on complete final budget: %v", entry["reason"])
		}
		if spent, _ := entry["estimated_spent_usd"].(float64); spent < 0.05 {
			t.Fatalf("estimated_spent_usd = %v, want >= 0.05", spent)
		}
	})
}
