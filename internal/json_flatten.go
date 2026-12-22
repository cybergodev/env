// Provides JSON flattening utilities.

package internal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
)

// JSONFlattenConfig holds configuration for JSON flattening.
type JSONFlattenConfig struct {
	// KeyDelimiter is the delimiter for nested keys (default: "_").
	KeyDelimiter string
	// ArrayIndexFormat controls how array indices are formatted.
	// "underscore": KEY_0, KEY_1, etc.
	ArrayIndexFormat string
	// NullAsEmpty converts null values to empty strings (default: true).
	NullAsEmpty bool
	// NumberAsString converts numbers to strings (default: true).
	NumberAsString bool
	// BoolAsString converts booleans to strings (default: true).
	BoolAsString bool
	// MaxDepth limits the maximum nesting depth to prevent stack overflow.
	MaxDepth int
	// DuplicateKey resolves duplicate keys inside the document (see
	// DuplicateKeyPolicy). The zero value keeps the historical behavior:
	// encoding/json resolves duplicate object keys by decode order (last
	// occurrence wins).
	DuplicateKey DuplicateKeyPolicy
	// MaxEntries bounds the flattened result's entry count IN FLIGHT — the
	// walker fails fast instead of building a map the caller's post-flatten
	// MaxVariables check only then rejects (each leaf key carries its full
	// ancestor prefix, so an unbounded flatten amplified input bytes ~1300×
	// into transient heap; CWE-400). <=0 means HardMaxVariables.
	MaxEntries int
}

// FlattenJSON converts nested JSON data to a flat map of string key-value pairs.
// Keys are converted to uppercase with the configured delimiter.
func FlattenJSON(data []byte, cfg JSONFlattenConfig) (map[string]string, error) {
	// A document that is empty or contains only whitespace flattens to an
	// empty map, consistent with the .env and YAML paths (a bare "\n" would
	// otherwise surface as a JSON syntax error).
	if len(bytes.TrimSpace(data)) == 0 {
		return make(map[string]string), nil
	}

	// SECURITY: Pre-validate JSON nesting depth and node count BEFORE
	// json.Unmarshal so that MaxDepth and the node cap are enforced as
	// fail-fast boundaries. Without this, json.Unmarshal recursively decodes
	// the entire document into nested interface{} values before flattenValue
	// can enforce the limit, defeating its purpose and risking excessive
	// allocation (or goroutine-stack exhaustion on a document crafted
	// entirely of nested brackets at the size ceiling). The YAML inline
	// path (yaml_flatten.go) uses the same scanJSONLimits check. The node
	// count doubles as the result-map capacity estimate (see estSize below).
	depthExceeded, nodesExceeded, nodeCount, maxNesting := scanJSONLimits(data, 0, cfg.MaxDepth, HardMaxJSONNodes)
	if depthExceeded {
		return nil, &JSONError{
			Message: fmt.Sprintf("maximum nesting depth exceeded (%d)", cfg.MaxDepth),
		}
	}
	if nodesExceeded {
		return nil, &JSONError{
			Message: fmt.Sprintf("maximum node count exceeded (%d)", HardMaxJSONNodes),
		}
	}

	// In-flight entry bound: a zero config (direct internal callers, tests)
	// falls back to the hard ceiling — fail closed, never unbounded.
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = HardMaxVariables
	}

	// Duplicate-key policy. Enforced before decoding (fail fast — the whole
	// document is JSON here, unlike the YAML inline path whose maybe-JSON
	// scalars check after a successful parse). A document WITHOUT duplicates
	// resolves identically under every policy and is never rejected here;
	// FirstWins rejects only documents the pre-scan proves to contain
	// duplicates (encoding/json discards earlier occurrences during decoding,
	// so the policy cannot be honored for them).
	switch cfg.DuplicateKey {
	case DuplicateKeyFirstWins:
		if key, dup := detectJSONDuplicateKeys(data, cfg.MaxDepth); dup {
			return nil, &JSONError{
				Message: fmt.Sprintf(
					"duplicate object key %q cannot be resolved with DuplicateKeyFirstWins "+
						"(encoding/json discards earlier occurrences); use LastWins or Error", MaskKey(key)),
				Err: ErrDuplicateKey,
			}
		}
	case DuplicateKeyError:
		if key, dup := detectJSONDuplicateKeys(data, cfg.MaxDepth); dup {
			return nil, &JSONError{
				Message: fmt.Sprintf("duplicate object key %q", MaskKey(key)),
				Err:     ErrDuplicateKey,
			}
		}
	}

	// Flat fast path: a document whose every leaf is a scalar (the dominant
	// config-file shape) flattens straight from the raw tokens, skipping the
	// decoded interface{} tree. On the flat-100 fixture this removes ~half of
	// the parse's allocations (per-node interface boxes, float64/bool boxes)
	// and the tree walk. Any non-flat shape — nested containers, a non-object
	// root, a syntax error, an unconvertible leaf — falls through to the tree
	// path below, which owns every canonical error for those inputs; the fast
	// path is silent on them.
	if flat, handled, err := tryFlattenFlatJSON(data, cfg, nodeCount, maxNesting); handled {
		if err != nil {
			return nil, err
		}
		return flat, nil
	}

	// Parse JSON
	var raw interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, &JSONError{
			Path:    "",
			Message: "invalid JSON syntax",
			Err:     err,
		}
	}

	// A bare scalar root ("hello", 42, true, null) is valid JSON but not a
	// configuration document: the walk below stores nothing for it (an empty
	// prefix is not a storable key), so such a file previously loaded as an
	// EMPTY map — a service pointed at the wrong file started up silently
	// unconfigured instead of failing loudly. Reject the shape; root arrays
	// keep minting _0/_1 keys, matching the YAML parser's sequence handling.
	switch raw.(type) {
	case map[string]interface{}, []interface{}:
	default:
		return nil, &JSONError{
			Path:    "",
			Message: fmt.Sprintf("JSON document root must be an object or an array, not a scalar (%T)", raw),
		}
	}

	// Estimate capacity from the node count the pre-scan already paid for:
	// structural nodes (braces, commas, colons) run ~2 per leaf on the
	// dominant flat-map shape, so nodes/2 sizes the result map without a
	// second input pass. The previous byte-size heuristic (len/40)
	// under-estimated flat documents and forced a mid-flatten map rehash.
	estSize := nodeCount / 2
	if estSize < 4 {
		estSize = 4
	}
	result := make(map[string]string, estSize)
	if err := flattenValue(raw, "", cfg, result, 0); err != nil {
		return nil, err
	}

	return result, nil
}

