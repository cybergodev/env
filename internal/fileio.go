// Provides file I/O utilities.

package internal

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// MarshalEnv converts a map to .env file format.
func MarshalEnv(m map[string]string, sorted bool) (string, error) {
	keys := make([]string, 0, len(m))

	// Calculate exact size needed to avoid grow calls
	totalSize := 0
	for k, v := range m {
		keys = append(keys, k)
		// key + '=' + escaped_value + '\n'
		// Estimate escape overhead: special chars might double in size
		estimatedValueLen := len(v)
		if needsEscapeEstimate(v) {
			estimatedValueLen = estimatedValueLen*2 + 2 // +2 for quotes
		}
		totalSize += len(k) + 1 + estimatedValueLen + 1 // key + = + value + \n
	}

	// SECURITY (SEC-06): reject keys that cannot survive a re-parse before
	// emitting anything. Validated in sorted key order: map iteration is
	// randomized, so with several offending keys the REPORTED error
	// alternated across runs (the emit loop already sorts when sorted=true).
	// When sorted=true the emit slice IS the validation order — one sorted
	// slice serves both; when sorted=false the emit order stays map-random
	// and validation runs over a separate sorted copy.
	if sorted {
		sort.Strings(keys)
	}
	validateKeys := keys
	if !sorted {
		validateKeys = slices.Sorted(maps.Keys(m))
	}
	for _, k := range validateKeys {
		if err := validateEnvKeyForMarshal(k); err != nil {
			return "", err
		}
	}

	buf := GetBuilder()
	defer PutBuilder(buf)
	buf.Grow(totalSize)

	for _, key := range keys {
		value := m[key]

		// Write directly to buffer to avoid intermediate allocations
		buf.WriteString(key)
		buf.WriteByte('=')
		if err := escapeValueToBuilder(buf, value); err != nil {
			return "", err
		}
		buf.WriteByte('\n')
	}

	return buf.String(), nil
}

// needsEscapeEstimate quickly checks if a value likely needs escaping.
// This is used for capacity estimation only. '$' counts because the SEC-009
// guard quotes any value containing it and escapes the dollar as two bytes.
func needsEscapeEstimate(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == ' ' || c == '\n' || c == '\r' || c == '\t' || c == '"' || c == '\'' || c == '#' || c == '\\' || c == '$' {
			return true
		}
	}
	return false
}

// coercesOnYamlReload reports whether the bare (unquoted) scalar text would
// not survive a reload under AllowYamlSyntax: TryParseYamlValueBytes collapses
// "null" and "~" to the EMPTY STRING (everything else — true/false and
// number-like text included — passes through unchanged), so exactly those two
// spellings must be quoted. Mirrors the intent of escapeYAMLValue's guard on
// the YAML writer side, narrowed to the .env reload path's real losses.
func coercesOnYamlReload(value string) bool {
	return value == "~" || EqualFoldASCII(value, "null")
}

