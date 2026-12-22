package env

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/cybergodev/env/internal"
)

// utf8BOM is the UTF-8 byte-order mark stripped from structured documents
// before parsing (see structuredParseResult).
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// readerBufferPool provides reusable read buffers for structured parsers.
// io.ReadAll starts at 512 bytes and doubles, which costs ~a dozen growth
// allocations for typical config files; starting from a pooled 64KB buffer
// removes that churn entirely.
var readerBufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, 64*1024)
		return &buf
	},
}

// maxPooledReaderBufferSize caps the buffers kept in readerBufferPool so a
// single huge file cannot inflate every pooled buffer permanently.
const maxPooledReaderBufferSize = 1024 * 1024

// getReaderBuffer retrieves a pooled read buffer.
func getReaderBuffer() *[]byte {
	buf, ok := readerBufferPool.Get().(*[]byte)
	if !ok {
		b := make([]byte, 0, 64*1024)
		return &b
	}
	return buf
}

// putReaderBuffer clears and returns a read buffer to the pool.
// SECURITY: the buffer holds raw (unmasked) file contents, which may include
// secrets — clear it before pooling, mirroring putScannerBuffer.
func putReaderBuffer(buf *[]byte) {
	if buf == nil {
		return
	}
	clear(*buf)
	if cap(*buf) <= maxPooledReaderBufferSize {
		readerBufferPool.Put(buf)
	}
}

// readAllInto reads r fully into buf's capacity, growing it as needed, and
// returns the accumulated slice. It is io.ReadAll seeded with a pooled buffer.
// On error it returns the partially-filled buffer alongside the error: the
// bytes read so far live in the caller's pooled array and must be cleared
// before that buffer is reused (see putReaderBuffer).
//
// Panic containment (SEC-003): the reader may be user-supplied code. A
// panicking Read surfaces as an error carrying the same partially-filled
// buffer — the deferred recover runs when the local buf already holds
// everything read so far, including any grown array — so the caller's
// error path still clears and pools the secret-bearing contents instead of
// losing them to GC un-wiped.
func readAllInto(buf []byte, r io.Reader) (data []byte, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			data, err = buf, panicError("input reader", rec)
		}
	}()
	for {
		if len(buf) == cap(buf) {
			// Grow: double the capacity, starting from a sane floor.
			newCap := 2 * cap(buf)
			if newCap == 0 {
				newCap = 512
			}
			grown := make([]byte, len(buf), newCap)
			copy(grown, buf)
			// SECURITY (SEC-008): the old array holds raw, unmasked file
			// content (possibly secrets); clear it before it is discarded so a
			// plaintext copy does not linger in memory until GC.
			clear(buf)
			buf = grown
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if err == io.EOF {
				return buf, nil
			}
			return buf, err
		}
	}
}

// structuredParserConfig holds common configuration for structured file parsers (JSON/YAML).
type structuredParserConfig struct {
	config    Config
	validator Validator
	auditor   FullAuditLogger
}

// newStructuredParserConfig assembles the shared structured-parser wiring
// from a Config and factory — previously copy-pasted in both format
// constructor wrappers.
func newStructuredParserConfig(cfg Config, factory *ComponentFactory) structuredParserConfig {
	return structuredParserConfig{
		config:    cfg,
		validator: factory.Validator(),
		auditor:   factory.Auditor(),
	}
}

// normalizeStructuredDepth applies the shared depth fallback for the
// JSONMaxDepth/YAMLMaxDepth fields (<= 0 means the structured default) —
// previously duplicated in both format constructors. A literal 1 passes
// Config.Validate, but leaves always sit at walker-depth >= 1 (the walker
// checks depth at entry for every value, scalars included), so a flat
// document already violates it: nothing would ever load. Degrade 1 to the
// shallowest useful setting — one container level — instead.
func normalizeStructuredDepth(depth int) int {
	if depth <= 0 {
		return defaultStructuredMaxDepth
	}
	if depth < 2 {
		return 2
	}
	return depth
}

// filterByPrefix returns the entries of flat whose key carries prefix — the
// same rule as file loading (loadFileLocked): uppercase prefix,
// case-insensitive match. One shared loop for the JSON/YAML one-shot paths
// and the streaming decoder's Decode, so the "same rule as file loading"
// invariant is maintained in one place.
func filterByPrefix(flat map[string]string, prefix string) map[string]string {
	upperPrefix := internal.ToUpperASCII(prefix)
	filtered := make(map[string]string, len(flat))
	for key, val := range flat {
		if internal.HasUpperPrefix(key, upperPrefix) {
			filtered[key] = val
		}
	}
	return filtered
}

