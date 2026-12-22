// Provides internal struct marshaling utilities.

package internal

import (
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

// ============================================================================
// Panic containment for struct-field (un)marshaler callbacks (SEC-003)
// ============================================================================

// The safe* helpers below mirror the root package's component wrappers (see
// recovering.go) and internal.safeHandlerLog: struct-field marshalers are
// user-supplied code reached reflectively, and a panic in them surfaces as an
// error from the public API (ParseInto, UnmarshalInto, Marshal, MarshalStruct)
// instead of crashing the process. The stack is included so the user-code
// fault stays debuggable.

// PanicError renders a recovered panic as an error: component name, panic
// value, and stack. Shared by every internal user-callback containment
// wrapper so the error format cannot drift between them; the root package
// keeps its own unexported copy of the same shape.
func PanicError(component string, r any) error {
	return fmt.Errorf("%s panicked: %v\n%s", component, r, debug.Stack())
}

// safeMarshalText invokes a TextMarshaler with panic containment.
func safeMarshalText(m encoding.TextMarshaler) (data []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			data, err = nil, PanicError("MarshalText callback", r)
		}
	}()
	return m.MarshalText()
}

// safeMarshalJSON invokes a json.Marshaler with panic containment.
func safeMarshalJSON(m json.Marshaler) (data []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			data, err = nil, PanicError("MarshalJSON callback", r)
		}
	}()
	return m.MarshalJSON()
}

// safeUnmarshalText invokes a TextUnmarshaler with panic containment.
func safeUnmarshalText(u encoding.TextUnmarshaler, text []byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = PanicError("UnmarshalText callback", r)
		}
	}()
	return u.UnmarshalText(text)
}

// Struct converts a struct to environment variables.
// Struct fields can be tagged with `env:"KEY"` to specify the env variable name.
// Nested structs are flattened with underscore-separated keys.
func Struct(v interface{}, prefix string) (map[string]string, error) {
	return marshalStruct(v, prefix, 0)
}

// structTagInfo carries the resolved struct-tag data for one field.
type structTagInfo struct {
	// key is the mapping key supplied by the highest-priority tag layer that
	// carries a non-empty name; empty when every layer is absent or nameless
	// (the caller then falls back to the uppercased field name).
	key string
	// skip reports a "-" marker at the first layer that carries a tag.
	skip bool
	// inline reports a yaml `,inline` option: struct-kind fields merge into
	// the parent key space instead of nesting under the field name.
	inline bool
	// omitempty reports a yaml/json `,omitempty` option: marshal omits the
	// field when its value is the zero value (in addition to the standing
	// rule of omitting values that marshal to "").
	omitempty bool
}

// structTagKey resolves a field's mapping key through the tag chain
// env → yaml → json → (caller's) uppercased field name:
//
//   - `env:"KEY"` wins outright; the inline `,envDefault:V` form is stripped.
//   - `yaml:"name"` and `json:"name"` are honored when no env name applies
//     (options after the first comma are ignored except yaml/json's
//     `,inline` / `,omitempty`).
//   - a "-" marker at the first layer that carries a tag skips the field.
//   - a tag with an empty name (`env:""`, `yaml:",omitempty"`) falls through
//     to the next layer; its options are ignored.
//
// The resolution only picks the key NAME. Case handling is left to the
// lookup layer (LookupInMap resolves case-insensitively), so camelCase
// yaml/json names match the uppercased flattened keys a structured file
// produces, as long as the underscores line up.
func structTagKey(fieldType reflect.StructField) structTagInfo {
	// pending carries the options of a nameless yaml tag (`yaml:",inline"` —
	// the canonical inline spelling has no name) so they still apply to the
	// field, whichever layer finally supplies the key.
	pending := structTagInfo{}

	if tag := fieldType.Tag.Get("env"); tag != "" {
		if tag == "-" {
			return structTagInfo{skip: true}
		}
		// The inline default form `KEY,envDefault:VALUE` contributes KEY only;
		// structInto parses the same form for the default value.
		if idx := strings.Index(tag, ",envDefault:"); idx >= 0 {
			tag = tag[:idx]
		}
		// A nameless env tag (`env:""`, `env:",omitempty"`) falls through to
		// the next layer — a tag still starting with ',' after the
		// envDefault strip is options-only, and returning it as the key
		// previously minted literal ",OMITFIELD"-style keys.
		if tag != "" && !strings.HasPrefix(tag, ",") {
			return structTagInfo{key: tag}
		}
	}

	if tag := fieldType.Tag.Get("yaml"); tag != "" {
		if tag == "-" {
			return structTagInfo{skip: true}
		}
		name, inline, omitempty := splitTagOptions(tag)
		if name != "" {
			return structTagInfo{key: name, inline: inline, omitempty: omitempty}
		}
		pending = structTagInfo{inline: inline, omitempty: omitempty}
	}

	if tag := fieldType.Tag.Get("json"); tag != "" {
		if tag == "-" {
			return structTagInfo{skip: true}
		}
		name, _, _ := splitTagOptions(tag)
		if name != "" {
			info := pending
			info.key = name
			return info
		}
	}

	return pending
}