// scanJSONLimits pre-scans JSON bytes and reports whether the bracket
// nesting (starting at startDepth) exceeds maxDepth, or the structural node
// count (opening brackets, commas and colons — a proxy for the number of
// decoded values) exceeds maxNodes. String contents are skipped so brackets
// and commas inside JSON strings are not counted. Both counters are
// conservative (they may over-count on malformed input), which is safe — the
// goal is to reject oversized input before json.Unmarshal allocates a parse
// tree whose memory is disproportionate to the input byte size, not to
// compute exact counts.
//
// The deepest nesting reached (maxNesting) is returned as well: FlattenJSON
// uses it to skip the flat fast path for nested documents outright, so a
// nested document never pays a second decode attempt on the way to the tree
// path.
//
// Called BEFORE json.Unmarshal so MaxDepth and the node cap act as fail-fast
// boundaries rather than checks that run only after a full recursive parse.
// Shared by the standalone JSON path (FlattenJSON) and the
// inline-JSON-in-YAML path (yaml_flatten.go). The total node count is
// returned as well: FlattenJSON reuses it as the result-map capacity
// estimate without a second input pass.
func scanJSONLimits(data []byte, startDepth, maxDepth, maxNodes int) (depthExceeded, nodesExceeded bool, nodeCount, maxNesting int) {
	nesting := 0
	nodes := 0
	maxNesting = startDepth
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '{', '[':
			nodes++
			if nesting++; startDepth+nesting > maxDepth {
				return true, false, nodes, maxNesting
			}
			if startDepth+nesting > maxNesting {
				maxNesting = startDepth + nesting
			}
		case '}', ']':
			if nesting--; nesting < 0 {
				nesting = 0
			}
		case ',', ':':
			nodes++
		case '"':
			// Skip string body so brackets inside strings are not counted.
			i++
			for i < len(data) {
				if data[i] == '\\' {
					i++ // skip escaped char
				} else if data[i] == '"' {
					break
				}
				i++
			}
		}
		if nodes > maxNodes {
			return false, true, nodes, maxNesting
		}
	}
	return false, false, nodes, maxNesting
}

