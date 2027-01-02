package goserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHybridCacheSWRStartsOneBackgroundRefreshPerKey(t *testing.T) {
	cache := NewCache(16, "")
	t.Cleanup(func() { _ = cache.Close() })
	cache.memoryCache.Add("stale", cacheItem{Value: []byte("old"), Expiration: time.Now().Add(-time.Second).UnixNano()})

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	releaseRefresh := sync.OnceFunc(func() { close(release) })
	defer releaseRefresh()
	generate := func(context.Context) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return []byte("new"), nil
	}

	var group sync.WaitGroup
	for range 64 {
		group.Add(1)
		go func() {
			defer group.Done()
			value, err := cache.GetOrSetSWR(context.Background(), "stale", time.Minute, generate)
			if err != nil || string(value) != "old" {
				t.Errorf("stale value=%q err=%v", value, err)
			}
		}()
	}
	group.Wait()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("background refresh did not start")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("background generator calls=%d, want 1", got)
	}
	releaseRefresh()
}

func TestHybridCacheBoundsRefreshesAndCloseCancelsWork(t *testing.T) {
	cache, err := NewCacheWithOptions(CacheOptions{MemorySize: 64, MaxRevalidations: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	type contextKey struct{}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), contextKey{}, "tenant"))
	defer cancel()
	started := make(chan struct{}, 64)
	checkCancellation := make(chan struct{})
	checked := make(chan struct{}, 64)
	var calls atomic.Int32
	generate := func(ctx context.Context) ([]byte, error) {
		calls.Add(1)
		if ctx.Value(contextKey{}) != "tenant" {
			t.Error("refresh lost context values")
		}
		started <- struct{}{}
		select {
		case <-checkCancellation:
			if ctx.Err() != nil {
				t.Error("request cancellation stopped the background refresh")
			}
			checked <- struct{}{}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	for i := range 64 {
		key := fmt.Sprint(i)
		cache.memoryAdd(key, cacheItem{Value: []byte("old"), Expiration: 1})
		value, err := cache.GetOrSetSWR(ctx, key, time.Minute, generate)
		if err != nil || string(value) != "old" {
			t.Fatalf("stale value=%q, err=%v", value, err)
		}
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("refresh not started")
		}
	}
	cancel()
	close(checkCancellation)
	for range 2 {
		select {
		case <-checked:
		case <-time.After(time.Second):
			t.Fatal("refresh did not survive request cancellation")
		}
	}
	var closed sync.WaitGroup
	for range 8 {
		closed.Add(1)
		go func() { defer closed.Done(); _ = cache.Close() }()
	}
	closed.Wait()
	if calls.Load() != 2 || cache.memoryCache.Len() != 0 {
		t.Fatalf("calls=%d, retained entries=%d", calls.Load(), cache.memoryCache.Len())
	}
	ctx = context.Background()
	if err := cache.Set(ctx, "closed", "value", time.Minute); !errors.Is(err, ErrCacheClosed) {
		t.Fatalf("Set after Close: %v", err)
	}
	if _, ok := cache.Get(ctx, "0"); ok {
		t.Fatal("Get after Close returned a value")
	}
	for _, get := range []func(context.Context, string, time.Duration, func(context.Context) ([]byte, error)) ([]byte, error){cache.GetOrSet, cache.GetOrSetSWR} {
		if _, err := get(ctx, "closed", time.Minute, generate); !errors.Is(err, ErrCacheClosed) {
			t.Fatalf("read after Close: %v", err)
		}
	}
}

func TestHybridCacheRefreshDeadline(t *testing.T) {
	cache, err := NewCacheWithOptions(CacheOptions{RevalidateTimeout: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cache.Close() }()
	cache.memoryAdd("key", cacheItem{Value: []byte("old"), Expiration: 1})
	result := make(chan error, 1)
	_, err = cache.GetOrSetSWR(context.Background(), "key", time.Minute, func(ctx context.Context) ([]byte, error) {
		<-ctx.Done()
		result <- ctx.Err()
		return []byte("late"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("refresh deadline: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("refresh context did not expire")
	}
}

func TestHybridCacheOptionsErrors(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, options := range []CacheOptions{{MaxRevalidations: -1}, {RevalidateTimeout: -1}, {DataDir: file}} {
		cache, err := NewCacheWithOptions(options)
		if err == nil {
			_ = cache.Close()
			t.Fatalf("accepted invalid options: %+v", options)
		}
	}
}

func TestHybridCacheCloseStopsDiskCleanup(t *testing.T) {
	cache := NewCache(16, t.TempDir())
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
}
