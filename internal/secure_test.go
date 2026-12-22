package internal

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

// TestSecureReaderFullRead covers successful full-content reads: a single
// Read into a right-sized buffer and chunked small-buffer reads must both
// reassemble the content exactly.
func TestSecureReaderFullRead(t *testing.T) {
	tests := []struct {
		name    string
		content string
		bufSize int
	}{
		{"single read into exact-size buffer", "line1\nline2\nline3\n", 18},
		{"chunked small-buffer reads", "short line\n", 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := NewSecureReader(strings.NewReader(tt.content), 1024, 1024)

			var result bytes.Buffer
			buf := make([]byte, tt.bufSize)
			for {
				n, err := reader.Read(buf)
				if n > 0 {
					result.Write(buf[:n])
				}
				if err == io.EOF {
					break
				}
				if err != nil && err != io.ErrUnexpectedEOF {
					t.Fatalf("Read() error = %v", err)
				}
			}
			if result.String() != tt.content {
				t.Errorf("read %q, want %q", result.String(), tt.content)
			}
		})
	}
}

// TestSecureReaderLineLimits merges the line-length contracts into one table:
// over-limit rejection with and without a trailing newline, at-limit passes
// (newline resets the counter), CR counting toward the line length, and the
// maxLineLen==0 no-limit contract.
func TestSecureReaderLineLimits(t *testing.T) {
	tests := []struct {
		name       string
		content    string
		maxLineLen int
		wantErr    error
		wantN      int // checked when wantErr == nil
	}{
		{"over-limit line with trailing newline", "this_line_is_too_long_for_limit\n", 10, ErrLineTooLong, 0},
		// Boundary: the over-long segment is the last chunk and carries no
		// newline, so the tail-segment check must fire.
		{"over-limit final segment without newline", "this_line_is_too_long", 10, ErrLineTooLong, 0},
		{"at-limit lines pass (newline resets counter)", "0123456789\n0123456789\n", 10, nil, 22},
		// CR is the 10th byte before \n, still within the limit.
		{"CR within limit passes", "012345678\r\n", 10, nil, 11},
		// 10 visible chars + CR = 11 bytes before \n; only '\n' resets the counter.
		{"CR pushes past visible limit", "0123456789\r\n", 10, ErrLineTooLong, 0},
		{"bare CR is not a terminator", "01234\r56789\n", 10, ErrLineTooLong, 0},
		{"maxLineLen 0 disables the limit", strings.Repeat("a", 4096), 0, nil, 4096},
		{"same content under limit 64 rejected", strings.Repeat("a", 4096), 64, ErrLineTooLong, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := NewSecureReader(strings.NewReader(tt.content), 8192, tt.maxLineLen)
			n, err := reader.Read(make([]byte, len(tt.content)))
			if err != tt.wantErr {
				t.Errorf("Read() error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil && n != tt.wantN {
				t.Errorf("Read() n = %d, want %d", n, tt.wantN)
			}
		})
	}
}

// TestSecureReaderExactSizeEOF verifies that a stream ending exactly at the
// size limit is accepted (EOF, not ErrFileTooLarge) and that the terminal
// EOF state persists across subsequent reads.
func TestSecureReaderExactSizeEOF(t *testing.T) {
	content := strings.Repeat("a", 100)
	reader := NewSecureReader(strings.NewReader(content), 100, 1024)

	buf := make([]byte, 100)
	n, err := reader.Read(buf)
	if n != 100 {
		t.Errorf("read %d bytes, want 100", n)
	}
	if err != io.EOF {
		t.Errorf("exact-size read error = %v, want io.EOF", err)
	}

	// Subsequent reads must keep reporting EOF, not ErrFileTooLarge.
	if _, err := reader.Read(buf); err != io.EOF {
		t.Errorf("subsequent read error = %v, want io.EOF", err)
	}
}

func TestSecureReaderMultipleReads(t *testing.T) {
	content := "short line\n"
	reader := NewSecureReader(strings.NewReader(content), 1024, 1024)

	var result bytes.Buffer
	buf := make([]byte, 5) // Small buffer to force multiple reads

	for {
		n, err := reader.Read(buf)
		if n > 0 {
			result.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Errorf("unexpected error: %v", err)
			break
		}
	}

	if result.String() != content {
		t.Errorf("read %q, want %q", result.String(), content)
	}
}