// splitTagOptions splits a struct tag value ("name,opt1,opt2") into its name
// and the inline/omitempty flags. Unknown options are ignored.
func splitTagOptions(tag string) (name string, inline, omitempty bool) {
	parts := strings.Split(tag, ",")
	name = parts[0]
	for _, opt := range parts[1:] {
		switch opt {
		case "inline":
			inline = true
		case "omitempty":
			omitempty = true
		}
	}
	return name, inline, omitempty
}

// joinFieldErrors builds the aggregate for one struct level. Inner
// aggregates (from nested recursion) are appended as single entries so each
// nested struct's failures stay attributed to their path.
func joinFieldErrors(errs []error) error {
	if len(errs) == 0 {
		return nil
	}
	return &TypeError{Errors: errs}
}

// maxStructNestingDepth bounds struct-reflection recursion on both the
// marshal and unmarshal sides. Real config structs nest far below this (the
// JSON/YAML flatten default depth is 16); the cap exists solely to turn a
// cyclic value (marshal: a non-nil pointer field reaching back into the
// value graph) or a self-referential type (unmarshal: StructInto allocates
// nil pointer fields before recursing, so recursion never terminates on
// types like `type Node struct{ Next *Node }`) from an unrecoverable
// fatal out-of-memory crash into a *MarshalError.
const maxStructNestingDepth = 100

// errStructDepthExceeded is returned when struct-reflection recursion
// exceeds maxStructNestingDepth. The prefix (the flattened key path
// accumulated at that depth) names the subtree, so a genuinely too-deep
// acyclic struct is debuggable, not just cyclic ones.
//
// SECURITY (SEC-005): the prefix is a real key path — for a sensitive
// subtree it names the secret's location in plain text, and it can run long
// (one segment per nesting level). It is therefore masked like every other
// externally visible key (DefaultMaskKey); callers needing the exact path
// for debugging can reconstruct it from their own struct definition.
func errStructDepthExceeded(prefix string) error {
	field := "value"
	if prefix != "" {
		field = DefaultMaskKey(prefix)
	}
	return &MarshalError{
		Field:   field,
		Message: fmt.Sprintf("maximum struct nesting depth (%d) exceeded; possible cyclic reference", maxStructNestingDepth),
	}
}