// escapeValueToBuilder writes an escaped value directly to a strings.Builder.
// This avoids intermediate string allocations by combining the quoting check
// and escape counting into a single pass.
//
// SEC-06 (value side of the pre-emit gate): control characters outside the
// escape vocabulary (\n \r \t) cannot survive a re-parse — they are rejected
// here instead of being emitted raw into output the loader would refuse,
// mirroring validateEnvKeyForMarshal on the key side.
func escapeValueToBuilder(buf *strings.Builder, value string) error {
	// Single pass to check for quoting needs and count escapes
	needsQuoting := false
	escapeCount := 0

	for i := 0; i < len(value); i++ {
		c := value[i]
		switch c {
		case ' ', '#', '\'':
			needsQuoting = true
		case '\n', '\r', '\t':
			needsQuoting = true
			escapeCount++
		case '"':
			needsQuoting = true
			escapeCount++
		case '\\':
			// Backslash doesn't trigger quoting, but needs escape if quoting
			escapeCount++
		case '$':
			// Emitted as \$ when quoted — two bytes, same as the other escapes
			needsQuoting = true
			escapeCount++
		default:
			if (c < 0x20 && c != '\n' && c != '\r' && c != '\t') || c == 0x7F {
				return &MarshalError{
					Field:   "value",
					Message: fmt.Sprintf("value contains control byte 0x%02X that cannot be represented in .env output", c),
				}
			}
		}
	}

	// Values that TryParseYamlValueBytes collapses to the empty string on a
	// reload ("null" and "~") are quoted — quoting is always re-parseable,
	// mirroring escapeYAMLValue's guard, so a Marshal→Load round trip
	// survives AllowYamlSyntax configurations (DevelopmentConfig ships it
	// enabled).
	if !needsQuoting && coercesOnYamlReload(value) {
		needsQuoting = true
	}

	if !needsQuoting {
		if value == "" {
			buf.WriteString(`""`)
		} else {
			buf.WriteString(value)
		}
		return nil
	}

	// Pre-allocate space
	buf.Grow(len(value) + escapeCount + 2)

	buf.WriteByte('"')

	// Use byte-level iteration for ASCII performance
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch c {
		case '\n':
			buf.WriteString("\\n")
		case '\r':
			buf.WriteString("\\r")
		case '\t':
			buf.WriteString("\\t")
		case '"':
			buf.WriteString("\\\"")
		case '\\':
			buf.WriteString("\\\\")
		// SECURITY (SEC-009, CWE-150/74): an escaped dollar ("\$") is
		// preserved by the double-quoted parser as "$$" for the later
		// expansion pass, which folds it back to one literal dollar — a
		// value containing "$VAR" is quoted (case above) so the reference
		// survives a Marshal→Load round trip literally instead of being
		// re-expanded (see parseDoubleQuotedBytes).
		case '$':
			buf.WriteString(`\$`)
		default:
			buf.WriteByte(c)
		}
	}

	buf.WriteByte('"')
	return nil
}

// validateEnvKeyForMarshal reports whether key can be represented verbatim
// in .env output. Keys are never escaped (the .env parser does not support
// quoted keys), so a key that would change tokenization on re-parse must
// fail the marshal instead of producing output that re-parses as different
// — potentially attacker-chosen — lines (SEC-06, CWE-74).
//
// The character checks below are the syntactic half; the final gate is the
// reader's own key grammar (validateDefaultKeyScan, the same scan ValidateKey
// applies to every .env line). Without it a map holding a key the .env loader
// rejects — "apnews.com", "api-key", "user@host": all legal in the store,
// since Loader.Set and the structured formats accept the IsValidJSONKey space
// — marshaled successfully into a file this library then refused to load. The
// writer and the reader must agree on what a key may be (SEC-06).
func validateEnvKeyForMarshal(key string) error {
	if key == "" {
		return &MarshalError{Field: "key", Message: "key cannot be empty"}
	}
	// Hard key-length ceiling: the loader rejects keys over MaxKeyLength
	// (hard-capped at HardMaxKeyLength), so a longer key could never round-trip
	// (SEC-06). The .env writer has no nesting recursion, but the shared
	// ceiling keeps the three writers uniform.
	if len(key) > HardMaxKeyLength {
		return &MarshalError{Field: "key", Message: fmt.Sprintf("key exceeds the hard length limit (%d bytes) and cannot round-trip through marshal output", HardMaxKeyLength)}
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c < 0x20 || c == 0x7F {
			return &MarshalError{Field: "key", Message: "key contains control characters and cannot be represented in .env output"}
		}
		if c == '=' || c == ':' {
			return &MarshalError{Field: "key", Message: "key contains '=' or ':' and cannot be represented in .env output"}
		}
	}
	if key[0] == '#' {
		return &MarshalError{Field: "key", Message: "key starts with '#' and would be parsed as a comment"}
	}
	if strings.HasPrefix(key, "export ") {
		return &MarshalError{Field: "key", Message: `key starts with "export " and would be stripped on re-parse`}
	}
	if key[0] == ' ' || key[len(key)-1] == ' ' {
		return &MarshalError{Field: "key", Message: "key has leading or trailing whitespace, which would be trimmed on re-parse"}
	}
	if valid, _ := validateDefaultKeyScan(key); !valid {
		return &MarshalError{Field: "key", Message: "key does not match the .env key pattern (^[A-Za-z][A-Za-z0-9_]*$) and would be rejected on re-parse"}
	}
	return nil
}

