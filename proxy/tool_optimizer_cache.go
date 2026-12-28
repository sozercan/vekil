package proxy

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"slices"
	"sync"
	"time"
)

const (
	maxToolOutputReductionCacheBytes   = 16 << 20
	toolOutputReductionCacheEntryBytes = 256
	toolOutputReductionRetryDelay      = 5 * time.Minute
	toolOutputReductionStallPause      = 30 * time.Second
)

type toolOutputReductionKey [sha256.Size]byte

type toolOutputReductionEntry struct {
	key     toolOutputReductionKey
	result  ToolOutputReduceResult
	retryAt time.Time
}

type toolOutputReductionCache struct {
	mu          sync.Mutex
	entries     map[toolOutputReductionKey]*list.Element
	order       list.List
	bytes       int
	running     map[toolOutputReductionKey]chan struct{}
	pausedUntil time.Time
}

func newToolOutputReductionKey(req ToolOutputReduceRequest) toolOutputReductionKey {
	digest := sha256.New()
	var buf [4096]byte
	writeField := func(field string) {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(field)))
		_, _ = digest.Write(buf[:8])
		for len(field) > 0 {
			n := copy(buf[:], field)
			_, _ = digest.Write(buf[:n])
			field = field[n:]
		}
	}
	for _, field := range []string{req.ToolName, req.CallID, req.Command, req.FilterHint, req.Output} {
		writeField(field)
	}
	for _, name := range slices.Sorted(maps.Keys(req.Metadata)) {
		writeField(name)
		writeField(req.Metadata[name])
	}
	var key toolOutputReductionKey
	digest.Sum(key[:0])
	return key
}

func (c *toolOutputReductionCache) reduce(
	ctx context.Context, key toolOutputReductionKey,
	run func() (ToolOutputReduceResult, toolOptimizerOutcome),
) ToolOutputReduceResult {
	for {
		c.mu.Lock()
		now := time.Now()
		if result, ok := c.lookupLocked(key, now); ok {
			c.mu.Unlock()
			return result
		}
		if now.Before(c.pausedUntil) {
			c.mu.Unlock()
			return ToolOutputReduceResult{}
		}
		running, ok := c.running[key]
		if !ok {
			if c.running == nil {
				c.running = make(map[toolOutputReductionKey]chan struct{})
			}
			done := make(chan struct{})
			c.running[key] = done
			c.mu.Unlock()
			return c.runAndStore(key, done, run)
		}
		c.mu.Unlock()
		select {
		case <-running:
		case <-ctx.Done():
			return ToolOutputReduceResult{}
		}
	}
}

func (c *toolOutputReductionCache) runAndStore(
	key toolOutputReductionKey, done chan struct{},
	run func() (ToolOutputReduceResult, toolOptimizerOutcome),
) (result ToolOutputReduceResult) {
	outcome := toolOptimizersInterrupted
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.running, key)
		close(done)
		now := time.Now()
		switch outcome {
		case toolOptimizersCompleted:
			c.storeLocked(toolOutputReductionEntry{key: key, result: result})
		case toolOptimizersStalled:
			c.pausedUntil = now.Add(toolOutputReductionStallPause)
			fallthrough
		case toolOptimizersFailed:
			c.storeLocked(toolOutputReductionEntry{key: key, retryAt: now.Add(toolOutputReductionRetryDelay)})
		}
	}()
	result, outcome = run()
	return result
}

func (c *toolOutputReductionCache) lookupLocked(key toolOutputReductionKey, now time.Time) (ToolOutputReduceResult, bool) {
	element, ok := c.entries[key]
	if !ok {
		return ToolOutputReduceResult{}, false
	}
	entry := element.Value.(*toolOutputReductionEntry)
	if !entry.retryAt.IsZero() && !now.Before(entry.retryAt) {
		c.removeLocked(element)
		return ToolOutputReduceResult{}, false
	}
	c.order.MoveToBack(element)
	return entry.result, true
}

func (c *toolOutputReductionCache) storeLocked(entry toolOutputReductionEntry) {
	entry.result.Reason = ""
	if entry.cost() > maxToolOutputReductionCacheBytes {
		return
	}
	if c.entries == nil {
		c.entries = make(map[toolOutputReductionKey]*list.Element)
	}
	c.entries[entry.key] = c.order.PushBack(&entry)
	c.bytes += entry.cost()
	for c.bytes > maxToolOutputReductionCacheBytes {
		c.removeLocked(c.order.Front())
	}
}

func (c *toolOutputReductionCache) removeLocked(element *list.Element) {
	entry := c.order.Remove(element).(*toolOutputReductionEntry)
	delete(c.entries, entry.key)
	c.bytes -= entry.cost()
}

func (e *toolOutputReductionEntry) cost() int {
	return toolOutputReductionCacheEntryBytes + len(e.result.Output)
}
