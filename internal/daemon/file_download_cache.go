package daemon

import (
	"sync"
	"time"
)

// Only completed uploads are reusable. Each RelayLink serves one machine; scope is
// authored by relay and includes the requesting account and machine owner.
// The filename is part of the key because Content-Disposition belongs to the object.
type fileDownloadCache struct {
	mu      sync.Mutex
	entries map[string]*fileDownloadCacheEntry
	now     func() time.Time
}
type fileDownloadCacheEntry struct {
	ready   chan struct{}
	ref     string
	expires time.Time
}

const maxFileDownloadCacheEntries = 512

func (c *fileDownloadCache) upload(key string, force bool, ttl time.Duration, put func() (string, error)) (string, error) {
	if key == "" || ttl <= 0 {
		return put()
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]*fileDownloadCacheEntry)
	}
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	if e := c.entries[key]; e != nil {
		if e.ready != nil {
			ready := e.ready
			c.mu.Unlock()
			<-ready
			return c.upload(key, false, ttl, put)
		}
		if !force && now().Before(e.expires) {
			ref := e.ref
			c.mu.Unlock()
			return ref, nil
		}
		delete(c.entries, key)
	}
	for k, e := range c.entries {
		if e.ready == nil && !now().Before(e.expires) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) >= maxFileDownloadCacheEntries {
		var oldestKey string
		var oldest time.Time
		for k, e := range c.entries {
			if e.ready == nil && (oldestKey == "" || e.expires.Before(oldest)) {
				oldestKey, oldest = k, e.expires
			}
		}
		if oldestKey != "" {
			delete(c.entries, oldestKey)
		} else {
			c.mu.Unlock()
			return put()
		}
	}
	e := &fileDownloadCacheEntry{ready: make(chan struct{})}
	c.entries[key] = e
	c.mu.Unlock()
	ref, err := put()
	c.mu.Lock()
	done := e.ready
	e.ready = nil
	if err != nil {
		delete(c.entries, key)
	} else {
		e.ref = ref
		e.expires = now().Add(ttl)
	}
	close(done)
	c.mu.Unlock()
	return ref, err
}