// validateYAMLKeyForMarshal reports whether key can be represented verbatim
// as an unquoted YAML mapping key. A key is rejected when it contains
// control characters, a ':' that terminates the key token (followed by
// whitespace or end of key), a comment-starting '#' (at the start or after
// whitespace), an array-item prefix ("- "), or leading/trailing whitespace
// that would be trimmed on re-parse (SEC-06, CWE-74). The key must also
// satisfy the reader's structured key grammar (IsValidJSONKey), so the
// emitted file is one this library can load back (SEC-06).
func validateYAMLKeyForMarshal(key string) error {
	if key == "" {
		return &MarshalError{Field: "key", Message: "key cannot be empty"}
	}
	// Hard key-length ceiling: see validateEnvKeyForMarshal. This bound is
	// also a DoS stop here — nestFlatKey builds one nesting level per
	// '_'-separated key segment, so an uncapped key drives writeYAMLNode's
	// recursion (and encoding/json's) to an uncatchable fatal stack overflow.
	if len(key) > HardMaxKeyLength {
		return &MarshalError{Field: "key", Message: fmt.Sprintf("key exceeds the hard length limit (%d bytes) and cannot round-trip through marshal output", HardMaxKeyLength)}
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c < 0x20 || c == 0x7F {
			return &MarshalError{Field: "key", Message: "key contains control characters and cannot be represented in YAML output"}
		}
		if c == ':' && (i+1 == len(key) || key[i+1] == ' ' || key[i+1] == '\t') {
			return &MarshalError{Field: "key", Message: "key contains ':' followed by whitespace or end of key and cannot be represented in YAML output"}
		}
		if c == '#' && (i == 0 || key[i-1] == ' ' || key[i-1] == '\t') {
			return &MarshalError{Field: "key", Message: "key contains a comment-starting '#' and cannot be represented in YAML output"}
		}
	}
	if key[0] == '-' && len(key) > 1 && key[1] == ' ' {
		return &MarshalError{Field: "key", Message: `key starts with "- " and would be parsed as an array item`}
	}
	if key[0] == ' ' || key[len(key)-1] == ' ' {
		return &MarshalError{Field: "key", Message: "key has leading or trailing whitespace, which would be trimmed on re-parse"}
	}
	if !IsValidJSONKey(key) {
		return &MarshalError{Field: "key", Message: "key does not match the loader's key pattern (letters, digits, '_', '@', '-', '.') and would be rejected on re-parse"}
	}
	return nil
}

// validateJSONKeyForMarshal reports whether key can round-trip through JSON
// output. JSON can encode any key, but the library's own loader rejects
// flattened keys failing IsValidJSONKey (see the structured parsers), so
// emitting such a key would produce output the same library refuses to
// load — the inconsistency SEC-06 removed from the .env and YAML paths.
func validateJSONKeyForMarshal(key string) error {
	if key == "" {
		return &MarshalError{Field: "key", Message: "key cannot be empty"}
	}
	// Hard key-length ceiling: see validateYAMLKeyForMarshal — same SEC-06
	// round-trip bound and the same recursion-depth stop for the nested
	// tree this format builds.
	if len(key) > HardMaxKeyLength {
		return &MarshalError{Field: "key", Message: fmt.Sprintf("key exceeds the hard length limit (%d bytes) and cannot round-trip through marshal output", HardMaxKeyLength)}
	}
	if !IsValidJSONKey(key) {
		return &MarshalError{Field: "key", Message: "key cannot be represented in JSON output: fails the loader key pattern (letters, digits, '_', '@', '-', '.')"}
	}
	return nil
}

// MarshalFormat represents the output format for marshaling.
type MarshalFormat int

const (
	// FormatEnv outputs in .env file format.
	FormatEnv MarshalFormat = iota
	// FormatJSON outputs in JSON format.
	FormatJSON
	// FormatYAML outputs in YAML format.
	FormatYAML
)

