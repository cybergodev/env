package env

import (
	"errors"
	"strings"
	"testing"

	"github.com/cybergodev/env/internal"
)

// TestSentinelErrorWiring verifies, via a table, that the sentinel errors
// documented on LoadFiles/Set/Validate/New are actually matched via errors.Is
// by the errors those code paths return.
func TestSentinelErrorWiring(t *testing.T) {
	tests := []struct {
		name    string
		trigger func() error
		wantIs  []error
	}{
		{
			name: "New with invalid config matches ErrInvalidConfig",
			trigger: func() error {
				cfg := DefaultConfig()
				cfg.MaxFileSize = -1
				_, err := New(cfg)
				return err
			},
			wantIs: []error{ErrInvalidConfig},
		},
		{
			name: "Set with invalid key matches ErrInvalidKey",
			trigger: func() error {
				loader, err := New(DefaultConfig())
				if err != nil {
					return err
				}
				defer func() { _ = loader.Close() }()
				return loader.Set("IN=VALID", "value")
			},
			wantIs: []error{ErrInvalidKey},
		},
		{
			name: "Set with forbidden key matches ErrForbiddenKey",
			trigger: func() error {
				loader, err := New(DefaultConfig())
				if err != nil {
					return err
				}
				defer func() { _ = loader.Close() }()
				return loader.Set("PATH", "/usr/bin/evil")
			},
			wantIs: []error{ErrForbiddenKey, ErrSecurityViolation},
		},
		{
			name: "Validate with missing required key matches ErrMissingRequired",
			trigger: func() error {
				cfg := DefaultConfig()
				cfg.Filenames = nil // no auto-load; empty loader state
				cfg.RequiredKeys = []string{"MUST_EXIST"}
				loader, err := New(cfg)
				if err != nil {
					return err
				}
				defer func() { _ = loader.Close() }()
				return loader.Validate()
			},
			wantIs: []error{ErrMissingRequired},
		},
		{
			name: "parse exceeding MaxVariables matches ErrMaxVariables",
			trigger: func() error {
				fs := newTestFileSystem()
				fs.files[".env"] = "A=1\nB=2\n"

				cfg := DefaultConfig()
				cfg.FileSystem = fs
				cfg.MaxVariables = 1
				_, err := New(cfg) // auto-loads ".env" from the mock fs
				return err
			},
			wantIs: []error{ErrMaxVariables},
		},
		{
			// ErrFileNotFound: LoadFiles returns it (wrapped in a FileError)
			// only when FailOnMissingFile is set; otherwise the file is skipped.
			name: "missing file with FailOnMissingFile matches ErrFileNotFound",
			trigger: func() error {
				cfg := DefaultConfig()
				cfg.FileSystem = newTestFileSystem() // no files at all
				cfg.Filenames = nil
				cfg.FailOnMissingFile = true
				loader, err := New(cfg)
				if err != nil {
					return err
				}
				defer func() { _ = loader.Close() }()
				return loader.LoadFiles("missing.env")
			},
			wantIs: []error{ErrFileNotFound},
		},
		{
			// ErrFileTooLarge: the pre-parse size check in loadFileLocked
			// wraps it in a FileError{Op: "size_check"}.
			name: "file above MaxFileSize matches ErrFileTooLarge",
			trigger: func() error {
				fs := newTestFileSystem()
				fs.files[".env"] = "KEY=longer-than-the-limit\n"

				cfg := DefaultConfig()
				cfg.FileSystem = fs
				cfg.MaxFileSize = 4
				_, err := New(cfg) // auto-load fails on the size check
				return err
			},
			wantIs: []error{ErrFileTooLarge},
		},
		{
			// ErrLineTooLong via structured parsing: a minified (single-line)
			// JSON document is one line for the MaxLineLength check; the
			// structured parsers wrap the failure in a FileError with
			// Op "size_check" (branch detail pinned in structured_parser_test.go).
			name: "structured line above MaxLineLength matches ErrLineTooLong",
			trigger: func() error {
				fs := newTestFileSystem()
				fs.files["cfg.json"] = `{"KEY":"` + strings.Repeat("x", 200) + `"}`

				cfg := DefaultConfig()
				cfg.FileSystem = fs
				cfg.Filenames = nil
				cfg.MaxLineLength = 32
				loader, err := New(cfg)
				if err != nil {
					return err
				}
				defer func() { _ = loader.Close() }()
				return loader.LoadFiles("cfg.json")
			},
			wantIs: []error{ErrLineTooLong},
		},
		{
			// ErrInvalidValue via the public value-validation path: Set
			// (ValidateValues on) rejects control characters with a
			// ValidationError{Rule: "control_char"} that matches the
			// sentinel. The typed getters (GetInt/GetBool/...) cannot serve
			// here: getWithDefault (accessors.go) swallows parse failures and
			// returns the default, and their ValidationErrors carry no Rule,
			// so they never match ErrInvalidValue — pinned as a comment
			// rather than an assertion.
			name: "Set with control character in value matches ErrInvalidValue",
			trigger: func() error {
				loader, err := New(DefaultConfig())
				if err != nil {
					return err
				}
				defer func() { _ = loader.Close() }()
				return loader.Set("KEY", "bad\x01value")
			},
			wantIs: []error{ErrInvalidValue},
		},
		{
			// ErrExpansionDepth: a self-referential expansion cycle
			// (A=${B}, B=${A}) detected while expanding after load. The
			// ExpansionError (depth or cycle kind) matches the sentinel.
			name: "expansion cycle matches ErrExpansionDepth",
			trigger: func() error {
				fs := newTestFileSystem()
				fs.files[".env"] = "A=${B}\nB=${A}\n"

				cfg := DefaultConfig()
				cfg.FileSystem = fs
				_, err := New(cfg) // auto-load expands and hits the cycle
				return err
			},
			wantIs: []error{ErrExpansionDepth},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.trigger()
			if err == nil {
				t.Fatal("trigger() error = nil, want an error")
			}
			for _, want := range tt.wantIs {
				if !errors.Is(err, want) {
					t.Errorf("errors.Is(err, %v) = false, err = %v", want, err)
				}
			}
		})
	}
}