func marshalStruct(v interface{}, prefix string, depth int) (map[string]string, error) {
	if depth > maxStructNestingDepth {
		return nil, errStructDepthExceeded(prefix)
	}
	if v == nil {
		return nil, nil
	}

	val := reflect.ValueOf(v)
	if val.Kind() == reflect.Pointer {
		if val.IsNil() {
			return nil, nil
		}
		val = val.Elem()
	}

	if val.Kind() != reflect.Struct {
		return nil, &MarshalError{
			Field:   "value",
			Message: "expected struct or pointer to struct",
		}
	}

	// Pre-allocate result map based on struct field count as a lower bound estimate
	typ := val.Type()
	result := make(map[string]string, val.NumField())

	// Field conversion failures are collected across the whole struct and
	// returned together as a *TypeError; on error NO map is returned
	// (all-or-nothing), unlike the unmarshal side's partial fill.
	var fieldErrs []error

	for i := 0; i < val.NumField(); i++ {
		field := val.Field(i)
		fieldType := typ.Field(i)

		// Skip unexported fields
		if !field.CanInterface() {
			continue
		}

		// Resolve the mapping key through the tag chain env → yaml → json →
		// uppercased field name (see structTagKey).
		info := structTagKey(fieldType)
		if info.skip {
			continue
		}
		key := info.key
		if key == "" {
			key = ToUpperASCII(fieldType.Name)
		}
		if prefix != "" {
			key = buildPrefixedKey(prefix, key)
		}

		// Handle nested structs — except struct kinds implementing
		// encoding.TextMarshaler (time.Time is the canonical case): those
		// are scalar-like and fall through to valueToString's marshaler
		// branch, which field recursion made unreachable (recursing walked
		// their unexported internals and silently contributed nothing).
		// A yaml `,inline` field merges into the parent key space: the
		// recursion carries the parent's prefix instead of nesting under the
		// field name.
		nestedPrefix := key
		if info.inline {
			nestedPrefix = prefix
		}
		if field.Kind() == reflect.Struct && !implementsTextMarshaler(field) {
			nested, err := marshalStruct(field.Interface(), nestedPrefix, depth+1)
			if err != nil {
				fieldErrs = append(fieldErrs, err)
				continue
			}
			if err := mergeStructKeys(result, nested, fieldType.Name); err != nil {
				fieldErrs = append(fieldErrs, err)
				continue
			}
			continue
		}

		// Handle pointers to structs (same TextMarshaler exemption: a
		// *time.Time passes the probe through its value-receiver methods)
		if field.Kind() == reflect.Pointer && !field.IsNil() {
			if field.Elem().Kind() == reflect.Struct && !implementsTextMarshaler(field) {
				nested, err := marshalStruct(field.Elem().Interface(), nestedPrefix, depth+1)
				if err != nil {
					fieldErrs = append(fieldErrs, err)
					continue
				}
				if err := mergeStructKeys(result, nested, fieldType.Name); err != nil {
					fieldErrs = append(fieldErrs, err)
					continue
				}
				continue
			}
		}

		// Convert value to string
		strVal, err := valueToString(field)
		if err != nil {
			fieldErrs = append(fieldErrs, fmt.Errorf("field %s: %w", fieldType.Name, err))
			continue
		}

		// Values that marshal to "" are omitted (empty strings, nil pointers,
		// empty slices); an explicit yaml/json `,omitempty` additionally
		// drops zero scalar values (0, false, zero time.Duration).
		if strVal == "" {
			continue
		}
		if info.omitempty && field.IsZero() {
			continue
		}
		// Same collision gate as the nested merge below: a leaf field whose
		// flattened key collides with an already-merged nested subtree (sibling
		// A_B next to nested A) used to overwrite the loser silently.
		if _, exists := result[key]; exists {
			fieldErrs = append(fieldErrs, fmt.Errorf("field %s: flattened key %q collides with another field's key",
				fieldType.Name, MaskKey(key)))
			continue
		}
		result[key] = strVal
	}

	if err := joinFieldErrors(fieldErrs); err != nil {
		return nil, err
	}
	return result, nil
}

