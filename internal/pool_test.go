package internal

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// poisonPool puts four foreign objects into p so that a subsequent Get
// observes a wrong-typed victim regardless of which pooled entry is served.
func poisonPool(p *sync.Pool) {
	for i := 0; i < 4; i++ {
		p.Put(new(int))
	}
}

// ============================================================================
// Builder Pool Tests
// ============================================================================

func TestPutBuilder_LargeBuilder(t *testing.T) {
	// Reset() drops the buffer (buf = nil), so PutBuilder pools the struct
	// header unconditionally — Cap() is always 0 after Reset and the old
	// size gate could never trigger. This pins that a builder that once
	// held large data is still poolable and comes back empty.
	sb := GetBuilder()
	largeData := strings.Repeat("x", 16*1024+1) // larger than any builder gate ever was
	sb.WriteString(largeData)
	if sb.Len() == 0 {
		t.Fatal("sanity: builder should hold the large data before Put")
	}

	PutBuilder(sb)

	sb2 := GetBuilder()
	if sb2 == nil {
		t.Fatal("GetBuilder() returned nil after pooling large-data builder")
	}
	if sb2.Len() != 0 {
		t.Errorf("reused builder length = %d, want 0 (Reset drops the buffer)", sb2.Len())
	}
	if sb2.Cap() != 0 {
		t.Errorf("reused builder Cap() = %d, want 0 (Reset drops the buffer)", sb2.Cap())
	}
}

// ============================================================================
// Shared Pool Lifecycle Contract
// ============================================================================

// poolSpec adapts one pool accessor pair to the shared lifecycle contract
// exercised by TestPoolLifecycle: every pool must hand out reset, usable
// values, tolerate nil and duplicate Puts, and fall back to a fresh value on
// a poisoned (wrong-typed) entry.
type poolSpec struct {
	name      string
	get       func() any
	put       func(any) // accepts nilValue; must tolerate nil and double Puts
	nilValue  any       // typed nil the pool's Put treats as a no-op
	fill      func(any) // write observable content into the handle
	holdsData func(any) bool
	empty     func(any) bool
	pool      *sync.Pool // concrete pool, poisoned by the fallback row
	// getSpec, when set, asserts pool-specific floor guarantees on a fresh
	// Get (e.g. GetByteSlice's minimum capacity).
	getSpec func(*testing.T, any)
	// putClears, when set, pins pool-specific in-place clearing semantics on
	// Put (e.g. PutByteSlice's SECURITY zeroing).
	putClears func(*testing.T, any)
}