// readStructuredInput reads r fully under the configured file-size and
// line-length limits, strips a leading UTF-8 BOM, and audits read failures.
// Shared by the single-document (structuredParseResult) and multi-document
// (yamlParser.ParseAll) structured parse paths.
//
// The returned data aliases a pooled buffer: the caller MUST call release
// exactly once, after it is done with data (deferred past consumption —
// release clears the buffer, so calling it early zeroes the document). On
// error no release is returned; the buffer was already cleared and pooled.
func (c *structuredParserConfig) readStructuredInput(r io.Reader, filename string) (data []byte, release func(), err error) {
	secureRd := internal.NewSecureReader(r, c.config.MaxFileSize, c.config.MaxLineLength)
	// Return the pooled reader on every path, matching the .env parser
	// (parser.go). Without this, each JSON/YAML parse dropped one pooled
	// SecureReader struct instead of recycling it, and NewSecureReader's
	// "must be returned to the pool" contract was silently violated.
	defer internal.ReleaseSecureReader(secureRd)
	bufPtr := getReaderBuffer()
	data, err = readAllInto((*bufPtr)[:0], secureRd)
	// Track the (possibly grown, possibly partially-filled) slice back through
	// the pool pointer on BOTH paths, so putReaderBuffer clears and pools the
	// full buffer. On error, data holds the bytes read before the failure —
	// raw, unmasked file contents — so the buffer is cleared and pooled
	// immediately below instead of being handed to the caller.
	*bufPtr = data
	if err != nil {
		putReaderBuffer(bufPtr)
		if errors.Is(err, internal.ErrFileTooLarge) || errors.Is(err, internal.ErrLineTooLong) {
			_ = c.auditor.LogError(internal.ActionParse, "", err.Error())
			return nil, nil, &FileError{Path: filename, Op: "size_check", Err: err}
		}
		// Generic read failures were previously invisible to the audit
		// trail entirely (the .env parser logs its equivalents).
		_ = c.auditor.LogError(internal.ActionParse, "", "read failed: "+MaskSensitiveInString(err.Error()))
		return nil, nil, err
	}

	// Strip a leading UTF-8 BOM (EF BB BF): Windows editors prepend one by
	// default; json.Unmarshal rejects a BOM-prefixed document outright and
	// the YAML lexer would fold the bytes into the first key. Quoted values
	// elsewhere in the document are unaffected — only the byte-order mark
	// at offset 0 is removed.
	data = bytes.TrimPrefix(data, utf8BOM)
	return data, func() { putReaderBuffer(bufPtr) }, nil
}

// structuredParseResult wraps common SecureReader + validation logic for JSON and YAML parsers.
// flattenFn receives raw bytes and returns the flattened key-value map.
func (c *structuredParserConfig) structuredParseResult(
	r io.Reader, filename, formatName string,
	flattenFn func(data []byte) (map[string]string, error),
) (map[string]string, error) {
	// Only record start time when audit is enabled — avoids time.Now() syscall
	// in the common (audit-disabled) case, consistent with the .env parser.
	var start time.Time
	if c.config.AuditEnabled {
		start = time.Now()
	}

	data, release, err := c.readStructuredInput(r, filename)
	if err != nil {
		return nil, err
	}
	// release clears the pooled buffer data aliases — it must run only after
	// the document has been fully consumed (see readStructuredInput).
	defer release()

	result, err := flattenFn(data)
	if err != nil {
		// Carry the cause (masked): an operator relying on the audit stream
		// previously saw a bare "invalid JSON"/"invalid YAML" with no hint
		// whether it was syntax, a flat-key collision, or depth.
		_ = c.auditor.LogError(internal.ActionParse, "", "invalid "+formatName+": "+MaskSensitiveInString(err.Error()))
		return nil, err
	}

	if err := c.validateResult(result, formatName); err != nil {
		return nil, err
	}

	if c.config.AuditEnabled {
		_ = c.auditor.LogWithDuration(internal.ActionParse, "", "parsed "+formatName+": "+filename, true, time.Since(start))
	}
	return result, nil
}

// keyPolicyValidator is an optional capability of validators that can check a
// key against the allowed-keys / forbidden-keys policy independently of the
// format-specific key pattern. It is defined here (consumer side) so existing
// external Validator implementations keep compiling; they simply opt out of
// the structured-format policy check.
type keyPolicyValidator interface {
	ValidateKeyPolicy(key string) error
}

// safeRejectedKey renders a REJECTED key for the caller-readable
// ValidationError.Value. Mask FIRST (on the original, so newline-separated
// sensitive spans classify correctly), then sanitize before it reaches the
// audit event or the error struct (SEC-007's key counterpart: a raw newline
// here forges subsequent records in text logs, CWE-117). MaskSensitiveInString
// keeps the same selective-masking convention the .env side uses for Value
// fields; ordinary keys stay visible. Called only on validation failure — an
// eager call in validateResult's loop cost ~60% of JSON/YAML parse CPU on
// well-formed documents (SanitizeForLog scans ~190 patterns per key).
func safeRejectedKey(key string) string {
	return internal.SanitizeKeyForLog(MaskSensitiveInString(key))
}

