// Provides secure io.Reader implementations with security limits.

package internal

import (
	"bytes"
	"io"
	"math"
	"sync"
)

// secureReaderPool reduces per-Parse allocations by reusing SecureReader structs.
var secureReaderPool = sync.Pool{
	New: func() any {
		return &SecureReader{}
	},
}

// SecureReader wraps an io.Reader with security limits.
// It enforces maximum size and line length constraints.
type SecureReader struct {
	reader     io.Reader
	maxSize    int64
	maxLineLen int
	totalRead  int64
	lineRead   int
	err        error
}

// NewSecureReader creates a new SecureReader with the specified limits.
// The returned reader must be returned to the pool via ReleaseSecureReader
// when done to avoid per-call allocation overhead.
//
// Zero-value semantics are deliberately asymmetric and fail-closed: maxSize
// must be > 0 (a zero maxSize fails every Read with ErrFileTooLarge), while
// maxLineLen == 0 disables the per-line limit. Callers derive both from the
// validated root Config, where limits are mandatory-positive.
func NewSecureReader(r io.Reader, maxSize int64, maxLineLen int) *SecureReader {
	if maxSize > HardMaxFileSize {
		maxSize = HardMaxFileSize
	}
	if maxLineLen > HardMaxLineLength {
		maxLineLen = HardMaxLineLength
	}
	sr, ok := secureReaderPool.Get().(*SecureReader)
	if !ok {
		sr = &SecureReader{}
	}
	sr.reader = r
	sr.maxSize = maxSize
	sr.maxLineLen = maxLineLen
	sr.totalRead = 0
	sr.lineRead = 0
	sr.err = nil
	return sr
}

// BytesDelivered returns the total number of bytes the wrapped reader has
// delivered through Read calls so far. Parse callers use it to clear only
// the region of a pooled buffer that actually held file content (see
// putScannerBuffer in the root package) instead of the whole buffer.
func (r *SecureReader) BytesDelivered() int64 {
	return r.totalRead
}

// ReleaseSecureReader returns a SecureReader to the pool.
// After calling this, the SecureReader must not be used.
func ReleaseSecureReader(sr *SecureReader) {
	if sr == nil {
		return
	}
	sr.reader = nil // Allow GC of the wrapped reader
	secureReaderPool.Put(sr)
}

// Read implements io.Reader with security checks.
func (r *SecureReader) Read(p []byte) (n int, err error) {
	// Return any previous error
	if r.err != nil {
		return 0, r.err
	}

	// Check total size limit before reading
	if r.totalRead >= r.maxSize {
		r.err = ErrFileTooLarge
		return 0, r.err
	}

	// Limit the read to not exceed max size
	maxRead := r.maxSize - r.totalRead
	if int64(len(p)) > maxRead {
		// Safe type conversion: maxRead is bounded by HardMaxFileSize (100MB)
		// which fits within int32/int64 on all platforms
		if maxRead > math.MaxInt {
			maxRead = math.MaxInt
		}
		p = p[:int(maxRead)]
	}

	n, err = r.reader.Read(p)
	r.totalRead += int64(n)

	// Check line length limits (skip if maxLineLen is 0, meaning no limit)
	// Optimized: use bytes.IndexByte for SIMD-accelerated newline search
	if r.maxLineLen > 0 && n > 0 {
		lineRead := r.lineRead
		maxLineLen := r.maxLineLen

		// Process data in segments between newlines using IndexByte
		// IndexByte is SIMD-optimized on most platforms
		remaining := p[:n]
		offset := 0

		for {
			newlineIdx := bytes.IndexByte(remaining, '\n')
			if newlineIdx == -1 {
				// No newline found - check remaining segment
				if lineRead+len(remaining) > maxLineLen {
					r.lineRead = lineRead + len(remaining)
					r.err = ErrLineTooLong
					return n, r.err
				}
				lineRead += len(remaining)
				break
			}

			// Check segment before newline
			if lineRead+newlineIdx > maxLineLen {
				r.lineRead = lineRead + newlineIdx
				r.err = ErrLineTooLong
				return n, r.err
			}

			// Reset line counter after newline and advance
			lineRead = 0
			offset += newlineIdx + 1
			remaining = remaining[newlineIdx+1:]
		}
		r.lineRead = lineRead
	}

	// Size boundary: we have consumed up to the allowed maximum. Distinguish a
	// stream that ends exactly here (acceptable) from one that still has data
	// (reject, to avoid silently accepting a truncated oversized file). The
	// underlying reader may report (n, nil) for an exact-size input before
	// signaling EOF, so when it has not already returned an error we probe for
	// one more byte. The probed byte is discarded, which is safe because a
	// positive result always means rejection.
	if r.totalRead >= r.maxSize {
		if err == nil {
			var probe [1]byte
			pn, perr := r.reader.Read(probe[:])
			if pn > 0 {
				r.err = ErrFileTooLarge
				return n, r.err
			}
			// The probe's own error is a real read failure, not a clean
			// end-of-stream: surface it instead of synthesizing io.EOF, which
			// misreported an exactly-maxSize-but-failed stream as fully
			// consumed.
			if perr != nil && perr != io.EOF {
				err = perr
			} else {
				err = io.EOF
			}
		}
		// Record terminal state so subsequent Read calls return consistently
		// instead of being misclassified as oversized by the pre-read check.
		r.err = err
		return n, err
	}

	// Sticky error state: every other terminal path above latches r.err, but
	// a non-EOF failure from the wrapped reader fell through unlatched, so a
	// subsequent Read re-invoked reader.Read instead of replaying the error —
	// wrong for injected/custom readers whose failure is not repeatable. EOF
	// is exempt: the io.Reader contract allows data after EOF.
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}
