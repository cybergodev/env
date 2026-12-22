package env

import (
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/cybergodev/env/internal"
)

// yamlParser handles parsing of YAML configuration files.
type yamlParser struct {
	structuredParserConfig
	flatten internal.YAMLFlattenConfig
}

// Compile-time check that yamlParser implements EnvParser.
var _ EnvParser = (*yamlParser)(nil)

// yamlFlattenConfigFrom builds the internal flatten configuration shared by
// the YAML parser and the streaming decoder — one assembly so the delimiter,
// array format and per-config toggles cannot drift between the constructors.
func yamlFlattenConfigFrom(cfg Config) internal.YAMLFlattenConfig {
	return internal.YAMLFlattenConfig{
		KeyDelimiter:     "_",
		ArrayIndexFormat: "underscore",
		NullAsEmpty:      cfg.YAMLNullAsEmpty,
		NumberAsString:   cfg.YAMLNumberAsString,
		BoolAsString:     cfg.YAMLBoolAsString,
		MaxDepth:         normalizeStructuredDepth(cfg.YAMLMaxDepth),
		DuplicateKey:     cfg.DuplicateKeyPolicy,
		// In-flight entry bound: fail fast inside the flattener instead of
		// building ~1300×-amplified transient heap the post-flatten
		// MaxVariables check only then rejects (CWE-400).
		MaxEntries: cfg.MaxVariables,
	}
}

// newYAMLParserWithFactory creates a new yamlParser with a ComponentFactory.
func newYAMLParserWithFactory(cfg Config, factory *ComponentFactory) (*yamlParser, error) {
	return &yamlParser{
		structuredParserConfig: newStructuredParserConfig(cfg, factory),
		flatten:                yamlFlattenConfigFrom(cfg),
	}, nil
}

// Parse reads and parses YAML content from an io.Reader.
// Duplicate mapping keys resolve per the configured DuplicateKeyPolicy
// (default: last occurrence wins, deliberately lenient; see
// internal.ParseYAMLWithPolicy). Flat-key collisions from different source
// paths always error (see internal.FlattenYAML).
func (p *yamlParser) Parse(r io.Reader, filename string) (map[string]string, error) {
	return p.structuredParseResult(r, filename, "YAML", func(data []byte) (map[string]string, error) {
		value, err := internal.ParseYAMLWithPolicy(data, p.flatten.MaxDepth, p.flatten.DuplicateKey)
		if err != nil {
			return nil, err
		}
		defer internal.ReleaseValue(value)
		flat, err := internal.FlattenYAML(value, p.flatten)
		return flat, p.canonicalVariablesError(err)
	})
}

// ParseAll reads multi-document YAML content and returns one flattened
// key-value map per document, in document order. Documents are '---'-
// separated; '...' ends a document, and empty documents are skipped. Every
// document runs the same flatten + validation pipeline as Parse (duplicate
// policy, flat-key collisions, key/value validation, limits per document).
// Unlike Parse, a second document is not an error — file loading keeps the
// strict one-document contract and only dedicated multi-document APIs use
// this method.
func (p *yamlParser) ParseAll(r io.Reader, filename string) ([]map[string]string, error) {
	var start time.Time
	if p.config.AuditEnabled {
		start = time.Now()
	}

	data, release, err := p.readStructuredInput(r, filename)
	if err != nil {
		return nil, err
	}
	// release clears the pooled buffer data aliases — it must run only after
	// every document has been flattened (see readStructuredInput).
	defer release()

	values, err := internal.ParseYAMLDocuments(data, p.flatten.MaxDepth, p.flatten.DuplicateKey)
	if err != nil {
		_ = p.auditor.LogError(internal.ActionParse, "", "invalid YAML: "+MaskSensitiveInString(err.Error()))
		return nil, err
	}
	// The parsed trees are pooled: release every document on all paths.
	defer func() {
		for _, v := range values {
			internal.ReleaseValue(v)
		}
	}()

	docs := make([]map[string]string, 0, len(values))
	for i, value := range values {
		flat, err := internal.FlattenYAML(value, p.flatten)
		if err != nil {
			err = p.canonicalVariablesError(err)
			_ = p.auditor.LogError(internal.ActionParse, "", "invalid YAML document "+strconv.Itoa(i+1)+": "+MaskSensitiveInString(err.Error()))
			return nil, err
		}
		if err := p.validateResult(flat, "YAML"); err != nil {
			return nil, err
		}
		docs = append(docs, flat)
	}

	if p.config.AuditEnabled {
		_ = p.auditor.LogWithDuration(internal.ActionParse, "", fmt.Sprintf("parsed YAML: %d documents: %s", len(docs), filename), true, time.Since(start))
	}
	return docs, nil
}