// MarshalEnvAs converts a map to the specified format.
func MarshalEnvAs(m map[string]string, format MarshalFormat, sorted bool) (string, error) {
	switch format {
	case FormatEnv:
		return MarshalEnv(m, sorted)
	case FormatJSON:
		data, err := marshalToJSON(m, sorted)
		if err != nil {
			return "", err
		}
		return string(data), nil
	case FormatYAML:
		return marshalToYAML(m, sorted)
	default:
		return "", &MarshalError{
			Field:   "format",
			Message: fmt.Sprintf("unsupported format: %d", format),
		}
	}
}

// marshalToJSON converts a map to JSON format.
// For simple flat maps, outputs a simple JSON object.
// For nested keys (containing underscores), attempts to create nested structure.
func marshalToJSON(m map[string]string, sorted bool) ([]byte, error) {
	if len(m) == 0 {
		return []byte("{}"), nil
	}

	// SECURITY (SEC-06): reject keys and values that cannot survive a
	// re-parse before emitting anything, mirroring the .env and YAML writers.
	// Sorted key order keeps the REPORTED error deterministic when several
	// entries offend (map iteration is randomized).
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if err := validateJSONKeyForMarshal(k); err != nil {
			return nil, err
		}
		if err := validateJSONValueForMarshal(m[k]); err != nil {
			return nil, err
		}
	}

	// Build nested structure from flat map
	result := make(map[string]interface{})

	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	if sorted {
		sort.Strings(keys)
	}

	for _, key := range keys {
		value := m[key]
		setNestedValue(result, key, value)
	}

	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return nil, &MarshalError{
			Field:   "json",
			Message: fmt.Sprintf("failed to marshal JSON: %v", err),
		}
	}

	return data, nil
}

// nestFlatKey stores key/value in the tree by splitting on underscores, the
// exact inverse of the flatteners' buildFlatKey. Shared by the JSON and YAML
// writers so their nesting/conflict policy cannot drift (the drift shipped
// once as the JSON writer's missing empty-segment guard); only the leaf
// conversion differs, injected via leaf. Any unrepresentable shape — an empty
// segment (leading/trailing/double underscore), a scalar blocking the path,
// or a nested map already occupying the leaf — keeps the FULL flat key at the
// top level so the emitted file round-trips through the reader. Sorted input
// (the public Marshal paths always sort) processes a scalar prefix key before
// the longer keys that would nest under it, so the fallback is deterministic.
// UNSORTED CAVEAT: both conflict directions are hardened only for
// multi-segment keys, where the flat fallback lands in a different map entry
// than the occupied slot. A SINGLE-segment key ("A") arriving after a longer
// key nested through it ("A_B") occupies the same map entry, so the incoming
// scalar replaces the subtree — no per-call fallback can represent both
// values. Unreachable through the sorted production writers.
func nestFlatKey(m map[string]interface{}, key, value string, leaf func(string) interface{}) {
	parts := strings.Split(key, "_")
	for _, part := range parts {
		if part == "" {
			m[key] = leaf(value)
			return
		}
	}

	current := m

	for i := 0; i < len(parts)-1; i++ {
		part := parts[i]
		if _, exists := current[part]; !exists {
			current[part] = make(map[string]interface{})
		}
		if next, ok := current[part].(map[string]interface{}); ok {
			current = next
		} else {
			m[key] = leaf(value)
			return
		}
	}

	lastKey := parts[len(parts)-1]
	if _, isMap := current[lastKey].(map[string]interface{}); isMap {
		m[key] = leaf(value)
		return
	}
	current[lastKey] = leaf(value)
}

// setNestedValue nests for the JSON writer: leaf values go through
// inferJSONType (round-trip-safe number/bool typing).
func setNestedValue(m map[string]interface{}, key, value string) {
	nestFlatKey(m, key, value, inferJSONType)
}

// validateValueForMarshal rejects values containing bytes the loader's own
// baseline (badCharTable) rejects in every format — the value-side SEC-06
// gate shared by the JSON and YAML writers (.env enforces the same set inline
// in escapeValueToBuilder). One Marshal input therefore cannot pass one
// format and produce output the library then refuses to load: JSON can
// ENCODE \u0001, but the loader still rejects it post-decode, so the writer
// fails the marshal instead. \t \n \r pass — each writer represents them
// losslessly (escapes, literal blocks).
func validateValueForMarshal(value string) error {
	for i := 0; i < len(value); i++ {
		if c := value[i]; badCharTable[c] != 0 {
			return &MarshalError{
				Field:   "value",
				Message: fmt.Sprintf("value contains control byte 0x%02X that cannot round-trip through marshal output", c),
			}
		}
	}
	return nil
}