// mergeStructKeys merges a nested struct's flattened keys into result and
// rejects flat-key collisions: a sibling `A_B` field (flat or tagged) next to
// a nested `A` struct collapses both onto A_B, and plain map assignment
// resolved the winner by field-declaration order with the losers vanishing
// silently — the same nondeterministic-merge class the file flatteners reject
// loudly via setFlatJSONValue/setFlatYAMLValue. Marshal now names the
// colliding key and the owning field instead.
func mergeStructKeys(result map[string]string, nested map[string]string, fieldName string) error {
	for k, v := range nested {
		if _, exists := result[k]; exists {
			return fmt.Errorf("field %s: flattened key %q collides with another field's key",
				fieldName, MaskKey(k))
		}
		result[k] = v
	}
	return nil
}

// StructInto populates a struct from environment variables.
// Struct fields can be tagged with `env:"KEY"` to specify the env variable name.
// Optional `envDefault:"value"` sets a default if the key is not found.
// Also supports inline format: `env:"KEY,envDefault:VALUE"`.
//
// Recursion is bounded by maxStructNestingDepth: a self-referential struct
// type returns a *MarshalError instead of recursing (and allocating) forever.
func StructInto(data map[string]string, val reflect.Value, prefix string) error {
	_, err := structInto(data, val, prefix, 0)
	return err
}

// structInto recurses over val's fields; matched reports whether any leaf
// key under this subtree was actually present in data (defaults do not
// count). The pointer branch uses it to allocate a nil nested-struct
// pointer only when the input addresses the subtree, so an absent subtree
// leaves the pointer nil — the encoding/json and yaml.v3 contract, and the
// mirror of marshalStruct omitting nil pointers (stable round-trip).
func structInto(data map[string]string, val reflect.Value, prefix string, depth int) (bool, error) {
	if depth > maxStructNestingDepth {
		return false, errStructDepthExceeded(prefix)
	}
	typ := val.Type()
	matched := false

	// Field failures are collected across the whole struct and returned
	// together as a *TypeError: every remaining field is still populated
	// (partial fill, mirroring yaml.v3), and errors.As/Is reach each
	// individual field error through the aggregate's Unwrap.
	var fieldErrs []error

	for i := 0; i < val.NumField(); i++ {
		field := val.Field(i)
		fieldType := typ.Field(i)

		// Skip unexported fields
		if !field.CanSet() {
			continue
		}

		// Resolve the mapping key through the tag chain env → yaml → json →
		// uppercased field name (see structTagKey). The inline
		// `,envDefault:` default is an env-tag concept and is parsed from
		// the env tag independently of which layer supplied the key.
		info := structTagKey(fieldType)
		if info.skip {
			continue
		}
		key := info.key

		defaultVal := fieldType.Tag.Get("envDefault")
		if tag := fieldType.Tag.Get("env"); strings.Contains(tag, ",envDefault:") {
			parts := strings.SplitN(tag, ",envDefault:", 2)
			if len(parts) > 1 && defaultVal == "" {
				defaultVal = parts[1]
			}
		}

		// Determine the key
		if key == "" {
			key = ToUpperASCII(fieldType.Name)
		}
		if prefix != "" {
			key = buildPrefixedKey(prefix, key)
		}

		// Nested fields nest under this field's key, accumulating the outer
		// prefix — mirroring marshalStruct and the JSON/YAML flatteners so an
		// untagged Inner{Host} round-trips through INNER_HOST in both
		// directions. A yaml `,inline` field merges into the parent key
		// space: the recursion carries the parent's prefix unchanged.
		nestedPrefix := key
		if info.inline {
			nestedPrefix = prefix
		}

		// Handle nested structs — except struct kinds implementing
		// encoding.TextUnmarshaler (time.Time): those are scalar-like and
		// fall through to the leaf path below, whose setFieldValue
		// TextUnmarshaler branch was unreachable for struct kinds (recursion
		// walked unexported internals and silently matched nothing).
		if field.Kind() == reflect.Struct && !implementsTextUnmarshaler(field) {
			m, err := structInto(data, field, nestedPrefix, depth+1)
			if err != nil {
				fieldErrs = append(fieldErrs, err)
			}
			if m {
				matched = true
			}
			continue
		}

		// Handle pointers (same TextUnmarshaler exemption: a *time.Time
		// matches through its pointer method set and is set as a leaf)
		if field.Kind() == reflect.Pointer {
			if field.Type().Elem().Kind() == reflect.Struct && !implementsTextUnmarshaler(field) {
				// Create new struct if needed, but only keep it when the
				// input actually addresses the subtree: a nil pointer with
				// no matching key stays nil (json/yaml semantics; the
				// scratch allocation is undone below).
				allocated := false
				if field.IsNil() {
					field.Set(reflect.New(field.Type().Elem()))
					allocated = true
				}
				m, err := structInto(data, field.Elem(), nestedPrefix, depth+1)
				if err != nil {
					fieldErrs = append(fieldErrs, err)
				}
				if m {
					matched = true
				} else if allocated {
					field.Set(reflect.Zero(field.Type()))
				}
				continue
			}
		}

		// Leaf path: non-struct fields, and struct kinds diverted from the
		// recursion branches above by the TextUnmarshaler probes.

		// Gets value from data using case-insensitive and dot-notation resolution
		value, ok := LookupInMap(data, key)
		if !ok {
			if defaultVal != "" {
				value = defaultVal
			} else {
				continue
			}
		} else {
			matched = true
		}

		// Set the value
		if err := setFieldValue(field, value); err != nil {
			fieldErrs = append(fieldErrs, fmt.Errorf("field %s: %w", fieldType.Name, err))
		}
	}

	return matched, joinFieldErrors(fieldErrs)
}

