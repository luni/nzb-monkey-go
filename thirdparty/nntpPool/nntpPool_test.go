package nntpPool

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestGetCancelledWhileWaiting covers cancellation after Get has started a new
// connection attempt and is waiting for a pooled connection.
func TestGetCancelledWhileWaiting(t *testing.T) {
	pool, err := New(&Config{
		Host:         "127.0.0.1",
		Port:         1,
		User:         "u",
		Pass:         "p",
		MaxConns:     1,
		ConnWaitTime: time.Hour,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := pool.Get(ctx)
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Get returned %v, want context.Canceled", err)
		}
		if pool.(*connectionPool).closed {
			t.Fatal("caller cancellation closed the shared pool")
		}
	case <-time.After(time.Second):
		t.Fatal("Get did not unblock after context cancellation")
	}
}
