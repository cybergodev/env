package env

import (
	"github.com/cybergodev/env/internal"
)

// ============================================================================
// Security Limits (re-exported from internal/limits)
// ============================================================================

// Default security limits for high-security configurations.
// These values are intentionally conservative to prevent various attacks.
const (
	// DefaultMaxFileSize is the maximum allowed file size (8 MB).
	DefaultMaxFileSize = internal.DefaultMaxFileSize

	// DefaultMaxLineLength is the maximum allowed line length.
	DefaultMaxLineLength = internal.DefaultMaxLineLength

	// DefaultMaxKeyLength is the maximum allowed key length.
	DefaultMaxKeyLength = internal.DefaultMaxKeyLength

	// DefaultMaxValueLength is the maximum allowed value length.
	DefaultMaxValueLength = internal.DefaultMaxValueLength

	// DefaultMaxVariables is the maximum number of variables per file.
	DefaultMaxVariables = internal.DefaultMaxVariables

	// DefaultMaxExpansionDepth is the maximum variable expansion depth.
	DefaultMaxExpansionDepth = internal.DefaultMaxExpansionDepth
)