// valueToString converts a reflect.Value to a string for env format.
func valueToString(v reflect.Value) (string, error) {
	// Handle nil
	if !v.IsValid() {
		return "", nil
	}

	// A nil pointer cannot serve its marshaler methods: the interface probe
	// succeeds (a nil *time.Time matches TextMarshaler through its
	// value-receiver method set), but calling the method dereferences the
	// nil pointer and panics. Render as empty — marshalStruct omits empty
	// values, matching the documented nil-pointer omission.
	if v.Kind() == reflect.Pointer && v.IsNil() {
		return "", nil
	}

	// Handle interfaces
	if v.CanInterface() {
		// Check for TextMarshaler
		if tm, ok := v.Interface().(encoding.TextMarshaler); ok {
			data, err := safeMarshalText(tm)
			if err != nil {
				return "", err
			}
			return string(data), nil
		}

		// Check for JSON marshaler for complex types
		if jm, ok := v.Interface().(json.Marshaler); ok {
			data, err := safeMarshalJSON(jm)
			if err != nil {
				return "", err
			}
			return string(data), nil
		}
	}

	// Interface-kind values the marshaler probes did not catch: unwrap the
	// dynamic value and render it (an `any` field holding a string/int
	// previously fell to "unsupported type: interface", failing the whole
	// marshal). A nil interface renders empty, like a nil pointer.
	if v.Kind() == reflect.Interface {
		if v.IsNil() {
			return "", nil
		}
		return valueToString(v.Elem())
	}

	// Handle based on kind
	switch v.Kind() {
	case reflect.String:
		return v.String(), nil
	case reflect.Bool:
		return strconv.FormatBool(v.Bool()), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		// Special case for time.Duration
		if v.Type().String() == "time.Duration" {
			return v.Interface().(time.Duration).String(), nil
		}
		return strconv.FormatInt(v.Int(), 10), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(v.Uint(), 10), nil
	case reflect.Float32, reflect.Float64:
		// Format at the field's own precision: a float32 rendered at 64-bit
		// precision carries double-precision noise (float32(0.1) would print
		// as "0.10000000149011612").
		bitSize := 64
		if v.Kind() == reflect.Float32 {
			bitSize = 32
		}
		return strconv.FormatFloat(v.Float(), 'f', -1, bitSize), nil
	case reflect.Slice:
		// Handle []byte — render as comma-separated decimals, the exact form
		// setSliceValue's Uint8 branch parses back. The previous raw-string
		// rendering ("hello" → "hello") made Struct→StructInto on the same
		// []byte field fail with "invalid unsigned integer value".
		if v.Type().Elem().Kind() == reflect.Uint8 {
			raw := v.Bytes()
			if len(raw) == 0 {
				return "", nil
			}
			sb := GetBuilder()
			defer PutBuilder(sb)
			for i, b := range raw {
				if i > 0 {
					sb.WriteByte(',')
				}
				sb.WriteString(strconv.FormatUint(uint64(b), 10))
			}
			return sb.String(), nil
		}
		// Handle string slices - use builder for efficiency
		if v.Type().Elem().Kind() == reflect.String {
			n := v.Len()
			if n == 0 {
				return "", nil
			}
			// Use pooled builder to avoid allocation
			sb := GetBuilder()
			defer PutBuilder(sb)
			for i := 0; i < n; i++ {
				elem := v.Index(i).String()
				if i > 0 {
					sb.WriteByte(',')
				}
				// Quote elements containing the list separator or a quote
				// mark so SplitQuotedComma reassembles them as one element
				// on the way back — unquoted, "a,b" would read back as two
				// elements (silent data corruption). Leading/trailing
				// whitespace also requires quoting: the unmarshal side trims
				// unquoted elements, so "a " would silently round-trip to "a".
				if strings.ContainsAny(elem, ",\"") || elem != strings.TrimSpace(elem) {
					sb.WriteByte('"')
					for j := 0; j < len(elem); j++ {
						if c := elem[j]; c == '"' || c == '\\' {
							sb.WriteByte('\\')
						}
						sb.WriteByte(elem[j])
					}
					sb.WriteByte('"')
				} else {
					sb.WriteString(elem)
				}
			}
			return sb.String(), nil
		}
		// Handle []time.Duration — rendered via Duration.String(), the exact
		// form setSliceValue's duration branch parses back. Previously this
		// fell to "unsupported slice type" while GetSlice[time.Duration]
		// parsed the same value fine (the same layer inconsistency the bool
		// grammar unification removed).
		if v.Type().Elem().String() == "time.Duration" {
			n := v.Len()
			if n == 0 {
				return "", nil
			}
			sb := GetBuilder()
			defer PutBuilder(sb)
			for i := 0; i < n; i++ {
				if i > 0 {
					sb.WriteByte(',')
				}
				sb.WriteString(time.Duration(v.Index(i).Int()).String())
			}
			return sb.String(), nil
		}
		return "", &MarshalError{
			Field:   "slice",
			Message: "unsupported slice type",
		}
	case reflect.Pointer:
		if v.IsNil() {
			return "", nil
		}
		return valueToString(v.Elem())
	default:
		return "", &MarshalError{
			Field:   "value",
			Message: fmt.Sprintf("unsupported type: %s", v.Kind()),
		}
	}
}