// validateJSONValueForMarshal is the JSON-specific value gate on top of the
// shared baseline: the loader's UTF-8 check is off by default (ValidateUTF8),
// so the store can hold invalid UTF-8, but encoding/json rewrites every
// invalid byte to U+FFFD on encode — a JSON Marshal→load cycle would
// silently return a different value (SEC-06). The YAML writer is
// byte-transparent, so it keeps accepting such values and the restriction
// stays scoped to the format that cannot represent them faithfully.
func validateJSONValueForMarshal(value string) error {
	if err := validateValueForMarshal(value); err != nil {
		return err
	}
	if !utf8.ValidString(value) {
		return &MarshalError{
			Field:   "value",
			Message: "value contains invalid UTF-8 that JSON marshal output would silently rewrite (U+FFFD), breaking the Marshal→load round-trip",
		}
	}
	return nil
}

// inferJSONType converts a string to a typed JSON value only when the
// conversion round-trips: the canonical re-rendering must equal the input
// string, so a Marshal→load cycle returns the original value ("7"→7,
// "0.1"→0.1). Non-canonical spellings ("007", "1.50", "1e3", "+5", "-0")
// stay strings, mirroring escapeYAMLValue, which quotes number-like YAML
// scalars for the same reason. "true"/"false" re-render identically and stay
// typed. "null" is NOT converted: JSON null reloads as "" (NullAsEmpty), so
// typing it would silently rewrite the value.
func inferJSONType(value string) interface{} {
	// Empty string
	if value == "" {
		return ""
	}

	// Boolean
	if value == "true" {
		return true
	}
	if value == "false" {
		return false
	}

	// Integer — only the canonical spelling, AND only when the JSON reader's
	// float64 decode (json.Unmarshal into interface{}) re-renders the SAME
	// value: beyond float64's exact-integer range (±2^53, e.g. nanosecond
	// timestamps) the Marshal→Load cycle silently mutates the value, so such
	// spellings stay strings.
	if i, err := strconv.ParseInt(value, 10, 64); err == nil && strconv.FormatInt(i, 10) == value {
		// Range guard before converting f back through int64: near MaxInt64
		// the float64(i) rounding can land on 2^63, where int64(f) is
		// implementation-defined (INT64_MIN wrap on amd64, saturation on
		// arm64) — the explicit bound makes the below-range decision
		// identical on every platform (see formatFloatLeaf).
		if f := float64(i); f >= -9223372036854775808.0 && f < 9223372036854775808.0 &&
			float64(int64(f)) == f && strconv.FormatInt(int64(f), 10) == value {
			return i
		}
		return value
	}

	// Float — only the canonical spelling, checked against the LOADER's
	// rendering: whole numbers reload via FormatInt (see flattenValue), so
	// "-0" must stay a string even though FormatFloat renders it verbatim
	// (it would reload as "0").
	if f, err := strconv.ParseFloat(value, 64); err == nil {
		// ParseFloat accepts Inf/NaN spellings that json.Marshal rejects;
		// keep them as strings so one exotic value cannot fail the whole
		// marshal (same guard as plainToJSON).
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return value
		}
		// Same exact-integer range guard as formatFloatLeaf: only an f inside
		// [-2^63, 2^63) may convert through int64.
		if f >= -9223372036854775808.0 && f < 9223372036854775808.0 && f == float64(int64(f)) {
			if strconv.FormatInt(int64(f), 10) == value {
				return f
			}
		} else if strconv.FormatFloat(f, 'f', -1, 64) == value {
			return f
		}
	}

	// String (default)
	return value
}

