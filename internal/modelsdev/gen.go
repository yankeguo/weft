//go:build ignore

// Command gen fetches the latest models.dev catalog JSON and writes a gzip-compressed
// snapshot into embedded/api.json.gz so go:embed can bundle it as an offline fallback
// without committing the large, rapidly changing JSON to git.
package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const defaultAPIURL = "https://models.dev/api.json"

func main() {
	envURL := strings.TrimSpace(os.Getenv("MODELS_DEV_URL"))
	if envURL == "" {
		envURL = defaultAPIURL
	}

	apiURL := flag.String("url", envURL, "models.dev JSON endpoint URL")
	outPath := flag.String("out", filepath.Join("embedded", "api.json.gz"), "output gzip file path")
	timeout := flag.Duration("timeout", 30*time.Second, "per-attempt HTTP timeout")
	retries := flag.Int("retries", 3, "maximum download attempts")
	flag.Parse()

	if *retries < 1 {
		*retries = 1
	}

	var (
		raw []byte
		err error
	)
	for attempt := 1; attempt <= *retries; attempt++ {
		raw, err = download(*apiURL, *timeout)
		if err == nil {
			break
		}
		if attempt < *retries {
			wait := time.Duration(attempt) * time.Second
			fmt.Fprintf(os.Stderr, "modelsdev gen: attempt %d/%d failed (%v); retrying in %s...\n", attempt, *retries, err, wait)
			time.Sleep(wait)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "modelsdev gen: %v\n", err)
		os.Exit(1)
	}

	providers, models, err := validateCatalog(raw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "modelsdev gen: invalid catalog payload: %v\n", err)
		os.Exit(1)
	}

	var compressed bytes.Buffer
	gz, err := gzip.NewWriterLevel(&compressed, gzip.BestCompression)
	if err != nil {
		fmt.Fprintf(os.Stderr, "modelsdev gen: create gzip writer: %v\n", err)
		os.Exit(1)
	}
	// Zero ModTime keeps gzip output deterministic for identical JSON payloads.
	gz.ModTime = time.Time{}
	gz.Name = "api.json"
	if _, err := gz.Write(raw); err != nil {
		_ = gz.Close()
		fmt.Fprintf(os.Stderr, "modelsdev gen: compress payload: %v\n", err)
		os.Exit(1)
	}
	if err := gz.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "modelsdev gen: finalize gzip: %v\n", err)
		os.Exit(1)
	}

	if err := writeFileAtomic(*outPath, compressed.Bytes(), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "modelsdev gen: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("modelsdev: embedded %d providers / %d models (%.1f KiB raw -> %.1f KiB gzip) -> %s\n",
		providers, models, float64(len(raw))/1024, float64(compressed.Len())/1024, *outPath)
}

func download(apiURL string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "weft-build")

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", apiURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("fetch %s: HTTP %d", apiURL, resp.StatusCode)
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", apiURL, err)
	}
	return raw, nil
}

func validateCatalog(raw []byte) (providers, models int, err error) {
	var parsed map[string]struct {
		Models map[string]json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return 0, 0, err
	}
	if len(parsed) == 0 {
		return 0, 0, fmt.Errorf("catalog contains 0 providers")
	}
	for _, p := range parsed {
		models += len(p.Models)
	}
	if models == 0 {
		return 0, 0, fmt.Errorf("catalog contains 0 models")
	}
	return len(parsed), models, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".api.json.gz.*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmpPath, path, err)
	}
	cleanup = false
	return nil
}
