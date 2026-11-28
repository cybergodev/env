package env

import (
	"fmt"
	"io"

	"github.com/cybergodev/env/internal"
)

// YAMLDecoder reads a multi-document YAML stream one document at a time,
// mirroring yaml.v3's Decoder shape for flattened environments: each Decode
// call parses, flattens, and validates the next '---'-separated document
// under the configured pipeline (duplicate-key policy, key/value validation,
// limits, prefix filter) and returns its key-value map. io.EOF signals the
// end of the stream.
//
// The reader is consumed once at construction (bounded by the configured
// MaxFileSize/MaxLineLength); documents are then parsed lazily, one Decode
// call each — a document's tree exists only for the duration of its Decode.
//
// Not safe for concurrent use, mirroring yaml.v3's Decoder contract: Decode
// and Close must not be called concurrently (Close releases the stream's
// pooled token buffers), and a Decode after Close reports io.EOF.
//
// Example:
//
//	dec, err := env.NewYAMLDecoder(strings.NewReader("a: 1\n---\nb: 2\n"))
//	if err != nil {
//		log.Fatal(err)
//	}
//	defer dec.Close()
//	for {
//		doc, err := dec.Decode()
//		if errors.Is(err, io.EOF) {
//			break
//		}
//		if err != nil {
//			log.Fatal(err)
//		}
//		fmt.Println(doc)
//	}
type YAMLDecoder struct {
	cfg     structuredParserConfig
	flatten internal.YAMLFlattenConfig
	stream  *internal.YAMLDocumentStream
	factory *ComponentFactory
	closed  bool
}

