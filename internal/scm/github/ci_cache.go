package github

import (
	"container/list"
	"sync"
)

// maxLogExcerptCacheEntries bounds the completed-job log excerpt cache.
const maxLogExcerptCacheEntries = 512

type logExcerptKey struct {
	owner       string
	repo        string
	jobID       int64
	maxLogLines int
}

type logExcerptCacheEntry struct {
	key  logExcerptKey
	text string
}

// logExcerptCache is a bounded LRU of failure log excerpts. A completed
// job's log never changes on GitHub, so an excerpt cut from it stays
// valid and later polls can reuse it instead of downloading the log
// again.
type logExcerptCache struct {
	mu       sync.Mutex
	capacity int
	order    *list.List
	items    map[logExcerptKey]*list.Element
}

func newLogExcerptCache(capacity int) *logExcerptCache {
	return &logExcerptCache{
		capacity: capacity,
		order:    list.New(),
		items:    map[logExcerptKey]*list.Element{},
	}
}

func (c *logExcerptCache) get(key logExcerptKey) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.items[key]
	if !ok {
		return "", false
	}
	c.order.MoveToFront(element)
	return element.Value.(logExcerptCacheEntry).text, true
}

func (c *logExcerptCache) put(key logExcerptKey, text string) {
	if c == nil || c.capacity <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.items[key]; ok {
		element.Value = logExcerptCacheEntry{key: key, text: text}
		c.order.MoveToFront(element)
		return
	}
	c.items[key] = c.order.PushFront(logExcerptCacheEntry{key: key, text: text})
	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(logExcerptCacheEntry).key)
	}
}
