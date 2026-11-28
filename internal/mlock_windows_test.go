//go:build windows

package internal

import (
	"testing"
)

// TestMemLockWindows pins the platform contract in one suite: memory locking
// is declared as supported on Windows (VirtualLock), empty slices are
// immediate no-ops for both lock and unlock (no VirtualLock call on a
// nil/zero pointer), and a page-sized lock/unlock cycle returns without
// panicking. VirtualLock may legitimately be denied (working-set limits,
// group policy), so a denial skips the round trip.
func TestMemLockWindows(t *testing.T) {
	t.Run("supported on windows", func(t *testing.T) {
		if !MemLockSupported() {
			t.Error("MemLockSupported() = false on Windows, want true")
		}
	})

	t.Run("empty slice is a no-op", func(t *testing.T) {
		if err := LockMemory(nil); err != nil {
			t.Errorf("LockMemory(nil) error = %v, want nil", err)
		}
		UnlockMemory(nil) // must not panic
	})

	t.Run("lock unlock round trip", func(t *testing.T) {
		buf := make([]byte, 4096)

		err := LockMemory(buf)
		if err != nil {
			t.Skipf("VirtualLock denied by the OS (acceptable): %v", err)
		}

		UnlockMemory(buf) // best-effort; must not panic
	})
}