func TestPoolLifecycle(t *testing.T) {
	specs := []poolSpec{
		{
			name:      "builder pool",
			get:       func() any { return GetBuilder() },
			put:       func(v any) { PutBuilder(v.(*strings.Builder)) },
			nilValue:  (*strings.Builder)(nil),
			fill:      func(v any) { _, _ = v.(*strings.Builder).WriteString("data") }, // builder writes cannot fail
			holdsData: func(v any) bool { return v.(*strings.Builder).Len() != 0 },
			empty:     func(v any) bool { return v.(*strings.Builder).Len() == 0 },
			pool:      &builderPool,
		},
		{
			name:      "byte slice pool",
			get:       func() any { return GetByteSlice() },
			put:       func(v any) { PutByteSlice(v.(*[]byte)) },
			nilValue:  (*[]byte)(nil),
			fill:      func(v any) { *v.(*[]byte) = append(*v.(*[]byte), "data"...) },
			holdsData: func(v any) bool { return len(*v.(*[]byte)) != 0 },
			empty:     func(v any) bool { return len(*v.(*[]byte)) == 0 },
			pool:      &byteSlicePool,
			getSpec: func(t *testing.T, v any) {
				buf := v.(*[]byte)
				if len(*buf) != 0 {
					t.Errorf("slice length = %d, want 0", len(*buf))
				}
				if cap(*buf) < 256 {
					t.Errorf("slice capacity = %d, want at least 256", cap(*buf))
				}
			},
			putClears: func(t *testing.T, v any) {
				// SECURITY: PutByteSlice zeroes the caller's buffer (pool.go),
				// so secrets cannot persist in pooled storage.
				for i, c := range *v.(*[]byte) {
					if c != 0 {
						t.Errorf("byte %d = %#x after PutByteSlice, want 0", i, c)
					}
				}
			},
		},
		{
			name:      "keys-to-upper map pool",
			get:       func() any { return getKeysToUpperMap() },
			put:       func(v any) { putKeysToUpperMap(v.(map[string]bool)) },
			nilValue:  map[string]bool(nil),
			fill:      func(v any) { v.(map[string]bool)["IE_DATA"] = true },
			holdsData: func(v any) bool { return len(v.(map[string]bool)) != 0 },
			empty:     func(v any) bool { return len(v.(map[string]bool)) == 0 },
			pool:      &keysToUpperPool,
			putClears: func(t *testing.T, v any) {
				if got := len(v.(map[string]bool)); got != 0 {
					t.Errorf("len(map) = %d after put, want 0 (cleared before pooling)", got)
				}
			},
		},
		{
			name:      "lexer buffer pool",
			get:       func() any { return getLexerBuffer() },
			put:       func(v any) { putLexerBuffer(v.(*bytes.Buffer)) },
			nilValue:  (*bytes.Buffer)(nil),
			fill:      func(v any) { _, _ = v.(*bytes.Buffer).WriteString("data") }, // buffer writes cannot fail
			holdsData: func(v any) bool { return v.(*bytes.Buffer).Len() != 0 },
			empty:     func(v any) bool { return v.(*bytes.Buffer).Len() == 0 },
			pool:      &lexerBufferPool,
		},
	}

	for _, spec := range specs {
		spec := spec
		t.Run(spec.name, func(t *testing.T) {
			t.Run("get returns a reset usable value", func(t *testing.T) {
				v := spec.get()
				if v == nil {
					t.Fatal("get() returned nil")
				}
				if !spec.empty(v) {
					t.Error("fresh value is not reset")
				}
				if spec.getSpec != nil {
					spec.getSpec(t, v)
				}
				spec.fill(v)
				if !spec.holdsData(v) {
					t.Error("fill made no observable change")
				}
				spec.put(v)
			})

			t.Run("reuse cycle keeps values usable and reset", func(t *testing.T) {
				for i := 0; i < 10; i++ {
					v := spec.get()
					spec.fill(v)
					if !spec.holdsData(v) {
						t.Fatalf("cycle %d: fill made no observable change", i)
					}
					spec.put(v)
				}
				v := spec.get()
				if !spec.empty(v) {
					t.Error("value from the pool after reuse is not reset")
				}
				spec.put(v)
			})

			t.Run("put nil is a no-op and get still returns a fresh value", func(t *testing.T) {
				spec.put(spec.nilValue)
				v := spec.get()
				if v == nil || !spec.empty(v) {
					t.Error("get() after put(nil) did not return a fresh reset value")
				}
				spec.put(v)
			})

			t.Run("double put does not corrupt the pool", func(t *testing.T) {
				v := spec.get()
				spec.fill(v)
				spec.put(v)
				spec.put(v) // second consecutive return must not panic
				// Consume BOTH copies the double Put leaves (private slot + shared list) and return only one;
				// re-returning two copies duplicates the pointer, and a later concurrent Get could hand it to
				// two goroutines — see the drain rationale on TestLexerBufferPool_NoLeakOnMultipleReturns.
				first := spec.get()
				second := spec.get()
				if first == nil || !spec.empty(first) {
					t.Error("get() after double put did not return a fresh reset value")
				}
				if second == nil || !spec.empty(second) {
					t.Error("second get() after double put did not return a fresh reset value")
				}
				spec.put(first)
			})

			t.Run("poisoned pool entry falls back to a fresh value", func(t *testing.T) {
				// Drain the P-local slot first so the poison below is what Get
				// observes: a leftover legal value in the private slot would be
				// served instead and the fallback would never run.
				held := spec.get()
				// The pool is any-typed; a wrong-typed entry must hit the
				// defensive type assertion instead of panicking.
				poisonPool(spec.pool)
				v := spec.get()
				if v == nil || !spec.empty(v) {
					t.Fatal("get() on a poisoned pool did not return a fresh reset value")
				}
				spec.fill(v)
				if !spec.holdsData(v) {
					t.Error("fallback value is not usable")
				}
				spec.put(v)
				spec.put(held)
			})
		})

		if spec.putClears != nil {
			t.Run(spec.name+" put clears the value in place", func(t *testing.T) {
				v := spec.get()
				spec.fill(v)
				spec.put(v)
				spec.putClears(t, v)
			})
		}
	}
}

