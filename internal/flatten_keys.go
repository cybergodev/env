// Provides the shared flat-key constructors and the shared decoded-JSON
// value walker used by the JSON and YAML flatteners. Both flatten nested
// documents into flat maps using the same "PREFIX<delim>KEY" and
// "PREFIX<delim|bracket>INDEX" conventions; keeping the constructors —
// and the value walk — in one place prevents the two formats from
// drifting apart.

package internal

import (
	"fmt"
	"strconv"
	"strings"
)

// buildFlatKey joins prefix and an uppercased key with the delimiter.
// The uppercase fold and the join are fused into one exact-size allocation:
// the previous two-step form (ToUpperASCII, then prefix+delimiter+key
// concatenation) allocated twice whenever the key contained lowercase
// bytes — once per flattened key on every JSON/YAML parse, which the
// allocation profiles showed as a fifth of YAML parse objects.
func buildFlatKey(prefix, key, delimiter string) string {
	if prefix == "" {
		return ToUpperASCII(key)
	}
	var b strings.Builder
	b.Grow(len(prefix) + len(delimiter) + len(key))
	b.WriteString(prefix)
	b.WriteString(delimiter)
	writeUpperASCII(&b, key)
	return b.String()
}

// writeUpperASCII appends the ASCII-uppercased bytes of s to b, mirroring
// ToUpperASCII's byte-level rules: lowercase a-z fold to A-Z, everything
// else (including non-ASCII bytes) passes through unchanged.
func writeUpperASCII(b *strings.Builder, s string) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 32
		}
		b.WriteByte(c)
	}
}

// buildFlatArrayIndex constructs a key for array elements. indexFormat
// "bracket" renders "prefix[index]"; anything else (the "underscore"
// default) renders "prefix<delimiter>index".
func buildFlatArrayIndex(prefix string, index int, delimiter, indexFormat string) string {
	indexStr := strconv.Itoa(index)
	if indexFormat == "bracket" {
		return prefix + "[" + indexStr + "]"
	}
	return prefix + delimiter + indexStr
}

// emptyKeyLocation renders the location context shared by both formats'
// empty-key errors: "" is the document root, anything else names the parent
// path the empty key appeared under.
func emptyKeyLocation(path string) string {
	if path == "" {
		return "at the document root"
	}
	return fmt.Sprintf("under %q", path)
}

// decodedFlattenOpts carries the per-format knobs of the shared decoded-JSON
// value walk.
type decodedFlattenOpts struct {
	maxDepth       int
	nullAsEmpty    bool
	numberAsString bool
	delim          string
	indexFmt       string
	// maxEntries bounds the flattened result's entry count in flight (see the
	// check in flattenDecoded). 0 disables the check — only for callers that
	// pre-bounded the result another way.
	maxEntries int
	// mkLimitErr builds the format's entry-limit error; required whenever
	// maxEntries > 0.
	mkLimitErr func(path string, limit int) error
}

// formatFloatLeaf renders a NumberAsString float leaf: whole numbers as
// integers, everything else via FormatFloat('f', -1). Shared by this file's
// float64 arm and the YAML scalar converter (convertYAMLScalar) so the two
// formats cannot drift — keeping the render rules in one place is the reason
// this shared walker exists.
func formatFloatLeaf(num float64) string {
	// The int64 conversion is guarded by float64's exact-integer range:
	// outside [-2^63, 2^63) the float→int conversion is implementation
	// defined per the Go spec, and on amd64 the INT64_MIN wrapping made a
	// literal like 9223372036854775807 (decoded to 2^63) MISS the whole-
	// number shortcut while arm64's saturating conversion hit it — the same
	// config rendered differently per platform. The explicit range check
	// keeps one behavior everywhere: in-range values convert exactly;
	// out-of-range ones always take the FormatFloat path.
	if num >= -9223372036854775808.0 && num < 9223372036854775808.0 && num == float64(int64(num)) {
		return strconv.FormatInt(int64(num), 10)
	}
	return strconv.FormatFloat(num, 'f', -1, 64)
}