// TestSecureReaderHardLimits verifies the hard caps: requested values above
// the maximums are clamped, and the clamp is the limit actually enforced —
// a 65 KiB line under a 100 KiB request (clamped to 64 KiB) must be rejected.
func TestSecureReaderHardLimits(t *testing.T) {
	reader := NewSecureReader(nil, 200*1024*1024, 100*1024) // Exceeds hard limits

	// Hard limits should cap the values
	const expectedMaxSize = 100 * 1024 * 1024
	const expectedMaxLine = 64 * 1024

	if reader.maxSize > expectedMaxSize {
		t.Errorf("maxSize %d exceeds hard limit %d", reader.maxSize, expectedMaxSize)
	}
	if reader.maxLineLen > expectedMaxLine {
		t.Errorf("maxLineLen %d exceeds hard limit %d", reader.maxLineLen, expectedMaxLine)
	}

	// Behavioral: the clamped line limit is the one in force.
	content := strings.Repeat("a", 65*1024) // one long line, over the 64 KiB clamp
	clamped := NewSecureReader(strings.NewReader(content), 200*1024*1024, 100*1024)
	if _, err := clamped.Read(make([]byte, len(content))); err != ErrLineTooLong {
		t.Errorf("Read with clamped limits error = %v, want ErrLineTooLong", err)
	}
}

func TestSecureReaderErrorPersisted(t *testing.T) {
	t.Run("ErrFileTooLarge persisted", func(t *testing.T) {
		content := strings.Repeat("a", 200)
		reader := NewSecureReader(strings.NewReader(content), 100, 1024)

		// First read triggers the error; delivery must not exceed the limit.
		buf := make([]byte, 100)
		n, err := reader.Read(buf)
		if err != ErrFileTooLarge {
			t.Fatalf("first Read error = %v, want ErrFileTooLarge", err)
		}
		if n > 100 {
			t.Errorf("first Read n = %d, should not exceed limit of 100", n)
		}

		// Second read should return same error
		buf2 := make([]byte, 100)
		if _, err := reader.Read(buf2); err != ErrFileTooLarge {
			t.Errorf("expected persistent error ErrFileTooLarge, got %v", err)
		}
	})

	t.Run("ErrLineTooLong persisted", func(t *testing.T) {
		content := strings.Repeat("a", 200) // one long line, no newline
		reader := NewSecureReader(strings.NewReader(content), 1024, 10)

		buf := make([]byte, 100)
		if _, err := reader.Read(buf); err != ErrLineTooLong {
			t.Fatalf("first Read error = %v, want ErrLineTooLong", err)
		}
		// r.err is sticky: the terminal error must survive subsequent reads.
		if _, err := reader.Read(buf); err != ErrLineTooLong {
			t.Errorf("subsequent Read error = %v, want persisted ErrLineTooLong", err)
		}
	})

	// PIN: a non-EOF failure from the wrapped reader latches like every
	// other terminal state. The failing reader succeeds once and then
	// returns data on later calls — exactly the non-repeatable shape whose
	// error a fall-through Read previously dropped, re-invoking the wrapped
	// reader as if nothing had failed.
	t.Run("wrapped-reader error persisted", func(t *testing.T) {
		wantErr := errors.New("flaky backend")
		reader := NewSecureReader(&flakyReader{err: wantErr}, 1024, 1024)

		buf := make([]byte, 8)
		if _, err := reader.Read(buf); err != wantErr {
			t.Fatalf("first Read error = %v, want %v", err, wantErr)
		}
		if _, err := reader.Read(buf); err != wantErr {
			t.Errorf("subsequent Read error = %v, want persisted %v", err, wantErr)
		}
	})
}

// flakyReader fails its first Read with err, then keeps delivering data —
// an io.Reader whose failure is not repeatable, the worst case for
// unlatched error state.
type flakyReader struct {
	err     error
	failed  bool
	payload string
}

