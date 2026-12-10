package dotenv

import (
	"slices"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	input := `
# Comment
OPENAI_API_KEY=sk-12345 # inline comment
export ANTHROPIC_API_KEY="sk-ant-\nline"
SINGLE='literal\nvalue # not comment'
EMPTY=
URL=https://api.example.com/v1#fragment
`
	got, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got["OPENAI_API_KEY"] != "sk-12345" {
		t.Fatalf("OPENAI_API_KEY = %q", got["OPENAI_API_KEY"])
	}
	if got["ANTHROPIC_API_KEY"] != "sk-ant-\nline" {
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