// NewYAMLDecoder consumes r under cfg's size limits and prepares the lazy
// document stream. cfg follows the standard zero-value contract: a fully
// zero Config means DefaultConfig(); a partially-set Config is rejected with
// ErrInvalidConfig — always start from DefaultConfig(). Close the decoder
// when done to release its buffers and config-built components.
//
// A nil reader is rejected with a *ValidationError; a reader whose Read
// panics (including the nil-pointer dereference of a typed-nil reader)
// surfaces as an error instead of crashing the process (SEC-003).
//
// AuditFailClosed is a Loader-operation guarantee (LoadFiles/Apply/Set/
// Delete surface latched audit failures); the decoder arms the latch but
// never consults it — audit-handler failures during Decode are dropped,
// matching the one-shot parse APIs.
//
// Unlike UnmarshalYAMLDocuments, the decoder always uses the built-in YAML
// pipeline: a parser installed via ForceRegisterParser is not consulted
// (the registry resolves per-Loader Parse calls; the decoder owns its lazy
// multi-document path).
func NewYAMLDecoder(r io.Reader, cfg ...Config) (*YAMLDecoder, error) {
	if r == nil {
		return nil, &ValidationError{
			Field:   "reader",
			Message: "reader cannot be nil",
		}
	}
	c := DefaultConfig()
	if len(cfg) > 1 {
		return nil, fmt.Errorf("%w: at most one Config", ErrInvalidConfig)
	}
	if len(cfg) == 1 {
		c = cfg[0]
		if c.IsZero() {
			c = DefaultConfig()
		}
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	factory := c.buildComponentFactoryWithFS(c.FileSystem)
	spc := newStructuredParserConfig(c, factory)

	// Reader panics are contained inside readStructuredInput/readAllInto
	// (SEC-003): the partially-read pooled buffer is cleared and pooled on
	// the error path, not lost un-wiped.
	data, release, err := spc.readStructuredInput(r, "")
	if err != nil {
		_ = factory.Close() // best-effort cleanup of the audit handler
		return nil, err
	}

	flatten := yamlFlattenConfigFrom(c)
	stream, err := internal.NewYAMLDocumentStream(data, flatten.MaxDepth, c.DuplicateKeyPolicy)
	if err != nil {
		release()
		_ = factory.Close()
		return nil, err
	}
	// Tokens copy their values out of the raw buffer, so lazy Decode never
	// touches `data` again — release now instead of at Close so the raw,
	// potentially unmasked stream is not retained for the decoder's lifetime.
	release()

	return &YAMLDecoder{
		cfg:     spc,
		flatten: flatten,
		stream:  stream,
		factory: factory,
	}, nil
}

// Decode returns the next document's flattened key-value map, or io.EOF at
// stream end. Every document runs the same pipeline as a single-document
// UnmarshalMap parse; the configured Prefix filter is applied per document,
// with the same rule as file loading. A nil or zero-value decoder (never
// returned by NewYAMLDecoder) reports io.EOF instead of panicking, matching
// the package panic contract.
func (d *YAMLDecoder) Decode() (map[string]string, error) {
	if d == nil || d.stream == nil {
		return nil, io.EOF
	}
	value, err := d.stream.Next()
	if err != nil {
		return nil, err
	}
	if value == nil {
		return nil, io.EOF
	}
	defer internal.ReleaseValue(value)

	flat, err := internal.FlattenYAML(value, d.flatten)
	if err != nil {
		_ = d.cfg.auditor.LogError(internal.ActionParse, "", "invalid YAML document: "+MaskSensitiveInString(err.Error()))
		return nil, err
	}
	if err := d.cfg.validateResult(flat, "YAML"); err != nil {
		return nil, err
	}

	if d.cfg.config.Prefix != "" {
		flat = filterByPrefix(flat, d.cfg.config.Prefix)
	}
	return flat, nil
}

// DecodeInto populates v (a pointer to a struct; fields resolve through the
// env → yaml → json tag chain) from the next document. io.EOF at stream end;
// per-field conversion failures aggregate into a *TypeError.
func (d *YAMLDecoder) DecodeInto(v any) error {
	m, err := d.Decode()
	if err != nil {
		return err
	}
	return UnmarshalInto(m, v)
}

// Close releases the stream's pooled token buffers and the config-built
// components. It does not close the underlying reader. Idempotent; subsequent
// Decode calls report io.EOF. A nil or zero-value decoder is a no-op
// returning nil.
func (d *YAMLDecoder) Close() error {
	if d == nil || d.closed {
		return nil
	}
	d.closed = true
	if d.stream != nil {
		d.stream.Release()
	}
	return d.factory.Close() // nil-receiver-safe: ComponentFactory.Close returns nil
}

// YAMLEncoder writes multi-document YAML streams: each Encode call appends
// one '---'-separated document, so the output reloads through
// UnmarshalYAMLDocuments or a YAMLDecoder. Documents use the same nested
// shape and key rules as Marshal — a key the loader would reject fails the
// Encode with a *MarshalError before anything is written for that document.
//
// Example:
//
//	enc := env.NewYAMLEncoder(w)
//	if err := enc.Encode(map[string]string{"A": "1"}); err != nil {
//		log.Fatal(err)
//	}
//	if err := enc.Encode(configStruct); err != nil {
//		log.Fatal(err)
//	}
type YAMLEncoder struct {
	w     io.Writer
	wrote bool
}

// NewYAMLEncoder returns an encoder writing to w. No buffering: every Encode
// writes straight through. Not safe for concurrent use — concurrent Encode
// calls would interleave document bytes and the document-separator logic.
func NewYAMLEncoder(w io.Writer) *YAMLEncoder {
	return &YAMLEncoder{w: w}
}

// Encode appends one document to the stream. The input can be a
// map[string]string or a struct (converted through the env/yaml/json tag
// chain, like Marshal). Encode never returns io.EOF — that contract belongs
// to the decoder. A nil encoder, or one constructed without a writer
// (YAMLEncoder{} rather than NewYAMLEncoder), returns a validation error
// instead of panicking, matching the package panic contract.
func (e *YAMLEncoder) Encode(v any) error {
	if e == nil || e.w == nil {
		return &ValidationError{
			Field:   "writer",
			Message: "writer cannot be nil; construct with NewYAMLEncoder",
		}
	}
	m, err := toMap(v)
	if err != nil {
		return err
	}
	if m == nil {
		return &ValidationError{
			Field:   "data",
			Message: "data cannot be nil",
		}
	}

	doc, err := internal.MarshalEnvAs(m, internal.FormatYAML, true)
	if err != nil {
		return err
	}
	return e.writeDocument(doc)
}

// writeDocument emits one document's separator and bytes with panic
// containment (SEC-003): the encoder's writer is user-supplied code, and a
// panicking Write — including the nil-pointer dereference of a typed-nil
// writer — surfaces as an error from Encode instead of crashing the process.
func (e *YAMLEncoder) writeDocument(doc string) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = panicError("YAML encoder writer", rec)
		}
	}()
	// Documents are '---'-separated; the leading document needs no separator
	// (the reader accepts an optional leading one either way).
	if e.wrote {
		if _, err := io.WriteString(e.w, "---\n"); err != nil {
			return err
		}
	}
	e.wrote = true
	_, err = io.WriteString(e.w, doc)
	return err
}