// jsonDepthError builds the standalone path's depth-limit error.
func jsonDepthError(path string, maxDepth int) error {
	return &JSONError{
		Path:    path,
		Message: fmt.Sprintf("maximum nesting depth exceeded (%d)", maxDepth),
	}
}

// jsonUnsupportedError builds the terminal-type error (unreachable through
// json.Unmarshal; exercised by tests with foreign types).
func jsonUnsupportedError(path string, v interface{}) error {
	return &JSONError{
		Path:    path,
		Message: fmt.Sprintf("unsupported JSON type: %T", v),
	}
}

// flattenValue recursively flattens a JSON value through the shared
// decoded-JSON walker (see flatten_keys.go); the format-specific parts are
// injected as setFlatJSONValue (leaf store + collision check) and the two
// error constructors above.
func flattenValue(value interface{}, prefix string, cfg JSONFlattenConfig, result map[string]string, depth int) error {
	return flattenDecoded(value, prefix, decodedFlattenOpts{
		maxDepth:       cfg.MaxDepth,
		nullAsEmpty:    cfg.NullAsEmpty,
		numberAsString: cfg.NumberAsString,
		delim:          cfg.KeyDelimiter,
		indexFmt:       cfg.ArrayIndexFormat,
		maxEntries:     cfg.MaxEntries,
		mkLimitErr:     jsonMaxEntriesError,
	}, result, depth, setFlatJSONValue, jsonDepthError, jsonUnsupportedError, jsonEmptyKeyError)
}

// jsonMaxEntriesError builds the in-flight entry-limit error for the JSON
// flattener (see flattenDecoded's SECURITY note). ErrMaxVariables keeps
// errors.Is matching the same sentinel the post-flatten MaxVariables check
// raises, so callers cannot tell which pass rejected an oversized document.
func jsonMaxEntriesError(path string, limit int) error {
	return &JSONError{
		Path:    path,
		Message: fmt.Sprintf("flattened result exceeds the maximum variable count (%d)", limit),
		Err:     ErrMaxVariables,
	}
}

// jsonEmptyKeyError builds the standalone path's empty-object-key error: an
// empty key has no storable flat name (at the root the entry would vanish or
// its children merge into the root namespace), so it is rejected loudly,
// matching the YAML parser's empty-mapping-key rejection.
func jsonEmptyKeyError(path string) error {
	return &JSONError{
		Path:    path,
		Message: fmt.Sprintf("empty object key %s", emptyKeyLocation(path)),
	}
}

// setFlatJSONValue stores a flattened leaf and rejects flat-key collisions:
// two DIFFERENT source paths collapsing onto the same flattened key (e.g.
// {"a_b":1,"A":{"b":2}}, or a literal "a_0" next to an array "a"). Before
// this check the winner depended on Go map iteration order, so the same file
// could produce different values across runs. Collisions are always an
// error — there is no previous behavior worth preserving. Mirrors
// setFlatYAMLValue in yaml_flatten.go.
func setFlatJSONValue(result map[string]string, prefix, value string) error {
	if _, exists := result[prefix]; exists {
		return &JSONError{
			Path: MaskKey(prefix),
			Message: fmt.Sprintf(
				"flat-key collision on %q: two different source paths collapse to the same flattened key",
				MaskKey(prefix)),
			Err: ErrDuplicateKey,
		}
	}
	result[prefix] = value
	return nil
}

