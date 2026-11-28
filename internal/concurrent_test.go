package internal

import (
	"sync"
	"sync/atomic"
	"testing"
)

// runConcurrent runs fn on workers goroutines, iterations times each, and
// waits for completion — the shared scaffolding of this file's single-role
// stress tests (the mixed-role tests inline their own WaitGroups).
func runConcurrent(workers, iterations int, fn func(j int)) {
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for j := range iterations {
				fn(j)
			}
		})
	}
	wg.Wait()
}

// ============================================================================
// Concurrent Access Tests for InternKeyBytes
// ============================================================================

func TestInternKeyBytes_ConcurrentAccess(t *testing.T) {
	runConcurrent(10, 1000, func(j int) {
		key := "TEST_KEY_" + string(rune('A'+j%26))
		if result := InternKeyBytes([]byte(key)); result != key {
			t.Errorf("InternKeyBytes(%q) = %q, want %q", key, result, key)
		}
	})
}

func TestInternKeyBytes_ConcurrentWithClear(t *testing.T) {
	for range 10 {
		ClearInternCache()

		var wg sync.WaitGroup
		iterations := 100
		cleared := int64(0)

		// Interners
		for range 5 {
			wg.Go(func() {
				for range iterations {
					if got := InternKeyBytes([]byte("TEST_KEY")); got != "TEST_KEY" {
						t.Errorf("InternKeyBytes concurrent with clear = %q, want %q", got, "TEST_KEY")
						return
					}
				}
			})
		}

		// Clearers
		for range 2 {
			wg.Go(func() {
				for range iterations / 10 {
					if atomic.CompareAndSwapInt64(&cleared, 0, 1) {
						ClearInternCache()
						atomic.StoreInt64(&cleared, 0)
					}
				}
			})
		}

		wg.Wait()

		// After the intern/clear storm the cache must still intern correctly.
		if got := InternKeyBytes([]byte("TEST_KEY")); got != "TEST_KEY" {
			t.Errorf("InternKeyBytes after clear storm = %q, want %q", got, "TEST_KEY")
		}
	}
}

// ============================================================================
// Concurrent Access Tests for Expander
// ============================================================================

func TestExpander_ConcurrentAccess(t *testing.T) {
	lookup := func(key string) (string, bool) {
		switch key {
		case "VAR1":
			return "value1", true
		case "VAR2":
			return "value2", true
		default:
			return "", false
		}
	}

	expander := NewExpander(ExpanderConfig{
		MaxDepth: 5,
		Lookup:   lookup,
		Mode:     ModeAll,
	})

	runConcurrent(10, 1000, func(int) {
		if _, err := expander.Expand("$VAR1 and $VAR2"); err != nil {
			t.Errorf("Expand() error = %v", err)
		}
	})
}

func TestDetectCycle_Concurrent(t *testing.T) {
	// Cyclic map (A→B→A): the concurrent loop keeps its race-detector value,
	// while the assertions exercise the true path — the previous acyclic map
	// never returned a cycle at all.
	vars := map[string]string{
		"A": "$B",
		"B": "$A",
	}

	runConcurrent(5, 100, func(int) {
		cycle, found := DetectCycle(vars, nil, nil)
		if !found {
			t.Error("DetectCycle(cyclic map) found = false, want true")
			return
		}
		if cycle == "" {
			t.Errorf("DetectCycle(cyclic map) cycle = %q, want non-empty key", cycle)
		}
	})
}

// ============================================================================
// Concurrent Access Tests for Auditor
// ============================================================================

func TestAuditor_ConcurrentAccess(t *testing.T) {
	handler := NewNopHandler()
	auditor := NewAuditor(handler,
		func(key string) bool { return false },
		func(key, value string) string { return value },
		true,
	)

	runConcurrent(10, 1000, func(int) {
		// Nothing disables the auditor or fails the NopHandler in this
		// test, so all three results are deterministic.
		if err := auditor.Log(ActionSet, "KEY", "test", true); err != nil {
			t.Errorf("Log() error = %v, want nil", err)
			return
		}
		if err := auditor.LogError(ActionGet, "KEY", "error"); err != nil {
			t.Errorf("LogError() error = %v, want nil", err)
			return
		}
		if !auditor.IsEnabled() {
			t.Error("IsEnabled() = false, want true (never disabled in this test)")
		}
	})
}

func TestAuditor_ConcurrentWithEnable(t *testing.T) {
	for range 10 {
		handler := NewNopHandler()
		auditor := NewAuditor(handler,
			func(key string) bool { return false },
			func(key, value string) string { return value },
			true,
		)

		var wg sync.WaitGroup
		iterations := 100

		// Loggers
		for range 5 {
			wg.Go(func() {
				for range iterations {
					_ = auditor.Log(ActionSet, "KEY", "test", true) // error irrelevant under concurrent stress
					_ = auditor.IsEnabled()
				}
			})
		}

		// Enablers/Disablers
		for range 2 {
			wg.Go(func() {
				for j := range iterations / 10 {
					auditor.SetEnabled(j%2 == 0)
				}
			})
		}

		wg.Wait()
	}
}

// ============================================================================
// Concurrent Access Tests for Validator
// ============================================================================

func TestValidator_ConcurrentAccess(t *testing.T) {
	validator := NewValidator(ValidatorConfig{
		MaxKeyLength:   256,
		MaxValueLength: 4096,
	})

	runConcurrent(10, 1000, func(int) {
		_ = validator.ValidateKey("VALID_KEY")
		_ = validator.ValidateValue("valid value")
	})
}

// ============================================================================
// Concurrent Access Tests for Pools
// ============================================================================

func TestPool_ConcurrentAccess(t *testing.T) {
	runConcurrent(10, 1000, func(int) {
		// Builder pool
		builder := GetBuilder()
		builder.WriteString("test")
		PutBuilder(builder)

		// Byte slice pool
		buf := GetByteSlice()
		*buf = append(*buf, "test"...)
		PutByteSlice(buf)
	})
}

// ============================================================================
// Concurrent Access Tests for LineParser
// ============================================================================

func TestLineParser_ConcurrentAccess(t *testing.T) {
	validator := NewValidator(ValidatorConfig{
		MaxKeyLength:   256,
		MaxValueLength: 4096,
	})
	auditor := NewAuditor(NewNopHandler(),
		func(key string) bool { return false },
		func(key, value string) string { return value },
		false,
	)
	expander := NewExpander(ExpanderConfig{
		MaxDepth: 5,
		Lookup:   func(key string) (string, bool) { return "", false },
		Mode:     ModeNone,
	})

	parser := NewLineParser(LineParserConfig{
		AllowExportPrefix: true,
		AllowYamlSyntax:   true,
	}, validator, auditor, expander)

	runConcurrent(10, 1000, func(int) {
		_, _, _ = parser.ParseLineBytes([]byte("KEY=value"))
	})
}
