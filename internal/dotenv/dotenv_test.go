package dotenv

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	input := "\xef\xbb\xbf\n" + `
# Comment
OPENAI_API_KEY=sk-12345 # inline comment
export ANTHROPIC_API_KEY="sk-ant-\n\r\t\"\\line\x"
SINGLE='literal\nvalue # not comment'
EMPTY=
URL=https://api.example.com/v1#fragment
_PRIVATE_1=ok
`
	got, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got["OPENAI_API_KEY"] != "sk-12345" {
		t.Fatalf("OPENAI_API_KEY = %q", got["OPENAI_API_KEY"])
	}
	if got["ANTHROPIC_API_KEY"] != "sk-ant-\n\r\t\"\\line\\x" {
		t.Fatalf("ANTHROPIC_API_KEY = %q", got["ANTHROPIC_API_KEY"])
	}
	if got["SINGLE"] != `literal\nvalue # not comment` {
		t.Fatalf("SINGLE = %q", got["SINGLE"])
	}
	if got["EMPTY"] != "" {
		t.Fatalf("EMPTY = %q", got["EMPTY"])
	}
	if got["URL"] != "https://api.example.com/v1#fragment" {
		t.Fatalf("URL = %q", got["URL"])
	}
	if got["_PRIVATE_1"] != "ok" {
		t.Fatalf("_PRIVATE_1 = %q", got["_PRIVATE_1"])
	}
}

func TestParseValidationAndNoSecretEcho(t *testing.T) {
	// Invalid keys rejected.
	for _, bad := range []string{
		"123BAD=val\n",
		"BAD KEY=val\n",
		"BAD-KEY=val\n",
		"=val\n",
		"NO_EQUALS_LINE\n",
		`UNCLOSED="abc` + "\n",
		"UNCLOSED='abc\n",
	} {
		if _, err := Parse(strings.NewReader(bad)); err == nil {
			t.Fatalf("expected parse error for %q", bad)
		}
	}

	// Trailing characters after closing quote must NOT echo secret suffix in error.
	_, err := Parse(strings.NewReader(`API_KEY="part1"super_secret_tail_999` + "\n"))
	if err == nil {
		t.Fatal("expected error for trailing chars after closing quote")
	}
	if strings.Contains(err.Error(), "super_secret_tail_999") {
		t.Fatalf("parse error leaked secret trailing text: %v", err)
	}

	// Valid inline comment after closing quote succeeds.
	got, err := Parse(strings.NewReader(`A="v1" # ok` + "\n" + `B='v2' # ok` + "\n"))
	if err != nil || got["A"] != "v1" || got["B"] != "v2" {
		t.Fatalf("unexpected parse result: got=%v err=%v", got, err)
	}
}

func TestLoadFileAndLoadFiles(t *testing.T) {
	dir := t.TempDir()

	// Missing file returns empty map and nil error.
	m, err := LoadFile(filepath.Join(dir, "missing.env"))
	if err != nil || len(m) != 0 {
		t.Fatalf("LoadFile missing = (%v, %v), want empty map", m, err)
	}

	f1 := filepath.Join(dir, "base.env")
	f2 := filepath.Join(dir, "override.env")
	if err := os.WriteFile(f1, []byte("A=base\nB=base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("B=override\nC=new\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	merged, err := LoadFiles("", f1, filepath.Join(dir, "nope.env"), f2)
	if err != nil {
		t.Fatalf("LoadFiles: %v", err)
	}
	if merged["A"] != "base" || merged["B"] != "override" || merged["C"] != "new" {
		t.Fatalf("unexpected merged dotenv: %v", merged)
	}

	bad := filepath.Join(dir, "bad.env")
	if err := os.WriteFile(bad, []byte("BAD-KEY=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFiles(f1, bad); err == nil {
		t.Fatal("expected LoadFiles error for malformed file")
	}
}

func TestExpand(t *testing.T) {
	env := map[string]string{
		"FOO":   "bar",
		"EMPTY": "",
	}
	lookup := func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}

	got, missing := Expand("a=${FOO} b=${MISSING} c=${EMPTY:-fallback} d=${EMPTY-fallback} e=${MISSING:-def} f=$$100", lookup)
	want := "a=bar b= c=fallback d= e=def f=$100"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if !slices.Equal(missing, []string{"MISSING"}) {
		t.Fatalf("missing = %v, want [MISSING]", missing)
	}
}

func TestLookupPrecedence(t *testing.T) {
	t.Setenv("WEFT_TEST_PRECEDENCE", "from-os")
	lookup := Lookup(map[string]string{
		"WEFT_TEST_PRECEDENCE": "from-dotenv",
		"WEFT_TEST_ONLY_FILE":  "from-file",
	})

	if v, ok := lookup("WEFT_TEST_PRECEDENCE"); !ok || v != "from-os" {
		t.Fatalf("expected OS env precedence, got %q %v", v, ok)
	}
	if v, ok := lookup("WEFT_TEST_ONLY_FILE"); !ok || v != "from-file" {
		t.Fatalf("expected dotenv fallback, got %q %v", v, ok)
	}
}