// TestReExportedSentinels pins the re-export block in errors.go. Every
// aliased sentinel must be the SAME error value as its internal root: the
// public errors are assigned from the internal variables, so errors.Is holds
// by identity — a regression that re-declares one with errors.New breaks every
// errors.Is(err, env.ErrX) chain built on internal error values. The three
// package-owned sentinels (errors.New in errors.go) have no internal root;
// their contract is only non-nil with a non-empty message.
func TestReExportedSentinels(t *testing.T) {
	aliases := []struct {
		name string
		pub  error
		root error
	}{
		{"ErrFileTooLarge", ErrFileTooLarge, internal.ErrFileTooLarge},
		{"ErrLineTooLong", ErrLineTooLong, internal.ErrLineTooLong},
		{"ErrInvalidKey", ErrInvalidKey, internal.ErrInvalidKey},
		{"ErrForbiddenKey", ErrForbiddenKey, internal.ErrForbiddenKey},
		{"ErrSecurityViolation", ErrSecurityViolation, internal.ErrSecurityViolation},
		{"ErrExpansionDepth", ErrExpansionDepth, internal.ErrExpansionDepth},
		{"ErrMaxVariables", ErrMaxVariables, internal.ErrMaxVariables},
		{"ErrInvalidValue", ErrInvalidValue, internal.ErrInvalidValue},
		{"ErrMissingRequired", ErrMissingRequired, internal.ErrMissingRequired},
		{"ErrDuplicateKey", ErrDuplicateKey, internal.ErrDuplicateKey},
	}
	for _, tt := range aliases {
		t.Run(tt.name, func(t *testing.T) {
			if tt.pub == nil {
				t.Fatalf("%s must not be nil", tt.name)
			}
			if tt.pub.Error() == "" {
				t.Errorf("%s must carry a non-empty message", tt.name)
			}
			if !errors.Is(tt.pub, tt.root) {
				t.Errorf("%s is not the same error value as its internal root; "+
					"errors.Is chains against internal error values would break", tt.name)
			}
		})
	}

	owned := []struct {
		name string
		err  error
	}{
		{"ErrFileNotFound", ErrFileNotFound},
		{"ErrClosed", ErrClosed},
		{"ErrInvalidConfig", ErrInvalidConfig},
	}
	for _, tt := range owned {
		t.Run(tt.name, func(t *testing.T) {
			if tt.err == nil {
				t.Fatalf("%s must not be nil", tt.name)
			}
			if tt.err.Error() == "" {
				t.Errorf("%s must carry a non-empty message", tt.name)
			}
		})
	}
}
