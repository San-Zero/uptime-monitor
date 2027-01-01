package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestServeFinishesRunningRequestsBeforeStopping(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusNoContent)
	})

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	stopped := make(chan error, 1)
	go func() { stopped <- serve(ctx, listener, handler) }()

	type result struct {
		status int
		err    error
	}
	response := make(chan result, 1)
	go func() {
		client := &http.Client{Timeout: 5 * time.Second}
		res, err := client.Get("http://" + listener.Addr().String())
		if err != nil {
			response <- result{err: err}
			return
		}
		res.Body.Close()
		response <- result{status: res.StatusCode}
	}()

	select {
	case <-started:
	case r := <-response:
		t.Fatalf("the request ended before reaching the handler: %+v", r)
	}
	stop()

	select {
	case err := <-stopped:
		t.Fatalf("serve returned while a request was still running: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	if r := <-response; r.err != nil || r.status != http.StatusNoContent {
		t.Errorf("got status %d and error %v, want 204 and no error", r.status, r.err)
	}
	if err := <-stopped; err != nil {
		t.Errorf("serve returned %v, want nil", err)
	}
}

func TestServeReportsAListenerFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener.Close()

	if err := serve(t.Context(), listener, http.NewServeMux()); err == nil {
		t.Error("serve returned nil, want an error")
	}
}

func TestServeRefusesLargeHeaders(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- serve(ctx, listener, http.NotFoundHandler()) }()
	defer func() {
		stop()
		if err := <-stopped; err != nil {
			t.Error(err)
		}
	}()

	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	res, err := client.Get("http://" + listener.Addr().String() + "/" + strings.Repeat("a", 32<<10))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("got status %d, want 431", res.StatusCode)
	}
}

// synctest gives the test a fake clock: it jumps ahead when every goroutine waits.
func TestCleanUpRunsAtOnceThenEveryHourEvenAfterAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		var runs atomic.Int32 // two goroutines use it
		done := make(chan struct{})
		go func() {
			defer close(done)
			cleanUp(ctx, slog.New(slog.DiscardHandler), func(context.Context) (int64, error) {
				runs.Add(1)
				return 0, errors.New("the database is down")
			})
		}()

		synctest.Wait()
		if n := runs.Load(); n != 1 {
			t.Errorf("got %d runs at the start, want 1", n)
		}
		time.Sleep(2*time.Hour + time.Minute)
		synctest.Wait()
		if n := runs.Load(); n != 3 {
			t.Errorf("got %d runs after two hours, want 3", n)
		}
		stop()
		<-done
	})
}