// marshalToYAML converts a map to YAML format.
// Flat underscore keys are re-nested into a hierarchical document (mirroring
// the JSON writer), and multi-line values are emitted as literal blocks (|).
// Keys whose underscore split contains an empty segment (leading/trailing/
// double underscores) cannot nest safely — YAML forbids the empty mapping
// keys they would produce — so they stay flat at the top level; nesting
// conflicts fall back the same way. Both fallbacks preserve the SEC-06
// round-trip guarantee: every emitted document loads back to the same map.
func marshalToYAML(m map[string]string, sorted bool) (string, error) {
	if len(m) == 0 {
		return "", nil
	}

	// SECURITY (SEC-06): reject keys and values that cannot survive a
	// re-parse before emitting anything. Sorted key order keeps the REPORTED
	// error deterministic when several entries offend (map iteration is
	// randomized).
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if err := validateYAMLKeyForMarshal(k); err != nil {
			return "", err
		}
		if err := validateValueForMarshal(m[k]); err != nil {
			return "", err
		}
	}

	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	if sorted {
		sort.Strings(keys)
	}

	tree := make(map[string]interface{}, len(m))
	for _, key := range keys {
		setNestedYAMLValue(tree, key, m[key])
	}

	buf := GetBuilder()
	defer PutBuilder(buf)
	if err := writeYAMLNode(buf, tree, 0); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// setNestedYAMLValue nests for the YAML writer: leaf values stay strings
// (YAML types them on read).
func setNestedYAMLValue(m map[string]interface{}, key, value string) {
	nestFlatKey(m, key, value, func(s string) interface{} { return s })
}

// writeYAMLNode emits one tree level with keys sorted for deterministic
// output. Scalar leaves end their line via writeYAMLScalar (which may open a
// literal block); map leaves recurse one indentation level deeper. Any other
// leaf type is an error, failing closed like the read-side flatteners do —
// today only strings can reach a leaf (setNestedYAMLValue's identity
// converter), and silently dropping a future typed leaf would lose data
// without a signal.
func writeYAMLNode(buf *strings.Builder, node map[string]interface{}, indent int) error {
	keys := make([]string, 0, len(node))
	for k := range node {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	pad := strings.Repeat("  ", indent)
	for _, k := range keys {
		switch v := node[k].(type) {
		case map[string]interface{}:
			buf.WriteString(pad)
			buf.WriteString(k)
			buf.WriteString(":\n")
			if err := writeYAMLNode(buf, v, indent+1); err != nil {
				return err
			}
		case string:
			buf.WriteString(pad)
			buf.WriteString(k)
			buf.WriteString(": ")
			writeYAMLScalar(buf, v, indent+1)
			buf.WriteByte('\n')
		default:
			return fmt.Errorf("marshal YAML: key %q has unsupported leaf type %T", k, v)
		}
	}
	return nil
}

// writeYAMLScalar writes v after "KEY: " on the current line. A multi-line
// value that qualifies becomes a literal block (|, |- or |+): the header ends
// the header line and each content line follows on its own indented line.
// Everything else goes through escapeYAMLValue's quoting rules.
func writeYAMLScalar(buf *strings.Builder, v string, indent int) {
	if header, lines, ok := yamlLiteralBlock(v, indent); ok {
		buf.WriteString(header)
		for _, line := range lines {
			buf.WriteByte('\n')
			buf.WriteString(line)
		}
		return
	}
	buf.WriteString(escapeYAMLValue(v))
}

// yamlLiteralBlock renders v as a literal block scalar for emission at the
// given content indentation. It returns ok=false when the value does not
// qualify — no newline, a carriage return (block content normalizes CRLF
// semantics), a whitespace-only content line (the reader classifies those as
// blank lines, which would lose the spaces), or nothing left after chomping
// (pure-newline values) — and the caller keeps the quoted form, which
// round-trips unconditionally.
//
// Chomping mirrors the reader: a single trailing newline uses the default
// clip (the reload adds it back), two or more use keep (+), none use strip
// (-).
func yamlLiteralBlock(v string, indent int) (header string, lines []string, ok bool) {
	if !strings.Contains(v, "\n") || strings.ContainsRune(v, '\r') {
		return "", nil, false
	}

	text := v
	chomp := ""
	trailingBlanks := 0
	switch {
	case strings.HasSuffix(text, "\n\n"):
		// Keep (+): the reader reloads one trailing newline per blank line
		// plus a final one, so every stripped newline beyond the first must
		// be materialized as an empty content line.
		chomp = "+"
		stripped := len(text) - len(strings.TrimRight(text, "\n"))
		text = strings.TrimRight(text, "\n")
		trailingBlanks = stripped - 1
	case strings.HasSuffix(text, "\n"):
		text = text[:len(text)-1] // clip (default): the reload adds it back
	default:
		chomp = "-"
	}
	if text == "" {
		return "", nil, false // pure newlines: no content lines to carry them
	}

	for _, line := range strings.Split(text, "\n") {
		// A whitespace-only content line reloads as a blank line and would
		// lose its spaces; only truly empty lines (interior blank lines)
		// survive the round trip.
		if line != "" && strings.Trim(line, " \t") == "" {
			return "", nil, false
		}
	}

	pad := strings.Repeat("  ", indent)
	leadingWS := false
	raw := strings.Split(text, "\n")
	for _, line := range raw {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			leadingWS = true
			break
		}
	}
	lines = make([]string, 0, len(raw)+trailingBlanks)
	for _, line := range raw {
		lines = append(lines, pad+line)
	}
	for i := 0; i < trailingBlanks; i++ {
		// Written as indentation-only lines: the reader classifies them as
		// blank lines and keep (+) re-materializes their newlines.
		lines = append(lines, pad)
	}
	// A content line with leading whitespace would inflate the reader's
	// auto-detected block indent (taken from the first content line) and eat
	// the line's own leading spaces. The explicit indentation indicator pins
	// the block indent to the writer's uniform two-space step, which the
	// reader resolves relative to the parent key's column.
	digit := ""
	if leadingWS {
		digit = "2"
	}
	header = "|" + chomp + digit
	return header, lines, true
}

