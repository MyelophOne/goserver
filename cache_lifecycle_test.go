package goserver

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestServerOwnedCacheClosesBeforeDependencies(t *testing.T) {
	s := &Server{}
	cache, err := s.NewCache(CacheOptions{MemorySize: 16})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	if s.Cache != cache {
		t.Fatal("server cache was not installed")
	}
	cache.memoryAdd("stale", cacheItem{Value: []byte("old"), Expiration: 1})
	started := make(chan struct{})
	var dependenciesClosed, refreshFinished atomic.Bool
	_, err = cache.GetOrSetSWR(context.Background(), "stale", time.Minute, func(ctx context.Context) ([]byte, error) {
		close(started)
		<-ctx.Done()
		if dependenciesClosed.Load() {
			t.Error("dependencies closed while cache refresh was running")
		}
		refreshFinished.Store(true)
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("refresh did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.shutdown(ctx, &http.Server{}, func() {
		if !refreshFinished.Load() {
			t.Error("cache refresh did not drain before shutdown hook")
		}
		dependenciesClosed.Store(true)
	}); err != nil {
		t.Fatal(err)
	}
	if !dependenciesClosed.Load() {
		t.Fatal("shutdown hook did not run")
	}
	if err := cache.Set(context.Background(), "key", "value", time.Minute); !errors.Is(err, ErrCacheClosed) {
		t.Fatalf("cache was not closed: %v", err)
	}
}

func TestServerShutdownLeavesSharedCacheOpen(t *testing.T) {
	shared := NewCache(16, "")
	defer func() {
		if err := shared.Close(); err != nil {
			t.Errorf("close shared cache: %v", err)
		}
	}()
	one, two := &Server{Cache: shared}, &Server{Cache: shared}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := one.shutdown(ctx, &http.Server{}, func() {}); err != nil {
		t.Fatal(err)
	}
	if err := two.Cache.Set(ctx, "key", "value", time.Minute); err != nil {
		t.Fatalf("another server lost its shared cache: %v", err)
	}
}

func TestServerNewCacheRejectsReplacementAndShutdown(t *testing.T) {
	s := &Server{}
	cache, err := s.NewCache(CacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cache.Close() }()
	for _, server := range []*Server{s, {Cache: cache}, {stopping: true}} {
		previous := server.Cache
		if other, err := server.NewCache(CacheOptions{}); err == nil {
			_ = other.Close()
			t.Fatal("accepted replacement or installation during shutdown")
		}
		if server.Cache != previous {
			t.Fatal("failed installation changed the server cache")
		}
	}
	empty := &Server{}
	if _, err := empty.NewCache(CacheOptions{MaxRevalidations: -1}); err == nil || empty.Cache != nil {
		t.Fatal("invalid options installed a cache")
	}
}

func TestServerOwnedCacheWaitsForOutstandingWork(t *testing.T) {
	s := &Server{}
	cache, err := s.NewCache(CacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cache.Close() }()
	if !s.beginWork() {
		t.Fatal("work was not admitted")
	}
	finished := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = s.shutdown(ctx, &http.Server{}, func() { close(finished) })
	writeErr := cache.Set(context.Background(), "key", "value", time.Minute)
	s.backgroundWg.Done()
	if !errors.Is(err, context.Canceled) || writeErr != nil {
		t.Fatalf("shutdown=%v, cache during outstanding work=%v", err, writeErr)
	}
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("deferred cleanup did not finish")
	}
	if err := cache.Set(context.Background(), "key", "value", time.Minute); !errors.Is(err, ErrCacheClosed) {
		t.Fatalf("cache remained open after work drained: %v", err)
	}
}