// ============================================================================
// Shared Pool Capacity-Gate Contract
// ============================================================================

// poolGateCase pins one pool's inclusive capacity gate: a handle strictly
// above the gate is provably discarded, while one exactly at the gate stays
// pool-eligible (the put gates in pool.go and yaml_lexer.go).
type poolGateCase struct {
	name string
	// above/atGate build a handle beyond and exactly at the gate.
	above  func(t *testing.T) any
	atGate func(t *testing.T) any
	get    func() any
	put    func(any)
	// proveDiscarded shows the oversized handle cannot come back from Get.
	proveDiscarded func(t *testing.T, got, above any)
	// proveAt asserts the at-gate handle survives the round trip intact.
	proveAt func(t *testing.T, got, orig any)
}

func TestPoolCapacityGate(t *testing.T) {
	cases := []poolGateCase{
		{
			name: "byte slice pool gate is MaxPooledByteSliceSize inclusive",
			above: func(t *testing.T) any {
				oversized := make([]byte, 0, MaxPooledByteSliceSize+1)
				return &oversized
			},
			atGate: func(t *testing.T) any {
				at := make([]byte, 0, MaxPooledByteSliceSize)
				return &at
			},
			get: func() any { return GetByteSlice() },
			put: func(v any) { PutByteSlice(v.(*[]byte)) },
			proveDiscarded: func(t *testing.T, got, above any) {
				if got.(*[]byte) == above.(*[]byte) {
					t.Fatalf("PutByteSlice pooled a %d-cap buffer; the gate must discard anything above %d",
						cap(*above.(*[]byte)), MaxPooledByteSliceSize)
				}
				if cap(*got.(*[]byte)) > MaxPooledByteSliceSize {
					t.Errorf("GetByteSlice() capacity = %d, want <= %d", cap(*got.(*[]byte)), MaxPooledByteSliceSize)
				}
			},
			proveAt: func(t *testing.T, got, orig any) {
				buf := got.(*[]byte)
				if len(*buf) != 0 {
					t.Errorf("pooled slice length = %d, want 0", len(*buf))
				}
				// sync.Pool does not guarantee handing back the most recent
				// Put, so identity is asserted opportunistically: when this
				// exact buffer does come back, it proves the inclusive gate
				// let it through intact.
				if got == orig && cap(*buf) != MaxPooledByteSliceSize {
					t.Errorf("at-gate buffer came back with capacity = %d, want %d", cap(*buf), MaxPooledByteSliceSize)
				}
			},
		},
		{
			name: "keys-to-upper map pool gate is MaxPooledMapSize inclusive",
			above: func(t *testing.T) any {
				m := make(map[string]bool)
				for i := 0; i < MaxPooledMapSize+1; i++ {
					m[fmt.Sprintf("IE_BIG_%d", i)] = true
				}
				return m
			},
			atGate: func(t *testing.T) any {
				m := make(map[string]bool)
				for i := 0; i < MaxPooledMapSize; i++ {
					m[fmt.Sprintf("IE_AT_%d", i)] = true
				}
				return m
			},
			get: func() any { return getKeysToUpperMap() },
			put: func(v any) { putKeysToUpperMap(v.(map[string]bool)) },
			proveDiscarded: func(t *testing.T, got, above any) {
				// The gate is checked before clear: an oversized map is still
				// emptied for the caller.
				if got0 := len(above.(map[string]bool)); got0 != 0 {
					t.Errorf("len(map) = %d after put, want 0 (cleared even when discarded)", got0)
				}
				// Discard is observable via aliasing: had the oversized map
				// been pooled, a subsequent Get could hand back that very map,
				// making writes through it visible in the oversized map.
				got.(map[string]bool)["IE_ALIAS_PROBE"] = true
				if _, aliased := above.(map[string]bool)["IE_ALIAS_PROBE"]; aliased {
					t.Errorf("map with %d entries (limit %d) was pooled; the gate must discard it",
						MaxPooledMapSize+1, MaxPooledMapSize)
				}
			},
			proveAt: func(t *testing.T, got, orig any) {
				next := got.(map[string]bool)
				if len(next) != 0 {
					t.Errorf("len(next) = %d after Get, want 0", len(next))
				}
				if _, leaked := next["IE_AT_0"]; leaked {
					t.Error("stale entry leaked into the next map from the pool")
				}
			},
		},
		{
			name: "lexer buffer pool gate is 4096 inclusive",
			above: func(t *testing.T) any {
				buf := bytes.NewBuffer(make([]byte, 4097)) // len = cap = 4097
				if buf.Len() != 4097 {
					t.Fatalf("sanity: buffer length = %d, want 4097", buf.Len())
				}
				return buf
			},
			atGate: func(t *testing.T) any {
				// Buffers are built with an exact capacity via bytes.NewBuffer
				// because growing through Write does not land on the gate
				// value exactly.
				buf := bytes.NewBuffer(make([]byte, 0, 4096)) // cap = 4096, len = 0
				if buf.Cap() != 4096 {
					t.Fatalf("sanity: buffer Cap = %d, want 4096", buf.Cap())
				}
				return buf
			},
			get: func() any { return getLexerBuffer() },
			put: func(v any) { putLexerBuffer(v.(*bytes.Buffer)) },
			proveDiscarded: func(t *testing.T, got, above any) {
				if got.(*bytes.Buffer) == above.(*bytes.Buffer) {
					t.Fatal("putLexerBuffer pooled a 4097-cap buffer; the gate must discard anything above 4096")
				}
			},
			proveAt: func(t *testing.T, got, orig any) {
				buf := got.(*bytes.Buffer)
				if buf.Len() != 0 {
					t.Errorf("pooled buffer length = %d, want 0", buf.Len())
				}
				if got == orig && buf.Cap() != 4096 {
					t.Errorf("at-gate buffer came back with Cap = %d, want 4096", buf.Cap())
				}
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Run("capacity above the gate is discarded", func(t *testing.T) {
				above := tc.above(t)
				tc.put(above)
				got := tc.get()
				if got == nil {
					t.Fatal("get() returned nil after discarding an oversized value")
				}
				tc.proveDiscarded(t, got, above)
				tc.put(got)
			})

			t.Run("capacity exactly at the gate stays pool-eligible", func(t *testing.T) {
				orig := tc.atGate(t)
				tc.put(orig) // gate is inclusive: no panic, no discard
				got := tc.get()
				if got == nil {
					t.Fatal("get() returned nil after pooling an at-gate value")
				}
				tc.proveAt(t, got, orig)
				tc.put(got)
			})
		})
	}
}