// implementsTextMarshaler reports whether v's value implements
// encoding.TextMarshaler. Struct-kind fields implementing it (time.Time is
// the canonical case) are scalar-like: they take valueToString's marshaler
// branch instead of field recursion, which walks their internals and
// silently contributes nothing.
func implementsTextMarshaler(v reflect.Value) bool {
	if !v.CanInterface() {
		return false
	}
	_, ok := v.Interface().(encoding.TextMarshaler)
	return ok
}

// implementsTextUnmarshaler reports whether field can be populated from text
// via encoding.TextUnmarshaler. For value fields the method lives on the
// pointer receiver (time.Time), so the probe uses Addr; for pointer fields
// it is already in the value's own method set.
func implementsTextUnmarshaler(field reflect.Value) bool {
	if field.Kind() == reflect.Pointer {
		if !field.CanInterface() {
			return false
		}
		_, ok := field.Interface().(encoding.TextUnmarshaler)
		return ok
	}
	if !field.CanAddr() || !field.Addr().CanInterface() {
		return false
	}
	_, ok := field.Addr().Interface().(encoding.TextUnmarshaler)
	return ok
}

// convError converts a strconv/time conversion error into a MarshalError
// that does not echo the offending input value. Raw strconv and
// time.ParseDuration errors embed the input in their message (e.g.
// `strconv.ParseInt: parsing "<secret>": invalid syntax`), so returning
// them from ParseInto/UnmarshalInto leaks the value into logs and error
// reports whenever the caller prints the error (SEC-01, CWE-209).
// The failure reason is preserved; the value is not.
func convError(kind string, err error) error {
	msg := "invalid " + kind + " value"
	var ne *strconv.NumError
	if errors.As(err, &ne) && ne.Err == strconv.ErrRange {
		msg += ": value out of range"
	}
	return &MarshalError{Field: kind, Message: msg}
}

