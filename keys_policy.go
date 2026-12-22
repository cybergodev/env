// Key validation policy for the env package: the default key pattern knob and
// the default forbidden-key blocklist. Split from limits.go, which holds only
// the size/count limit re-exports — the blocklist is a frequently edited
// security-policy table and must not sit in a file whose other content should
// never change unreviewed.

package env

import (
	"regexp"

	"github.com/cybergodev/env/internal"
)

// DefaultKeyPattern is the default pattern for valid keys.
// Set to nil to use fast byte-level validation (isValidDefaultKey) instead of regex.
// This provides ~10x performance improvement for key validation.
// The regex pattern ^[A-Za-z][A-Za-z0-9_]*$ is still available for reference:
//
//	var defaultKeyPatternRegex = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
//
// It is a process-global knob rather than a Config setting: New reads it
// without locking, so assign it at program init, before concurrent use of
// this package — mutating it concurrently with New/Load is a data race (the
// same contract DefaultFileSystem documents).
var DefaultKeyPattern *regexp.Regexp = nil

// defaultForbiddenKeysSlice lists keys that could affect system behavior.
// These keys are forbidden by default to prevent:
//   - PATH injection attacks
//   - Library preloading attacks (LD_PRELOAD, LD_LIBRARY_PATH, DYLD_* incl.
//     DYLD_FALLBACK_LIBRARY_PATH / DYLD_FRAMEWORK_PATH)
//   - Shell escape attacks (SHELL, ENV, BASH_ENV, IFS, ZDOTDIR)
//   - Language-specific injection (PYTHONPATH, PYTHONHOME, PERL5OPT, PERL5DB,
//     RUBYLIB, NODE_PATH)
//   - Windows-specific injection vectors (COMSPEC, PATHEXT, SYSTEMROOT, WINDIR)
//   - Runtime/VM code-execution option vectors (SEC-003, CWE-74/94):
//     NODE_OPTIONS, JAVA_TOOL_OPTIONS, JDK_JAVA_OPTIONS, _JAVA_OPTIONS,
//     PYTHONSTARTUP, PYTHONINSPECT, PS4, RUBYOPT, PERL5LIB, RUSTFLAGS, etc.
//   - Git config/proxy injection (GIT_* — arbitrary command execution via
//     GIT_PROXY_COMMAND and arbitrary config via GIT_CONFIG_*).
//
// It is a plain slice literal rather than a value derived from a map so
// nothing beyond the list itself stays resident after init; a test
// (TestDefaultForbiddenKeysSlice) asserts there are no duplicates, which the
// previous map source guaranteed structurally.
var defaultForbiddenKeysSlice = []string{
	"PATH",
	"LD_PRELOAD",
	"LD_LIBRARY_PATH",
	"LD_DEBUG",
	"LD_AUDIT",
	"LD_PRELOAD_32",
	"LD_PRELOAD_64",
	"LD_LIBRARY_PATH_32",
	"LD_LIBRARY_PATH_64",
	"DYLD_INSERT_LIBRARIES",
	"DYLD_LIBRARY_PATH",
	"DYLD_FALLBACK_LIBRARY_PATH",
	"DYLD_FRAMEWORK_PATH",
	"IFS",
	"SHELL",
	"ENV",
	"BASH_ENV",
	"ZDOTDIR",
	"PERL5OPT",
	"PERL5LIB",
	"PERL5DB",
	"PYTHONPATH",
	"PYTHONHOME",
	"PYTHONSTARTUP",
	"PYTHONINSPECT",
	"RUBYLIB",
	"RUBYOPT",
	"GEM_PATH",
	"GEM_HOME",
	"NODE_PATH",
	"NODE_OPTIONS",
	"RUSTFLAGS",
	"JAVA_TOOL_OPTIONS",
	"JDK_JAVA_OPTIONS",
	"_JAVA_OPTIONS",
	"CLASSPATH",
	"PS4",
	"SHELLOPTS",
	"BASHOPTS",
	"GIT_CONFIG_COUNT",
	"GIT_PROXY_COMMAND",
	// Same arbitrary-command / arbitrary-config class as the two above:
	// GIT_SSH(_COMMAND) runs an arbitrary command for every fetch/push,
	// GIT_CONFIG_PARAMETERS injects a full config list, GIT_CONFIG_GLOBAL /
	// GIT_CONFIG_SYSTEM redirect the config files git reads, and
	// GIT_ALLOW_PROTOCOL widens which transport handlers a crafted URL may
	// invoke (ext:: command execution).
	"GIT_SSH",
	"GIT_SSH_COMMAND",
	"GIT_CONFIG_PARAMETERS",
	"GIT_CONFIG_GLOBAL",
	"GIT_CONFIG_SYSTEM",
	"GIT_ALLOW_PROTOCOL",
	// Windows-specific injection vectors
	"COMSPEC",
	"PATHEXT",
	"SYSTEMROOT",
	"WINDIR",
}

// defaultForbiddenSet is the prebuilt uppercase lookup set of
// defaultForbiddenKeysSlice, shared read-only by every factory-built
// validator with no custom ForbiddenKeys: building the lookup map per
// New/one-shot-parse construction cost an allocation-heavy walk on a path
// Loaders pay once and the one-shot parse APIs pay on every call. The
// Validator only reads the map, and nothing writes it after this init.
var defaultForbiddenSet = func() map[string]bool {
	set := make(map[string]bool, len(defaultForbiddenKeysSlice))
	for _, k := range defaultForbiddenKeysSlice {
		set[internal.ToUpperASCII(k)] = true
	}
	return set
}()