// escapeYAMLValue escapes a value for YAML format.
func escapeYAMLValue(value string) string {
	if value == "" {
		return `""`
	}

	// Check if quoting is needed
	needsQuoting := false
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == ':' || c == '#' || c == '\n' || c == '\r' || c == '\t' ||
			c == '"' || c == '\'' || c == '[' || c == ']' || c == '{' || c == '}' {
			needsQuoting = true
			break
		}
	}

	// Quote scalars the YAML reader would type-coerce on the way back in
	// (null/~/true/false/numbers), so Marshal→Unmarshal round-trips unchanged.
	if EqualFoldASCII(value, "true") || EqualFoldASCII(value, "false") ||
		value == "null" || value == "~" || looksLikeNumber(value) {
		needsQuoting = true
	}

	// Also quote if it starts or ends with special characters. Leading/trailing
	// whitespace is stripped from plain-style scalars, so quoting is required
	// for the value to survive a round trip. The leading set must cover every
	// YAML indicator character: '&'/'*'/'!' are rejected outright by this
	// library's own reader, '|'/'>' followed by EOL scan as block scalars
	// ("A: |" reloads as an empty value), and '.'/'...' lexes as the document-
	// end marker ("A: ..." silently reloads as "") — an unquoted emit
	// previously broke the SEC-06 round-trip guarantee on the writer's own
	// output. '%'/'@'/'`'/','/'?' round-trip here but are indicators for
	// third-party parsers.
	last := len(value) - 1
	switch value[0] {
	case ' ', '\t', '-', '*', '&', '!', '|', '>', '%', '@', '`', ',', '?', '.':
		needsQuoting = true
	}
	if value[last] == ' ' || value[last] == '\t' {
		needsQuoting = true
	}

	if !needsQuoting {
		return value
	}

	// Escape and quote using pooled builder
	buf := GetBuilder()
	defer PutBuilder(buf)
	buf.Grow(len(value) + 10)
	buf.WriteByte('"')
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch c {
		case '\n':
			buf.WriteString("\\n")
		case '\r':
			buf.WriteString("\\r")
		case '\t':
			buf.WriteString("\\t")
		case '"':
			buf.WriteString("\\\"")
		case '\\':
			buf.WriteString("\\\\")
		default:
			buf.WriteByte(c)
		}
	}
	buf.WriteByte('"')
	return buf.String()
}
