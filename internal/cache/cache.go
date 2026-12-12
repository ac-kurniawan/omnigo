package cache

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var (
	ErrNotFound = errors.New("cache: key not found")
	ErrExpired  = errors.New("cache: key expired")
)

type CacheBackend interface {
	Get(ctx context.Context, key string) ([]byte, error)
	Set(ctx context.Context, key string, val []byte, ttl time.Duration) error
	Delete(ctx context.Context, key string) error
	Close() error
}

type item struct {
	key       string
	val       []byte
	expiresAt time.Time
	elem      *list.Element
}

// LRUCache stores immutable response bodies. Set copies the value in and
// Get returns the stored slice directly (no copy): callers must not mutate
// the returned bytes. Ordering is a doubly linked list so Get/Set/Delete
// and eviction are O(1) regardless of capacity.
type LRUCache struct {
	mu       sync.Mutex
	capacity int
	items    map[string]*item
	order    *list.List // front = least recently used; elements hold *item
}

func NewLRUCache(capacity int) *LRUCache {
	if capacity <= 0 {
		capacity = 1000
	}
	return &LRUCache{
		capacity: capacity,
		items:    make(map[string]*item, capacity),
		order:    list.New(),
	}
}

func (c *LRUCache) Get(ctx context.Context, key string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	it, ok := c.items[key]
	if !ok {
		return nil, ErrNotFound
	}

	if time.Now().After(it.expiresAt) {
		c.removeLocked(it)
		return nil, ErrExpired
	}

	c.order.MoveToBack(it.elem)
	return it.val, nil
}

func (c *LRUCache) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if it, ok := c.items[key]; ok {
		copied := make([]byte, len(val))
		copy(copied, val)
		it.val = copied
		it.expiresAt = time.Now().Add(ttl)
		c.order.MoveToBack(it.elem)
		return nil
	}

	for len(c.items) >= c.capacity {
		front := c.order.Front()
		if front == nil {
			break
		}
		c.removeLocked(front.Value.(*item))
	}

	copied := make([]byte, len(val))
	copy(copied, val)
	it := &item{key: key, val: copied, expiresAt: time.Now().Add(ttl)}
	it.elem = c.order.PushBack(it)
	c.items[key] = it
	return nil
}

func (c *LRUCache) Delete(ctx context.Context, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if it, ok := c.items[key]; ok {
		c.removeLocked(it)
	}
	return nil
}

func (c *LRUCache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items = make(map[string]*item, c.capacity)
	c.order.Init()
	return nil
}

func (c *LRUCache) removeLocked(it *item) {
	delete(c.items, it.key)
	c.order.Remove(it.elem)
}

type CanonicalKeyPayload struct {
	TenantID    string          `json:"t"`
	Provider    string          `json:"p"`
	Model       string          `json:"m"`
	Messages    []NormalMessage `json:"msg"`
	Temperature float64         `json:"temp"`
	MaxTokens   int             `json:"max_t,omitempty"`
}

type NormalMessage struct {
	Role    string `json:"r"`
	Content string `json:"c"`
}

func ComputeCacheKey(tenantID, providerName, model string, messages []NormalMessage, temp float64, maxTokens int) (string, error) {
	payload := CanonicalKeyPayload{
		TenantID:    tenantID,
		Provider:    strings.ToLower(strings.TrimSpace(providerName)),
		Model:       strings.ToLower(strings.TrimSpace(model)),
		Messages:    messages,
		Temperature: temp,
		MaxTokens:   maxTokens,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("omnigo:cache:%s:%s", tenantID, hex.EncodeToString(sum[:])), nil
}
