package modelsdev

import (
	"bytes"
	"compress/gzip"
	"embed"
	"errors"
	"fmt"
	"io/fs"
)

//go:generate go run gen.go

//go:embed embedded
var embeddedFS embed.FS

// ErrNoEmbeddedCatalog reports that no build-time models.dev snapshot was embedded in this binary.
var ErrNoEmbeddedCatalog = errors.New("no embedded models.dev catalog snapshot available")

// readEmbeddedSnapshot is a package hook overridden in unit tests to exercise
// embedded-fallback behavior without mutating files on disk.
var readEmbeddedSnapshot = readEmbeddedFS

func readEmbeddedFS() ([]byte, bool, error) {
	if b, err := embeddedFS.ReadFile("embedded/api.json.gz"); err == nil && len(b) > 0 {
		return b, true, nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	if b, err := embeddedFS.ReadFile("embedded/api.json"); err == nil && len(b) > 0 {
		return b, false, nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	return nil, false, ErrNoEmbeddedCatalog
}

// HasEmbedded reports whether a build-time models.dev snapshot is embedded in this binary.
func HasEmbedded() bool {
	_, _, err := readEmbeddedSnapshot()
	return err == nil
}

// LoadEmbedded parses and returns the build-time embedded models.dev snapshot.
func LoadEmbedded() (*Catalog, error) {
	raw, isGzip, err := readEmbeddedSnapshot()
	if err != nil {
		return nil, err
	}

	var cat *Catalog
	if isGzip {
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("open embedded models.dev gzip: %w", err)
		}
		defer gr.Close()
		cat, err = Parse(gr)
		if err != nil {
			return nil, err
		}
	} else {
		cat, err = Parse(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
	}

	if len(cat.Providers) == 0 {
		return nil, ErrNoEmbeddedCatalog
	}
	cat.FromFallback = true
	return cat, nil
}