// JSON scalar literals for the flat fast path's token classification. The
// decode into map[string]json.RawMessage has already proven every value is
// well-formed JSON, so an exact literal match is a complete check.
var (
	jsonTrueToken  = []byte("true")
	jsonFalseToken = []byte("false")
	jsonNullToken  = []byte("null")
)

// tryFlattenFlatJSON flattens an object document whose every leaf is a JSON
// scalar without building the decoded interface{} tree. It returns
// (result, true, nil) on success and (nil, true, err) when the flat shape is
// confirmed but the in-flight entry limit trips (same canonical error the
// tree walk raises). Everything else — nested containers, a non-object root,
// a syntax error, trailing data, an unconvertible leaf — returns
// (nil, false, nil): the caller falls back to the tree path, which re-decodes
// and produces the canonical error for that input. The fast path is
// deliberately silent on every anomaly so the two paths cannot disagree on
// which failures mean what.
//
// Leaf conversion parity with flattenDecoded: strings unquote through
// encoding/json (identical escape handling), bools render FormatBool for
// both BoolAsString settings (a decoded bool has no raw text to preserve),
// null follows NullAsEmpty, and numbers convert to float64 first — the same
// rounding encoding/json's tree decode applies — then format through
// formatFloatLeaf (NumberAsString) or fmt.Sprintf("%v", ...) (not), so both
// settings produce exactly the strings the tree path stores.
//
// Duplicate keys cannot reach the per-key loop (the map decode resolves by
// last occurrence, matching DuplicateKeyInherit, and the FirstWins/Error
// policies were pre-scanned and rejected before this call). Uppercase
// folding, however, CAN collide two distinct raw keys ({"a_b":1,"A_B":2});
// when a store would overwrite an existing uppercase key the fast path
// bails to the tree walk, whose setFlatJSONValue raises the documented
// ErrDuplicateKey collision error — the same outcome the tree path already
// produces for {"a_b":1,"A":{"b":2}}.
func tryFlattenFlatJSON(data []byte, cfg JSONFlattenConfig, nodeCount, maxNesting int) (map[string]string, bool, error) {
	// A nested document (maxNesting > 1) can never take the fast path: every
	// value-decode attempt below succeeds on nested containers (strings and
	// RawMessage both accept them) and would double-decode before falling
	// back. The pre-scan already walked the document, so this gate is free.
	if maxNesting > 1 {
		return nil, false, nil
	}

	// Fastest shape first: every leaf is a JSON string — the dominant config
	// shape. Decoding straight into map[string]string lands keys and values
	// without the RawMessage double copy (token bytes, then unquoted string).
	// JSON null is excluded first: encoding/json decodes a null leaf into a
	// string target as the zero value WITHOUT an error, so a document with
	// null leaves would silently flatten them to "" instead of applying
	// NullAsEmpty. The bytes.Contains gate is conservative — "null" inside a
	// string value or key merely falls back to the raw-token path below.
	if !bytes.Contains(data, jsonNullToken) {
		var smap map[string]string
		if err := json.Unmarshal(data, &smap); err == nil {
			result := buildFlatResult(smap, cfg, nodeCount)
			if result == nil {
				return nil, false, nil
			}
			return result, true, nil
		}
	}

	var flat map[string]json.RawMessage
	if err := json.Unmarshal(data, &flat); err != nil {
		// Not decodable as an object of raw values: nested containers still
		// decode (RawMessage accepts any value), but non-object roots, syntax
		// errors and trailing data do not — the tree path owns all of them.
		return nil, false, nil
	}
	if flat == nil {
		// A literal `null` root decodes into a NIL map without error; the
		// loop below would store nothing and report an empty flat document.
		// Hand it to the tree path, whose root gate rejects it (a bare null
		// is not a configuration document).
		return nil, false, nil
	}

	// In-flight entry bound, evaluated before any leaf is stored. The tree
	// walk fails at the first leaf that would exceed the limit; a flat
	// document's leaf count is exactly len(flat), so the boundary is the same.
	if len(flat) > cfg.MaxEntries {
		return nil, true, jsonMaxEntriesError("", cfg.MaxEntries)
	}

	result := make(map[string]string, max(nodeCount/2, len(flat)))
	for key, raw := range flat {
		// The tree walk rejects an empty object key loudly (no storable flat
		// name); fall back so the canonical error comes from there.
		if key == "" {
			return nil, false, nil
		}

		// Classify the raw token by its first byte (RawMessage carries the
		// exact value bytes; leading whitespace cannot occur, but scanning
		// past it defensively costs nothing).
		b := raw
		for len(b) > 0 && (b[0] == ' ' || b[0] == '\t' || b[0] == '\r' || b[0] == '\n') {
			b = b[1:]
		}
		if len(b) == 0 {
			return nil, false, nil
		}

		var value string
		switch c := b[0]; {
		case c == '"':
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				// Malformed escape inside the string: the tree path raises the
				// canonical "invalid JSON syntax" error for the same input.
				return nil, false, nil
			}
			value = s
		case c == 't' || c == 'f':
			// A decoded JSON bool has no raw text to preserve — both
			// BoolAsString settings render the canonical form.
			if bytes.Equal(b, jsonTrueToken) {
				value = "true"
			} else if bytes.Equal(b, jsonFalseToken) {
				value = "false"
			} else {
				return nil, false, nil
			}
		case c == 'n':
			if !bytes.Equal(b, jsonNullToken) {
				return nil, false, nil
			}
			if cfg.NullAsEmpty {
				value = ""
			} else {
				value = "null"
			}
		case c == '-' || (c >= '0' && c <= '9'):
			// Round-trip through float64 exactly as the tree decode does —
			// ParseFloat's nearest-float64 rounding is what json.Unmarshal
			// applies — then format through the shared leaf renderer.
			f, err := strconv.ParseFloat(string(b), 64)
			if err != nil {
				// Range overflow (1e999): the tree decode rejects the same
				// number, so the canonical error belongs to that path.
				return nil, false, nil
			}
			if cfg.NumberAsString {
				value = formatFloatLeaf(f)
			} else {
				value = fmt.Sprintf("%v", f)
			}
		default:
			// '{' or '[' — a nested container: not a flat document.
			return nil, false, nil
		}

		result[ToUpperASCII(key)] = value
	}
	// Uppercase folding can collide two DISTINCT raw keys ({"a_b":1,"A_B":2}
	// both fold to A_B); storing both silently let map iteration order pick
	// the winner, and the dup pre-scan cannot see it because it compares raw
	// keys. Every raw key is unique, so a fold collision is exactly a size
	// shortfall — one len comparison, no per-key existence probe on the hot
	// path. Fall back to the tree path, which owns the canonical flat-key
	// collision error.
	if len(result) != len(flat) {
		return nil, false, nil
	}
	return result, true, nil
}

