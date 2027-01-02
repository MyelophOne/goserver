package goserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru"
	"golang.org/x/sync/singleflight"
)

type CacheStore interface {
	GetOrSetSWR(ctx context.Context, key string, maxAge time.Duration, generate func(ctx context.Context) ([]byte, error)) ([]byte, error)
	Get(ctx context.Context, key string) (any, bool)
	Set(ctx context.Context, key string, value any, ttl time.Duration) error
	GetOrSet(ctx context.Context, key string, maxAge time.Duration, generate func(ctx context.Context) ([]byte, error)) ([]byte, error)
}

type HybridCache struct {
	group          singleflight.Group
	ctx            context.Context
	memoryCache    *lru.Cache
	cancel         context.CancelFunc
	refreshSlots   chan struct{}
	revalidating   sync.Map
	dataDir        string
	backgroundWg   sync.WaitGroup
	refreshTimeout time.Duration
	memoryMu       sync.Mutex
	backgroundMu   sync.Mutex
}

// CacheOptions configures a HybridCache. Zero values select the documented defaults.
type CacheOptions struct {
	DataDir           string
	MemorySize        int
	MaxRevalidations  int
	RevalidateTimeout time.Duration
}

var ErrCacheClosed = errors.New("cache closed")

func (c *HybridCache) memoryGet(key string) (any, bool) {
	c.memoryMu.Lock()
	defer c.memoryMu.Unlock()
	return c.memoryCache.Get(key)
}

func (c *HybridCache) memoryAdd(key string, value cacheItem) {
	c.memoryMu.Lock()
	defer c.memoryMu.Unlock()
	if c.ctx.Err() != nil {
		return
	}
	c.memoryCache.Add(key, value)
}

func (c *HybridCache) memoryRemove(key string) {
	c.memoryMu.Lock()
	defer c.memoryMu.Unlock()
	c.memoryCache.Remove(key)
}

func (c *HybridCache) memoryKeys() []interface{} {
	c.memoryMu.Lock()
	defer c.memoryMu.Unlock()
	return c.memoryCache.Keys()
}

type cacheItem struct {
	Value      []byte
	Expiration int64
}

func NewCache(memorySize int, dataDir string) *HybridCache {
	c, err := NewCacheWithOptions(CacheOptions{MemorySize: memorySize, DataDir: dataDir})
	if err != nil {
		panic(fmt.Errorf("failed to create cache: %w", err))
	}
	return c
}