// canonicalVariablesError rewrites the flatteners' in-flight entry-limit
// error (the ErrMaxVariables sentinel raised before the map is fully built,
// see internal.FlattenYAML/FlattenJSON MaxEntries) into the same
// *ValidationError the post-flatten MaxVariables check raises. The in-flight
// bound is a memory optimization, not a new contract — callers must not be
// able to tell which pass rejected an oversized document.
func (c *structuredParserConfig) canonicalVariablesError(err error) error {
	if err != nil && errors.Is(err, internal.ErrMaxVariables) {
		return &ValidationError{
			Field:   "variables",
			Rule:    "max_variables",
			Message: fmt.Sprintf("exceeded maximum of %d variables", c.config.MaxVariables),
		}
	}
	return err
}

// validateResult validates parsed key-value pairs from structured files (JSON/YAML).
func (c *structuredParserConfig) validateResult(result map[string]string, format string) error {
	if len(result) > c.config.MaxVariables {
		_ = c.auditor.LogError(internal.ActionParse, "", "maximum variables exceeded")
		return &ValidationError{
			Field:   "variables",
			Rule:    "max_variables",
			Message: fmt.Sprintf("exceeded maximum of %d variables", c.config.MaxVariables),
		}
	}

	// Structured formats use their own key pattern (IsValidJSONKey) but must
	// still enforce the allowed/forbidden key policy, mirroring the .env
	// parser's ValidateKey. Without this, a JSON/YAML file could set PATH or
	// LD_PRELOAD and have it applied to the process environment.
	policy, hasPolicy := c.validator.(keyPolicyValidator)

	// Sorted iteration: with several offending keys the REPORTED error used
	// to alternate across runs (map iteration order), the same nondeterminism
	// the marshal writers eliminated by validating in sorted order. The parse
	// fails either way; the sorted order only stabilizes which key is named.
	keys := slices.Sorted(maps.Keys(result))
	for _, key := range keys {
		val := result[key]
		// Enforce MaxKeyLength for structured formats, consistent with the
		// .env parser's ValidateKey which checks length first.
		if len(key) > c.config.MaxKeyLength {
			_ = c.auditor.LogError(internal.ActionParse, key, "key exceeds maximum length")
			return &ValidationError{
				Field:   "key",
				Value:   safeRejectedKey(key),
				Rule:    "max_length",
				Message: "key exceeds maximum length",
			}
		}
		if !internal.IsValidJSONKey(key) {
			_ = c.auditor.LogError(internal.ActionParse, key, "key does not match "+format+" key pattern")
			return &ValidationError{
				Field:   "key",
				Value:   safeRejectedKey(key),
				Rule:    "pattern",
				Message: "key does not match required pattern",
			}
		}
		// Custom KeyPattern parity: the .env parser validates every key
		// against cfg.KeyPattern, but the structured formats' built-in
		// IsValidJSONKey gate knows nothing of it. Without this check a
		// namespace restriction the operator configured as a security feature
		// was silently ignored for JSON/YAML files — bypassable by renaming
		// the same content to a different extension.
		if c.config.KeyPattern != nil && !c.config.KeyPattern.MatchString(key) {
			_ = c.auditor.LogError(internal.ActionParse, key, "key does not match the configured key pattern")
			return &ValidationError{
				Field:   "key",
				Value:   safeRejectedKey(key),
				Rule:    "pattern",
				Message: "key does not match the configured key pattern",
			}
		}
		if hasPolicy {
			if err := policy.ValidateKeyPolicy(key); err != nil {
				_ = c.auditor.LogError(internal.ActionParse, key, "key rejected by policy")
				return err
			}
		}
		if c.config.ValidateValues {
			if err := c.validator.ValidateValue(val); err != nil {
				_ = c.auditor.LogError(internal.ActionParse, key, err.Error())
				return err
			}
		} else if bv, ok := c.validator.(basicValueValidator); ok {
			// Fail-closed baseline: value checks run on structured loads even
			// with ValidateValues disabled, at parity with the .env parse
			// path (which validates unconditionally). For the built-in
			// validator the baseline equals the full check; UTF-8 follows the
			// ValidateUTF8 flag alone.
			if err := bv.ValidateValueBasic(val); err != nil {
				_ = c.auditor.LogError(internal.ActionParse, key, err.Error())
				return err
			}
		}
	}

	return validateRequiredKeys(c.validator, c.auditor, result)
}

// validateRequiredKeys is the shared required-key validation logic used by
// both the .env parser and the structured (JSON/YAML) parsers. It skips the
// uppercase-key index entirely when no required keys are configured.
func validateRequiredKeys(validator Validator, auditor FullAuditLogger, result map[string]string) error {
	if !needsRequiredCheck(validator) {
		return nil
	}
	upperKeys := internal.KeysToUpperPooled(result)
	err := validator.ValidateRequired(upperKeys)
	internal.PutKeysToUpperMap(upperKeys)
	if err != nil {
		_ = auditor.LogError(internal.ActionValidate, "", err.Error())
		return err
	}
	return nil
}
