package env

import (
	"errors"

	ierrors "github.com/cybergodev/env/internal"
)

// Sentinel errors provide simple error comparison using errors.Is().
var (
	// ErrFileNotFound indicates the specified file does not exist.
	ErrFileNotFound = errors.New("file not found")

	// ErrAuditFailed indicates an audit event was lost while fail-closed
	// auditing (Config.AuditFailClosed) was enabled. Re-exported from
	// internal/errors for errors.Is matching.
	ErrAuditFailed = ierrors.ErrAuditFailed

	// ErrFileTooLarge indicates the file exceeds the maximum allowed size.
	// Re-exported from internal/errors for backward compatibility.
	ErrFileTooLarge = ierrors.ErrFileTooLarge

	// ErrLineTooLong indicates a line exceeds the maximum allowed length.
	// Re-exported from internal/errors for backward compatibility.
	ErrLineTooLong = ierrors.ErrLineTooLong

	// ErrInvalidKey indicates the key does not match the required pattern.
	// Matches key-rule ValidationErrors returned by Set and the parsers via errors.Is.
	ErrInvalidKey = ierrors.ErrInvalidKey

	// ErrForbiddenKey indicates the key is not allowed for security reasons.
	// Matches SecurityErrors from the forbidden-keys / allowed-keys policy via errors.Is.
	ErrForbiddenKey = ierrors.ErrForbiddenKey

	// ErrSecurityViolation indicates a general security policy violation.
	// Re-exported from internal/errors for backward compatibility.
	ErrSecurityViolation = ierrors.ErrSecurityViolation

	// ErrExpansionDepth indicates variable expansion exceeded the maximum depth
	// or hit a cycle. Re-exported from internal/errors for backward compatibility.
	ErrExpansionDepth = ierrors.ErrExpansionDepth

	// ErrMaxVariables indicates the maximum number of variables has been reached.
	// Matches the max-variables ValidationError via errors.Is.
	ErrMaxVariables = ierrors.ErrMaxVariables

	// ErrInvalidValue indicates the value contains invalid content.
	// Re-exported from internal/errors for backward compatibility.
	ErrInvalidValue = ierrors.ErrInvalidValue

	// ErrMissingRequired indicates a required key is missing.
	// Matches the required-keys ValidationError via errors.Is.
	ErrMissingRequired = ierrors.ErrMissingRequired

	// ErrDuplicateKey indicates a duplicate key was encountered.
	// Matches, via errors.Is, the parse errors returned under the
	// DuplicateKeyError policy (.env / YAML / JSON, including inline JSON
	// inside YAML) and the always-on flat-key collision errors from
	// YAML/JSON flattening. Re-exported from internal/errors.
	ErrDuplicateKey = ierrors.ErrDuplicateKey

	// ErrClosed indicates the loader has been closed.
	ErrClosed = errors.New("loader has been closed")

	// ErrInvalidConfig indicates the configuration is invalid.
	ErrInvalidConfig = errors.New("invalid configuration")
)

// ParseError provides detailed information about parsing failures.
// This is an alias for internal.ParseError to maintain backward compatibility.
type ParseError = ierrors.ParseError

// ValidationError provides detailed information about validation failures.
// This is an alias for internal.ValidationError to maintain backward compatibility.
type ValidationError = ierrors.ValidationError

// SecurityError provides detailed information about security violations.
// This is an alias for internal.SecurityError to maintain backward compatibility.
type SecurityError = ierrors.SecurityError

// FileError provides detailed information about file-related errors.
// This is an alias for internal.FileError to maintain backward compatibility.
type FileError = ierrors.FileError

// ExpansionError provides detailed information about variable expansion failures.
// This is an alias for internal.ExpansionError to maintain backward compatibility.
type ExpansionError = ierrors.ExpansionError

// ExpansionErrorKind classifies the cause of an ExpansionError.
// Re-exported from internal/errors for backward compatibility.
type ExpansionErrorKind = ierrors.ExpansionErrorKind

const (
	// ExpansionDepthKind indicates an expansion hit a recursion-depth limit or cycle.
	ExpansionDepthKind ExpansionErrorKind = ierrors.ExpansionDepthKind
	// ExpansionRequiredKind indicates a required variable (${VAR:?message}) was unset.
	ExpansionRequiredKind ExpansionErrorKind = ierrors.ExpansionRequiredKind
)

// JSONError represents a JSON parsing error.
// This is an alias for internal.JSONError to maintain backward compatibility.
type JSONError = ierrors.JSONError

// YAMLError represents a YAML parsing error.
// This is an alias for internal.YAMLError to maintain backward compatibility.
type YAMLError = ierrors.YAMLError

// MarshalError represents a marshaling/unmarshaling error.
// This is an alias for internal.MarshalError to maintain backward compatibility.
type MarshalError = ierrors.MarshalError

// TypeError aggregates the per-field conversion failures of one struct
// mapping pass (UnmarshalInto / ParseInto / MarshalStruct): every field is
// still processed and populated, and all failures are reported together
// instead of aborting at the first one. This is an alias for
// internal.TypeError.
type TypeError = ierrors.TypeError

// IsTypeError reports whether err is (or wraps) a *TypeError — the aggregate
// of every per-field failure of a struct mapping pass. Individual field
// errors stay reachable through errors.As even without this check, via
// TypeError.Unwrap.
func IsTypeError(err error) bool {
	var te *TypeError
	return errors.As(err, &te)
}

// newParseError creates a new ParseError with sanitized content.
func newParseError(file string, line int, content string, err error) *ParseError {
	return &ParseError{
		File:    file,
		Line:    line,
		Content: MaskSensitiveInString(content),
		Err:     err,
	}
}

// newFileError creates a new FileError.
func newFileError(path, op string, err error) *FileError {
	return &FileError{
		Path: path,
		Op:   op,
		Err:  err,
	}
}
