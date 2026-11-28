// Provides shared resource pools for the env package.

package internal

import (
	"strings"
	"sync"
)

// ============================================================================
// Shared Strings.Builder Pool
// ============================================================================

// builderPool provides a pool of reusable strings.Builder instances.
// This is shared across multiple packages to reduce allocations for
// string building operations.
var builderPool = sync.Pool{
	New: func() any {
		return new(strings.Builder)
	},
}

// GetBuilder retrieves a strings.Builder from the shared pool.
// Returns a fallback builder if the pool returns an unexpected type.
func GetBuilder() *strings.Builder {
	sb, ok := builderPool.Get().(*strings.Builder)
	if !ok {
		// Fallback: create new builder if pool returns unexpected type
		return new(strings.Builder)
	}
	sb.Reset()
	return sb
}

// PutBuilder returns a strings.Builder to the shared pool.
//
// SCOPE NOTE: strings.Builder.Reset() drops the internal buffer entirely
// (buf = nil), so this pool recycles only the small builder struct header —
// each GetBuilder/Write cycle still allocates a fresh byte buffer on first
// write. Reset is also THE safety mechanism: String() shares the builder's
// buffer (zero copy), so writing to a reused builder would mutate strings
// already handed out — a pooled builder never carries a buffer, so that
// hazard cannot arise. Pooling a reusable buffer instead (e.g. bytes.Buffer)
// would couple reuse to copying out; this pool trades a copy-free contract
// for a per-use buffer allocation.
//
// SECURITY LIMITATION: strings.Builder does not expose its internal buffer,
// so we cannot directly clear the contents before pooling. However, Reset()
// releases the buffer (it is not retained, and any String() result already
// holds the only reference to its bytes). For environments requiring strict
// data clearing, consider not using the pool for sensitive operations.
func PutBuilder(sb *strings.Builder) {
	if sb == nil {
		return
	}
	// Reset drops the buffer reference (allowing GC of the previous string
	// data) and returns the builder struct to its zero state before pooling.
	// Cap() is always 0 after Reset (buf = nil), so no size gate is possible
	// or needed — only the struct header is ever pooled (see SCOPE NOTE).
	sb.Reset()
	builderPool.Put(sb)
}

// ============================================================================
// Byte Slice Pool for Value Parsing
// ============================================================================

// byteSlicePool provides a pool of reusable byte slices for value parsing.
// This reduces allocations when converting byte slices to strings.
var byteSlicePool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, 256)
		return &buf
	},
}

// GetByteSlice retrieves a byte slice from the pool.
// Returns a fallback slice if the pool returns an unexpected type.
func GetByteSlice() *[]byte {
	buf, ok := byteSlicePool.Get().(*[]byte)
	if !ok {
		b := make([]byte, 0, 256)
		return &b
	}
	*buf = (*buf)[:0]
	return buf
}

// PutByteSlice returns a byte slice to the pool.
// Slices with capacity exceeding MaxPooledByteSliceSize are discarded.
//
// SECURITY NOTE: The contents are cleared BEFORE the pooling decision so the
// zeroing happens even when the buffer is discarded — callers can rely on it
// either way, and byte slices may contain parsed environment values. The
// capacity check only decides whether the (now-clean) buffer is reused.
func PutByteSlice(buf *[]byte) {
	if buf == nil {
		return
	}
	// SECURITY: Clear the slice contents before pooling to prevent sensitive
	// data leakage — the full capacity, not just len, so bytes in [len, cap)
	// cannot retain an earlier value a future caller shrank away. This is
	// important for environment variable values which may contain secrets.
	clear((*buf)[:cap(*buf)])
	// Don't pool very large slices
	if cap(*buf) <= MaxPooledByteSliceSize {
		byteSlicePool.Put(buf)
	}
}

// ============================================================================
// Shared pooled-map plumbing (generic)
// ============================================================================

// pooledMapGet returns a map[string]V from p, falling back to a fresh
// capacity-sized map if the pool yields an unexpected type.
func pooledMapGet[V any](p *sync.Pool, capacity int) map[string]V {
	if m, ok := p.Get().(map[string]V); ok {
		return m
	}
	return make(map[string]V, capacity)
}

// pooledMapPut returns m to p after a full clear, gated by the ORIGINAL
// size (captured before clear(), which zeroes len); <= keeps maps at exactly
// maxSize. Oversized maps are discarded but STILL CLEARED — callers can rely
// on the zeroing regardless of the pooling decision (pinned by
// TestKeysToUpperMapPool). clear() (Go 1.21+) guarantees no stale entries —
// including resolved secrets — survive into the next use.
func pooledMapPut[V any](p *sync.Pool, m map[string]V, maxSize int) {
	if m == nil {
		return
	}
	size := len(m)
	clear(m)
	if size <= maxSize {
		p.Put(m)
	}
}

// ============================================================================
// KeysToUpper Map Pool
// ============================================================================

// keysToUpperPool provides a pool of reusable maps for KeysToUpper operations.
// This reduces allocations when converting map keys to uppercase for comparison.
var keysToUpperPool = sync.Pool{
	New: func() any {
		return make(map[string]bool, 64)
	},
}

// getKeysToUpperMap retrieves a map from the pool.
func getKeysToUpperMap() map[string]bool {
	return pooledMapGet[bool](&keysToUpperPool, 64)
}

// putKeysToUpperMap returns a map to the pool after clearing it (size-gated;
// see pooledMapPut).
func putKeysToUpperMap(m map[string]bool) {
	pooledMapPut(&keysToUpperPool, m, MaxPooledMapSize)
}