// setFieldValue sets a struct field from a string value.
func setFieldValue(field reflect.Value, value string) error {
	if value == "" && field.Kind() != reflect.String {
		return nil // Don't set empty values for non-string fields
	}

	// Handle pointer types
	if field.Kind() == reflect.Pointer {
		if field.IsNil() {
			field.Set(reflect.New(field.Type().Elem()))
		}
		return setFieldValue(field.Elem(), value)
	}

	// Check for TextUnmarshaler
	if field.CanAddr() {
		if tu, ok := field.Addr().Interface().(encoding.TextUnmarshaler); ok {
			return safeUnmarshalText(tu, []byte(value))
		}
	}

	// Handle based on kind
	switch field.Kind() {
	case reflect.String:
		field.SetString(value)
	case reflect.Bool:
		// Library-wide boolean grammar (yes/no/on/off/...), the same one
		// GetBool accepts — the strict strconv grammar here previously made
		// DEBUG=yes an error through ParseInto while GetBool parsed it fine.
		b, ok := ParseBoolLoose(value)
		if !ok {
			return convError("boolean", strconv.ErrSyntax)
		}
		field.SetBool(b)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		// Special case for time.Duration
		if field.Type().String() == "time.Duration" {
			d, err := time.ParseDuration(value)
			if err != nil {
				return convError("duration", err)
			}
			field.SetInt(int64(d))
			return nil
		}
		// Parse with the field's actual bit width: reflect's SetInt converts
		// like a C cast, so parsing at 64 bits would silently truncate
		// out-of-range values (300 → 44 in an int8 field) instead of failing.
		i, err := strconv.ParseInt(value, 10, field.Type().Bits())
		if err != nil {
			return convError("integer", err)
		}
		field.SetInt(i)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		// Same bit-width rule as the signed case (SetUint silently wraps).
		u, err := strconv.ParseUint(value, 10, field.Type().Bits())
		if err != nil {
			return convError("unsigned integer", err)
		}
		field.SetUint(u)
	case reflect.Float32, reflect.Float64:
		// Parse at the field's bit width, mirroring the integer rule above:
		// SetFloat silently converts like a C cast, so a value that fits
		// float64 but overflows float32 ("1e39") would become +Inf instead
		// of failing. ParseFloat's bitSize handles that finite overflow
		// (ErrRange); the literal spellings "inf"/"NaN" parse WITHOUT an
		// error and are rejected here instead — matching parseFloat64, so
		// the struct path and GetFloat64 agree that a non-finite float is a
		// malformed value.
		f, err := strconv.ParseFloat(value, field.Type().Bits())
		if err != nil {
			return convError("float", err)
		}
		if math.IsInf(f, 0) || math.IsNaN(f) {
			return convError("float", strconv.ErrRange)
		}
		field.SetFloat(f)
	case reflect.Slice:
		return setSliceValue(field, value)
	case reflect.Interface:
		// The env grammar is string-based, so an interface field (e.g.
		// `any`) stores the string itself when the interface admits it —
		// the unmarshal mirror of valueToString's interface unwrap, keeping
		// Struct→StructInto round-trips working. A constrained interface
		// (io.Reader-style) cannot be fabricated from a string and stays
		// an error rather than a reflect.Set panic on the incompatible type.
		sv := reflect.ValueOf(value)
		if !sv.Type().AssignableTo(field.Type()) {
			return &MarshalError{
				Field:   "value",
				Message: fmt.Sprintf("interface type %s cannot hold a string value", field.Type()),
			}
		}
		field.Set(sv)
	default:
		return &MarshalError{
			Field:   "value",
			Message: fmt.Sprintf("unsupported type: %s", field.Kind()),
		}
	}

	return nil
}

