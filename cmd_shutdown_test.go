package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"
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
