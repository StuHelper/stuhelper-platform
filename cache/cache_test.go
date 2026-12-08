package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadThroughCoalescesAndInvalidatesInFlight(t *testing.T) {
	c := New[string, int](8, time.Minute)
	entered, release := make(chan struct{}), make(chan struct{})
	var loads atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			got, err := c.Get(t.Context(), "shared", func(context.Context) (int, error) {
				if loads.Add(1) == 1 {
					close(entered)
				}
				<-release
				return 1, nil
			})
			if err != nil || got != 1 {
				t.Error(got, err)
			}
		})
	}
	<-entered
	close(release)
	wg.Wait()
	if loads.Load() != 1 {
		t.Fatal("duplicate loads", loads.Load())
	}
	c.InvalidatePrefix("sha", func(key string) string { return key })
	entered, release = make(chan struct{}), make(chan struct{})
	wg.Go(func() {
		_, _ = c.Get(t.Context(), "shared", func(context.Context) (int, error) {
			close(entered)
			<-release
			return 2, nil
		})
	})
	<-entered
	c.InvalidateFunc(func(key string) bool { return key == "shared" })
	got, err := c.Get(t.Context(), "shared", func(context.Context) (int, error) { return 3, nil })
	close(release)
	wg.Wait()
	if err != nil || got != 3 {
		t.Fatal(got, err)
	}
	got, err = c.Get(t.Context(), "shared", func(context.Context) (int, error) { return 0, errors.New("unexpected load") })
	if err != nil || got != 3 {
		t.Fatal(got, err)
	}
}

func TestReadThroughFirstCallerCancelDoesNotAbortPeer(t *testing.T) {
	c := New[string, int](8, time.Minute)
	entered, release := make(chan struct{}), make(chan struct{})
	firstCtx, cancelFirst := context.WithCancel(t.Context())
	firstErr := make(chan error, 1)
	go func() {
		_, err := c.Get(firstCtx, "key", func(ctx context.Context) (int, error) {
			close(entered)
			select {
			case <-release:
				return 42, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		})
		firstErr <- err
	}()
	<-entered

	secondRes := make(chan struct {
		val int
		err error
	}, 1)
	go func() {
		v, err := c.Get(t.Context(), "key", func(context.Context) (int, error) {
			return 0, errors.New("unexpected second loader")
		})
		secondRes <- struct {
			val int
			err error
		}{v, err}
	}()
	time.Sleep(20 * time.Millisecond)
	cancelFirst()
	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("first caller expected context.Canceled, got %v", err)
	}
	close(release)
	res := <-secondRes
	if res.err != nil || res.val != 42 {
		t.Fatalf("second caller failed after first canceled: val=%d err=%v", res.val, res.err)
	}
}