// setSliceValue handles setting slice fields from comma-separated values.
func setSliceValue(field reflect.Value, value string) error {
	if value == "" {
		return nil
	}

	parts, quoted := SplitQuotedCommaParts(value)
	slice := reflect.MakeSlice(field.Type(), len(parts), len(parts))

	elemKind := field.Type().Elem().Kind()

	for i, part := range parts {
		// Trim only unquoted elements: grouping quotes exist to preserve
		// significant leading/trailing whitespace, which a blanket trim
		// silently stripped ("a , b" round-tripped as ["a","b"]).
		if !quoted[i] {
			part = strings.TrimSpace(part)
		}
		switch elemKind {
		case reflect.String:
			slice.Index(i).SetString(part)
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			// time.Duration elements parse as durations — the same special
			// case setFieldValue applies to scalar fields, keeping the
			// struct-mapping layer at parity with GetSlice's element
			// grammar.
			if field.Type().Elem().String() == "time.Duration" {
				d, derr := time.ParseDuration(part)
				if derr != nil {
					return convError("duration", derr)
				}
				slice.Index(i).SetInt(int64(d))
				continue
			}
			// Bit width of the element type — parsing at the element's own
			// width makes out-of-range values an error instead of a silent
			// truncate on Set (same rationale as setFieldValue). Bits() is
			// only valid for arithmetic types, so it must stay inside the
			// numeric branches — calling it for []string panics.
			n, err := strconv.ParseInt(part, 10, field.Type().Elem().Bits())
			if err != nil {
				return convError("integer", err)
			}
			slice.Index(i).SetInt(n)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			n, err := strconv.ParseUint(part, 10, field.Type().Elem().Bits())
			if err != nil {
				return convError("unsigned integer", err)
			}
			slice.Index(i).SetUint(n)
		case reflect.Bool:
			b, ok := ParseBoolLoose(part)
			if !ok {
				return convError("boolean", strconv.ErrSyntax)
			}
			slice.Index(i).SetBool(b)
		case reflect.Float32, reflect.Float64:
			// Element bit width, same rationale as the scalar float branch —
			// including the non-finite literal rejection.
			f, err := strconv.ParseFloat(part, field.Type().Elem().Bits())
			if err != nil {
				return convError("float", err)
			}
			if math.IsInf(f, 0) || math.IsNaN(f) {
				return convError("float", strconv.ErrRange)
			}
			slice.Index(i).SetFloat(f)
		default:
			return &MarshalError{
				Field:   "slice",
				Message: fmt.Sprintf("unsupported slice element type: %s", elemKind),
			}
		}
	}

	field.Set(slice)
	return nil
}

// buildPrefixedKey joins prefix and key with underscore.
// Uses stack-allocated buffer for short keys to avoid heap allocation.
func buildPrefixedKey(prefix, key string) string {
	if prefix == "" {
		return key
	}
	totalLen := len(prefix) + 1 + len(key)
	if totalLen <= 64 {
		var buf [64]byte
		n := copy(buf[:], prefix)
		buf[n] = '_'
		n++
		n += copy(buf[n:], key)
		return string(buf[:n])
	}
	return prefix + "_" + key
}