func (f *flakyReader) Read(p []byte) (int, error) {
	if !f.failed {
		f.failed = true
		return 0, f.err
	}
	n := copy(p, f.payload)
	f.payload = f.payload[n:]
	return n, nil
}

// TestSecureReader_BytesDelivered covers the BytesDelivered accessor: after
// every chunked Read it must equal the bytes actually delivered so far, and
// at EOF it must equal the full content length.
func TestSecureReader_BytesDelivered(t *testing.T) {
	content := "one\ntwo\nthree\n"
	reader := NewSecureReader(strings.NewReader(content), 1024, 1024)

	var delivered int64
	buf := make([]byte, 4) // smaller than the content to force multiple reads
	for {
		n, err := reader.Read(buf)
		delivered += int64(n)
		if got := reader.BytesDelivered(); got != delivered {
			t.Fatalf("BytesDelivered() = %d after %d delivered bytes, want equal", got, delivered)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Read() error = %v", err)
		}
	}
	if delivered != int64(len(content)) {
		t.Errorf("delivered %d bytes at EOF, want %d", delivered, len(content))
	}
}

// TestSecureReader_NonPositiveMaxSize pins the behavior for maxSize <= 0: the
// pre-read guard (totalRead >= maxSize) fires before any underlying I/O, so
// the very first Read returns ErrFileTooLarge.
func TestSecureReader_NonPositiveMaxSize(t *testing.T) {
	for _, maxSize := range []int64{0, -1} {
		reader := NewSecureReader(strings.NewReader("content"), maxSize, 64)
		n, err := reader.Read(make([]byte, 8))
		if err != ErrFileTooLarge {
			t.Errorf("maxSize %d: Read error = %v, want ErrFileTooLarge", maxSize, err)
		}
		if n != 0 {
			t.Errorf("maxSize %d: Read n = %d, want 0", maxSize, n)
		}
	}
}

// TestSecureReader_EmptyBuffer pins Read with a zero-length destination:
// nothing is read (n == 0), no error, no panic.
func TestSecureReader_EmptyBuffer(t *testing.T) {
	reader := NewSecureReader(strings.NewReader("content"), 1024, 10)
	n, err := reader.Read(nil)
	if n != 0 {
		t.Errorf("Read(nil) n = %d, want 0", n)
	}
	if err != nil {
		t.Errorf("Read(nil) error = %v, want nil", err)
	}
}

// ============================================================================
// ReleaseSecureReader Tests
// ============================================================================

func TestReleaseSecureReader(t *testing.T) {
	t.Run("valid reader returns to pool", func(t *testing.T) {
		reader := NewSecureReader(strings.NewReader("test"), 1024, 1024)
		// Should not panic
		ReleaseSecureReader(reader)
	})

	t.Run("nil is safe", func(t *testing.T) {
		// Should not panic
		ReleaseSecureReader(nil)
	})

	t.Run("reader reused from pool after release", func(t *testing.T) {
		// Create, release, create again — the second should reuse the pooled struct
		first := NewSecureReader(strings.NewReader("data1"), 512, 64)
		_, _ = first.Read(make([]byte, 5)) // exercise Read to set internal state
		ReleaseSecureReader(first)

		second := NewSecureReader(strings.NewReader("data2"), 512, 64)
		// Verify the reused reader is functional
		buf := make([]byte, 5)
		n, err := second.Read(buf)
		if err != nil && err != io.EOF {
			t.Errorf("reused reader Read() error = %v", err)
		}
		if n != 5 || string(buf) != "data2" {
			t.Errorf("reused reader Read() = %q (%d bytes), want \"data2\" (5 bytes)", string(buf[:n]), n)
		}
		// totalRead should be reset from the previous reader's state
		if second.totalRead != 5 {
			t.Errorf("reused reader totalRead = %d, want 5 (should be reset)", second.totalRead)
		}
	})

	t.Run("released reader has nil underlying reader (GC-friendly)", func(t *testing.T) {
		reader := NewSecureReader(strings.NewReader("content"), 1024, 1024)
		ReleaseSecureReader(reader)
		if reader.reader != nil {
			t.Error("released reader should have nil underlying reader for GC")
		}
	})
}