// buildFlatResult converts an already-decoded string-only flat object into
// the uppercased result map, applying the same entry bound and empty-key
// fallback contract as the raw-token path. A nil result signals "not
// flat-handleable": the tree path owns the outcome.
func buildFlatResult(smap map[string]string, cfg JSONFlattenConfig, nodeCount int) map[string]string {
	// In-flight entry bound, same boundary as the raw-token path.
	if len(smap) > cfg.MaxEntries {
		// Cannot return the error through this nil/nil channel; the caller
		// falls back and the tree path raises the same limit. Keeping the
		// channel simple beats threading a third state for a rare shape.
		return nil
	}
	result := make(map[string]string, max(nodeCount/2, len(smap)))
	for key, value := range smap {
		// The tree walk rejects an empty object key loudly; fall back so the
		// canonical error comes from there.
		if key == "" {
			return nil
		}
		result[ToUpperASCII(key)] = value
	}
	// Same uppercase-collision gate as the raw-token path, via the same
	// len-shortfall observation (raw keys are unique, so a size deficit is a
	// fold collision): two distinct raw keys folding to one uppercase key
	// must error via the tree path, not merge.
	if len(result) != len(smap) {
		return nil
	}
	return result
}

// Key construction goes through the shared builders in flatten_keys.go
// (buildFlatKey / buildFlatArrayIndex), invoked by flattenDecoded.
