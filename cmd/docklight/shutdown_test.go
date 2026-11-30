package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestShutdownUIWaitsForWorkerPersistence(t *testing.T) {
	a := newTestApp(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var workers sync.WaitGroup
	ready := make(chan struct{}, 2)
	release := make(chan struct{}, 2)
	saved := make(chan error, 2)
	for i := range 2 {
		workers.Go(func() {
			<-ctx.Done()
			ready <- struct{}{}
			<-release
			_, err := a.db.Exec(`INSERT INTO maintenance(key,value) VALUES(?,?)`, "shutdown-worker-"+string(rune('0'+i)), "saved")
			saved <- err
		})
	}
	t.Cleanup(func() { close(release); workers.Wait() })
	cancel()
	<-ready
	<-ready
	server := &http.Server{}
	stopping := make(chan struct{})
	server.RegisterOnShutdown(func() { close(stopping) })
	budget, done := context.WithTimeout(context.Background(), 3*time.Second)
	defer done()
	finished := make(chan error, 1)
	go func() { finished <- shutdownUI(budget, server, &workers) }()
	<-stopping
	select {
	case err := <-finished:
		t.Fatal("shutdown returned before workers saved", err)
	default:
	}
	for range 2 {
		select {
		case err := <-finished:
			t.Fatal("shutdown returned while a worker was still saving", err)
		default:
		}
		release <- struct{}{}
		if err := <-saved; err != nil {
			t.Fatal("worker could not save before shutdown", err)
		}
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	var count int
	if err := a.db.QueryRow(`SELECT count(*) FROM maintenance WHERE key LIKE 'shutdown-worker-%'`).Scan(&count); err != nil || count != 2 {
		t.Fatal("worker state missing", err)
	}
}

func TestShutdownUIBoundsHungWorker(t *testing.T) {
	var workers sync.WaitGroup
	release := make(chan struct{})
	workers.Go(func() { <-release })
	defer func() { close(release); workers.Wait() }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := shutdownUI(ctx, &http.Server{}, &workers); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("hung worker not reported", err)
	}
}

func TestShutdownUIBoundsActiveRequest(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done() }))
	defer server.Close()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		response, err := http.Get(server.URL)
		if err == nil {
			response.Body.Close()
		}
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := shutdownUI(ctx, server.Config, &sync.WaitGroup{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("active-request timeout not reported", err)
	}
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("timed-out HTTP request not closed")
	}
}
