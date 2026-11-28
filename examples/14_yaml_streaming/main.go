// Package main demonstrates multi-document YAML streams: one-shot parsing
// with UnmarshalYAMLDocuments, lazy streaming reads with YAMLDecoder, and
// writing streams with YAMLEncoder.
//
// A multi-document stream is '---'-separated documents — the shape tools
// like Helm and kustomize emit. Each document is an independent key-value
// set; nested keys flatten per document (image.tag → IMAGE_TAG). Loading a
// multi-document FILE stays an error (environment variables have no
// document dimension) — these APIs are for streams handled in memory.
//
// All data is inlined, so the example runs from any working directory.
package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"strings"

	"github.com/cybergodev/env"
)

// stream is a two-document YAML stream: a canary release manifest followed
// by its rollback counterpart.
const stream = `release: payments
image:
  tag: v1.4.2
replicas: 3
---
release: payments
image:
  tag: v1.3.9
drain_timeout: 30s
`

func main() {
	demonstrateDocuments()

	demonstrateDecoder()

	demonstrateEncoderRoundTrip()
}

// demonstrateDocuments parses the whole stream in one call: one flattened
// key-value map per document, in document order. Empty documents (adjacent
// separators) are skipped; each document runs the same validation pipeline
// as a single-document UnmarshalMap parse.
func demonstrateDocuments() {
	fmt.Println("=== UnmarshalYAMLDocuments ===")

	docs, err := env.UnmarshalYAMLDocuments(stream)
	if err != nil {
		log.Fatal(err)
	}
	for i, doc := range docs {
		fmt.Printf("  doc %d: %v\n", i+1, doc)
	}

	// WithConfig adds per-document policy control — e.g. reject duplicate
	// keys inside any document instead of the default last-occurrence-wins.
	cfg := env.DefaultConfig()
	cfg.ParsingConfig.DuplicateKeyPolicy = env.DuplicateKeyError
	_, err = env.UnmarshalYAMLDocumentsWithConfig(cfg, "release: a\nrelease: b\n")
	fmt.Printf("  dup policy: rejected=%v\n", err != nil)
}

// document is one release manifest mapped into a struct. DecodeInto
// resolves fields through the env → yaml → json tag chain — any of the
// three tags works; fields without a match stay at their zero value.
type document struct {
	Release  string `env:"RELEASE"`
	ImageTag string `env:"IMAGE_TAG"`
}

// demonstrateDecoder reads the stream one document at a time — useful when
// documents are large or only the first few are needed. The reader is
// consumed once at construction; each Decode call parses lazily, so a
// document's tree exists only for the duration of that call. io.EOF ends
// the stream.
func demonstrateDecoder() {
	fmt.Println("\n=== YAMLDecoder (lazy streaming) ===")

	dec, err := env.NewYAMLDecoder(strings.NewReader(stream))
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = dec.Close() }() // best-effort cleanup — releases buffers

	for docNum := 1; ; docNum++ {
		var doc document
		err := dec.DecodeInto(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("  doc %d: %+v\n", docNum, doc)
	}
}

// demonstrateEncoderRoundTrip writes a multi-document stream — each Encode
// call appends one '---'-separated document — and reads it back through
// UnmarshalYAMLDocuments. Documents use the same nested shape and key rules
// as Marshal; a key the loader would reject fails the Encode with a
// *MarshalError before anything is written for that document.
func demonstrateEncoderRoundTrip() {
	fmt.Println("\n=== YAMLEncoder (write + round trip) ===")

	type Release struct {
		Name   string `env:"RELEASE_NAME"`
		Canary bool   `env:"CANARY_ENABLED"`
	}

	var buf strings.Builder
	enc := env.NewYAMLEncoder(&buf)
	if err := enc.Encode(map[string]string{"SERVICE_HOST": "api.example.com"}); err != nil {
		log.Fatal(err)
	}
	if err := enc.Encode(Release{Name: "payments", Canary: true}); err != nil {
		log.Fatal(err)
	}

	fmt.Printf("  stream:\n%s", buf.String())

	docs, err := env.UnmarshalYAMLDocuments(buf.String())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("  round trip: doc1=%v doc2=%v\n", docs[0], docs[1])
}