func (s *Server) NewCache(options CacheOptions) (*HybridCache, error) {
	c, err := NewCacheWithOptions(options)
	if err != nil {
		return nil, err
	}
	s.workMu.Lock()
	switch {
	case s.stopping:
		err = errors.New("cannot install cache: server is shutting down")
	case s.Cache != nil || s.ownedCache != nil:
		err = errors.New("cannot install cache: server already has a cache")
	default:
		s.Cache = c
		s.ownedCache = c
	}
	s.workMu.Unlock()
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func NewCacheWithOptions(options CacheOptions) (*HybridCache, error) {
	if options.MemorySize <= 0 {
		options.MemorySize = 10000
	}
	if options.MaxRevalidations < 0 || options.RevalidateTimeout < 0 {
		return nil, errors.New("cache refresh limits must not be negative")
	}
	if options.MaxRevalidations == 0 {
		options.MaxRevalidations = 16
	}
	if options.RevalidateTimeout == 0 {
		options.RevalidateTimeout = time.Minute
	}
	memCache, err := lru.New(options.MemorySize)
	if err != nil {
		return nil, err
	}
	if options.DataDir != "" {
		if err := os.MkdirAll(options.DataDir, 0755); err != nil {
			return nil, fmt.Errorf("create cache directory: %w", err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	c := &HybridCache{
		memoryCache:    memCache,
		dataDir:        options.DataDir,
		ctx:            ctx,
		cancel:         cancel,
		refreshSlots:   make(chan struct{}, options.MaxRevalidations),
		refreshTimeout: options.RevalidateTimeout,
	}

	c.backgroundWg.Add(1)
	go guardPanic(nil, "cache memory cleanup", c.startMemoryCleanupLoop)

	if options.DataDir != "" {
		c.backgroundWg.Add(1)
		go guardPanic(nil, "cache disk cleanup", c.startCleanupLoop)
	}

	return c, nil
}

func (c *HybridCache) Close() error {
	c.backgroundMu.Lock()
	c.cancel()
	c.backgroundMu.Unlock()
	c.backgroundWg.Wait()
	c.memoryMu.Lock()
	c.memoryCache.Purge()
	c.memoryMu.Unlock()
	return nil
}

func (c *HybridCache) operationError(ctx context.Context) error {
	if c.ctx.Err() != nil {
		return ErrCacheClosed
	}
	return ctx.Err()
}

func (c *HybridCache) getSafePath(key string) string {
	hash := sha256.Sum256([]byte(key))
	hashStr := hex.EncodeToString(hash[:])
	return filepath.Join(c.dataDir, hashStr[:2], hashStr)
}

func (c *HybridCache) save(key string, data []byte, maxAge time.Duration) {
	expiration := time.Now().Add(maxAge).UnixNano()
	c.memoryAdd(key, cacheItem{Value: data, Expiration: expiration})

	if c.dataDir != "" {
		filePath := c.getSafePath(key)
		dir := filepath.Dir(filePath)
		_ = os.MkdirAll(dir, 0755)

		tmpPath := filePath + ".tmp"
		if err := os.WriteFile(tmpPath, data, 0644); err == nil {
			_ = os.Rename(tmpPath, filePath)
		}
	}
}

func (c *HybridCache) triggerRevalidate(originalCtx context.Context, key string, maxAge time.Duration, generate func(ctx context.Context) ([]byte, error)) {
	c.backgroundMu.Lock()
	defer c.backgroundMu.Unlock()
	if c.ctx.Err() != nil {
		return
	}
	if _, loaded := c.revalidating.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	select {
	case c.refreshSlots <- struct{}{}:
	default:
		c.revalidating.Delete(key)
		return
	}
	c.backgroundWg.Add(1)
	go guardPanic(nil, "cache revalidation", func() {
		defer c.backgroundWg.Done()
		defer func() { <-c.refreshSlots }()
		defer c.revalidating.Delete(key)
		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(originalCtx), c.refreshTimeout)
		defer cancel()
		stop := context.AfterFunc(c.ctx, cancel)
		defer stop()

		_, _, _ = c.group.Do(key, func() (any, error) {
			if err := bgCtx.Err(); err != nil {
				return nil, err
			}
			newData, err := generate(bgCtx)
			if err != nil {
				log.Printf("[SWR Cache] Background update failed for '%s': %v", key, err)
				return nil, err
			}
			if len(newData) > 0 && bgCtx.Err() == nil {
				c.save(key, newData, maxAge)
			}
			return nil, nil
		})
	})
}

func (c *HybridCache) GetOrSetSWR(ctx context.Context, key string, maxAge time.Duration, generate func(ctx context.Context) ([]byte, error)) ([]byte, error) {
	if err := c.operationError(ctx); err != nil {
		return nil, err
	}
	now := time.Now().UnixNano()

	if val, found := c.memoryGet(key); found {
		item := val.(cacheItem)
		if now <= item.Expiration {
			return item.Value, nil
		}
		c.triggerRevalidate(ctx, key, maxAge, generate)
		return item.Value, nil
	}

	if c.dataDir != "" {
		filePath := c.getSafePath(key)
		if info, err := os.Stat(filePath); err == nil {
			if data, readErr := os.ReadFile(filePath); readErr == nil {
				fileExpiration := info.ModTime().Add(maxAge).UnixNano()
				c.memoryAdd(key, cacheItem{Value: data, Expiration: fileExpiration})

				if now <= fileExpiration {
					return data, nil
				}
				c.triggerRevalidate(ctx, key, maxAge, generate)
				return data, nil
			}
		}
	}

	v, err, _ := c.group.Do(key, func() (any, error) {
		if val, found := c.memoryGet(key); found {
			item := val.(cacheItem)
			if now <= item.Expiration {
				return item.Value, nil
			}
		}

		newData, genErr := generate(ctx)
		if genErr != nil {
			return nil, genErr
		}
		if len(newData) == 0 {
			return nil, fmt.Errorf("generator returned empty data")
		}

		c.save(key, newData, maxAge)
		return newData, nil
	})

	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}

func (c *HybridCache) GetOrSet(ctx context.Context, key string, maxAge time.Duration, generate func(ctx context.Context) ([]byte, error)) ([]byte, error) {
	if err := c.operationError(ctx); err != nil {
		return nil, err
	}
	now := time.Now().UnixNano()

	if val, found := c.memoryGet(key); found {
		item := val.(cacheItem)
		if now <= item.Expiration {
			return item.Value, nil
		}
		c.memoryRemove(key)
	}

	if c.dataDir != "" {
		filePath := c.getSafePath(key)
		if info, err := os.Stat(filePath); err == nil {
			if data, readErr := os.ReadFile(filePath); readErr == nil {
				fileExpiration := info.ModTime().Add(maxAge).UnixNano()

				if now <= fileExpiration {
					c.memoryAdd(key, cacheItem{Value: data, Expiration: fileExpiration})
					return data, nil
				}
			}
		}
	}

	v, err, _ := c.group.Do(key, func() (any, error) {
		if val, found := c.memoryGet(key); found {
			item := val.(cacheItem)
			if time.Now().UnixNano() <= item.Expiration {
				return item.Value, nil
			}
			c.memoryRemove(key)
		}
		newData, genErr := generate(ctx)
		if genErr != nil {
			return nil, genErr
		}
		if len(newData) == 0 {
			return nil, fmt.Errorf("generator returned empty data")
		}

		c.save(key, newData, maxAge)
		return newData, nil
	})

	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}

func Fetch[T any](ctx context.Context, store CacheStore, key string, maxAge time.Duration, generate func(ctx context.Context) (T, error)) (T, error) {
	var zero T

	byteGenerator := func(genCtx context.Context) ([]byte, error) {
		result, err := generate(genCtx)
		if err != nil {
			return nil, err
		}
		if b, ok := any(result).([]byte); ok {
			return b, nil
		}
		if s, ok := any(result).(string); ok {
			return []byte(s), nil
		}
		return json.Marshal(result)
	}

	cachedBytes, err := store.GetOrSet(ctx, key, maxAge, byteGenerator)
	if err != nil {
		return zero, err
	}

	if _, isBytes := any(zero).([]byte); isBytes {
		return any(cachedBytes).(T), nil
	}
	if _, isString := any(zero).(string); isString {
		return any(string(cachedBytes)).(T), nil
	}

	var finalResult T
	if err := json.Unmarshal(cachedBytes, &finalResult); err != nil {
		return zero, fmt.Errorf("cache unmarshal error: %w", err)
	}

	return finalResult, nil
}

func (c *HybridCache) startCleanupLoop() {
	defer c.backgroundWg.Done()
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
		}
		maxAgeLimit := 14 * 24 * time.Hour
		now := time.Now()
		_ = filepath.Walk(c.dataDir, func(path string, info os.FileInfo, err error) error {
			if c.ctx.Err() != nil {
				return filepath.SkipAll
			}
			if err != nil || info.IsDir() {
				return nil
			}
			if strings.HasSuffix(path, ".tmp") || now.Sub(info.ModTime()) > maxAgeLimit {
				_ = os.Remove(path)
			}
			return nil
		})
	}
}

func FetchSWR[T any](ctx context.Context, store CacheStore, key string, maxAge time.Duration, generate func(ctx context.Context) (T, error)) (T, error) {
	var zero T

	byteGenerator := func(genCtx context.Context) ([]byte, error) {
		result, err := generate(genCtx)
		if err != nil {
			return nil, err
		}
		if b, ok := any(result).([]byte); ok {
			return b, nil
		}
		if s, ok := any(result).(string); ok {
			return []byte(s), nil
		}
		return json.Marshal(result)
	}

	cachedBytes, err := store.GetOrSetSWR(ctx, key, maxAge, byteGenerator)
	if err != nil {
		return zero, err
	}

	if _, isBytes := any(zero).([]byte); isBytes {
		return any(cachedBytes).(T), nil
	}
	if _, isString := any(zero).(string); isString {
		return any(string(cachedBytes)).(T), nil
	}

	var finalResult T
	if err := json.Unmarshal(cachedBytes, &finalResult); err != nil {
		return zero, fmt.Errorf("cache unmarshal error: %w", err)
	}

	return finalResult, nil
}

func (c *HybridCache) startMemoryCleanupLoop() {
	defer c.backgroundWg.Done()
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
		}
		now := time.Now().UnixNano()

		keys := c.memoryKeys()

		for _, k := range keys {
			if c.ctx.Err() != nil {
				return
			}
			c.memoryMu.Lock()
			if val, ok := c.memoryCache.Peek(k); ok {
				item := val.(cacheItem)
				if now > item.Expiration {
					c.memoryCache.Remove(k)
				}
			}
			c.memoryMu.Unlock()
		}
	}
}

func CacheControlMiddleware(value string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", value)
			next.ServeHTTP(w, r)
		})
	}
}

func (s *Server) SetCache(w http.ResponseWriter, value string) {
	w.Header().Set("Cache-Control", value)
}

func (c *HybridCache) Get(ctx context.Context, key string) (any, bool) {
	if c.operationError(ctx) != nil {
		return nil, false
	}
	now := time.Now().UnixNano()

	if val, found := c.memoryGet(key); found {
		item := val.(cacheItem)
		if now <= item.Expiration {
			return item.Value, true
		}
	}

	if c.dataDir != "" {
		filePath := c.getSafePath(key)
		if data, err := os.ReadFile(filePath); err == nil {
			return data, true
		}
	}

	return nil, false
}

func (c *HybridCache) Set(ctx context.Context, key string, value any, ttl time.Duration) error {
	if err := c.operationError(ctx); err != nil {
		return err
	}
	var data []byte

	switch v := value.(type) {
	case []byte:
		data = v
	case string:
		data = []byte(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		data = b
	}

	c.save(key, data, ttl)
	return nil
}