// flattenDecoded walks a decoded JSON value tree (any of the six types
// json.Unmarshal produces) and stores flattened leaves via store, which also
// enforces the flat-key collision check. It is the single implementation
// behind both the standalone JSON flattener (FlattenJSON) and the
// inline-JSON-in-YAML path, which previously maintained separate ~50-line
// copies that had already drifted (empty-container handling, the default
// case). Per-format behavior is injected via store (setFlatJSONValue /
// setFlatYAMLValue), mkErr (the format's depth-limit error) and mkUnsupported
// (the format's terminal-type error, unreachable through json.Unmarshal).
//
// prefix is "" only for the standalone path's root document value; an empty
// prefix is not a storable key, so root-level scalars and an empty root
// container are skipped. Empty containers under a real key store "" (a key
// present in the document exists in the store), mirroring null handling.
// An empty object key ("") is rejected via mkEmptyKey at any depth: it has no
// storable name (root: the entry would be silently dropped or its children
// re-parented into the parent namespace), matching the YAML block parser's
// loud empty-key rejection.
func flattenDecoded(value interface{}, prefix string, opts decodedFlattenOpts, result map[string]string, depth int,
	store func(map[string]string, string, string) error,
	mkErr func(path string, maxDepth int) error,
	mkUnsupported func(path string, v interface{}) error,
	mkEmptyKey func(path string) error) error {

	if depth >= opts.maxDepth {
		return mkErr(prefix, opts.maxDepth)
	}

	// SECURITY: in-flight entry bound. Each flattened leaf key is rebuilt from
	// its full ancestor prefix, so a document with one huge root key and many
	// children amplified ~1300× its input size into transient heap BEFORE the
	// caller's post-flatten MaxVariables check could reject it (CWE-400).
	// Checking at every recursive entry bounds the overshoot to one leaf: the
	// store that crosses the limit belongs to a call that already passed the
	// check, and every subsequently entered call fails fast. Callers wire
	// maxEntries from Config.MaxVariables; the Flatten* entry points normalize
	// a zero value to HardMaxVariables.
	if opts.maxEntries > 0 && len(result) >= opts.maxEntries {
		return opts.mkLimitErr(prefix, opts.maxEntries)
	}

	switch v := value.(type) {
	case nil:
		if prefix == "" {
			return nil
		}
		if opts.nullAsEmpty {
			return store(result, prefix, "")
		}
		return store(result, prefix, "null")

	case bool:
		// BoolAsString does not apply: a decoded JSON bool has no raw text
		// to preserve, so both settings render the canonical form.
		if prefix == "" {
			return nil
		}
		return store(result, prefix, strconv.FormatBool(v))

	case float64:
		if prefix == "" {
			return nil
		}
		if opts.numberAsString {
			return store(result, prefix, formatFloatLeaf(v))
		}
		return store(result, prefix, fmt.Sprintf("%v", v))

	case string:
		if prefix == "" {
			return nil
		}
		return store(result, prefix, v)

	case []interface{}:
		if len(v) == 0 {
			if prefix == "" {
				return nil
			}
			return store(result, prefix, "")
		}
		for i, item := range v {
			itemPrefix := buildFlatArrayIndex(prefix, i, opts.delim, opts.indexFmt)
			if err := flattenDecoded(item, itemPrefix, opts, result, depth+1, store, mkErr, mkUnsupported, mkEmptyKey); err != nil {
				return err
			}
		}

	case map[string]interface{}:
		if len(v) == 0 {
			if prefix == "" {
				return nil
			}
			return store(result, prefix, "")
		}
		for key, val := range v {
			if key == "" {
				return mkEmptyKey(prefix)
			}
			keyPrefix := buildFlatKey(prefix, key, opts.delim)
			if err := flattenDecoded(val, keyPrefix, opts, result, depth+1, store, mkErr, mkUnsupported, mkEmptyKey); err != nil {
				return err
			}
		}

	default:
		// json.Unmarshal only produces the six types above, so this is a
		// programming error upstream — fail closed in BOTH formats (the old
		// YAML copy silently stored a "%v" rendering here).
		return mkUnsupported(prefix, value)
	}

	return nil
}