// ============================================================================
// Lexer Buffer Pool: Ordering-Sensitive Tests
// ============================================================================

func TestLexerBufferPool_ConcurrentAccess(t *testing.T) {
	// Test concurrent access to the lexer buffer pool
	done := make(chan bool, 100)

	for i := 0; i < 100; i++ {
		go func() {
			for j := 0; j < 10; j++ {
				buf := getLexerBuffer()
				buf.WriteString("concurrent test")
				putLexerBuffer(buf)
			}
			done <- true
		}()
	}

	// Wait for all goroutines
	for i := 0; i < 100; i++ {
		<-done
	}
}

// TestLexerBufferPool_NoLeakOnMultipleReturns pins that returning the same
// buffer several times does not corrupt the pool. It MUST stay ordered after
// TestLexerBufferPool_ConcurrentAccess (and all other pool consumers): a
// double Put leaves duplicate pointers in the pool, and a later concurrent
// Get could hand the same buffer to two goroutines — a data race by test
// construction, not a library defect. No concurrent lexer-pool test may be
// added after this one.
func TestLexerBufferPool_NoLeakOnMultipleReturns(t *testing.T) {
	buf := getLexerBuffer()
	buf.WriteString("test1")

	// Returning the same buffer multiple times (should be safe).
	putLexerBuffer(buf)
	putLexerBuffer(buf) // Second return should be safe
	putLexerBuffer(buf)

	// Drain the duplicated entries WITHOUT returning them, so later
	// (serial) pool consumers can never observe a duplicate pointer either.
	for i := 0; i < 3; i++ {
		_ = getLexerBuffer()
	}

	// Get a new buffer - should work fine
	buf2 := getLexerBuffer()
	if buf2 == nil {
		t.Error("getLexerBuffer() returned nil after multiple returns")
	}
	buf2.WriteString("test2")
	putLexerBuffer(buf2)
}
