package frontmatter

import (
	"errors"
	"testing"
)

func TestParse(t *testing.T) {
	t.Run("standard yaml and body with horizontal rule", func(t *testing.T) {
		input := "---\nname: test\ncount: 3\n---\n\n# Heading\n\n---\n\nParagraph\n"
		fm, body, has, err := Parse([]byte(input))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !has {
			t.Fatalf("expected hasFrontMatter=true")
		}
		if string(fm) != "name: test\ncount: 3" {
			t.Fatalf("unexpected frontmatter: %q", string(fm))
		}
		wantBody := "# Heading\n\n---\n\nParagraph\n"
		if body != wantBody {
			t.Fatalf("body = %q, want %q", body, wantBody)
		}
	})

	t.Run("bom and crlf", func(t *testing.T) {
		input := append([]byte{0xEF, 0xBB, 0xBF}, []byte("---\r\nprovider: openai\r\n---\r\nHello\r\n")...)
		type cfg struct {
			Provider string `yaml:"provider"`
		}
		meta, body, has, err := Decode[cfg](input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !has || meta.Provider != "openai" || body != "Hello\n" {
			t.Fatalf("got has=%v meta=%+v body=%q", has, meta, body)
		}
	})

	t.Run("no front matter", func(t *testing.T) {
		input := "# Just Markdown\nHello world\n"
		fm, body, has, err := Parse([]byte(input))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if has || len(fm) != 0 || body != input {
			t.Fatalf("unexpected result: has=%v fm=%q body=%q", has, string(fm), body)
		}
	})

	t.Run("unclosed front matter", func(t *testing.T) {
		input := "---\nprovider: openai\nno closing fence"
		_, _, _, err := Parse([]byte(input))
		if !errors.Is(err, ErrUnclosed) {
			t.Fatalf("expected ErrUnclosed, got %v", err)
		}
	})

	t.Run("invalid yaml", func(t *testing.T) {
		input := "---\nprovider: [unclosed\n---\nbody"
		type cfg struct {
			Provider string `yaml:"provider"`
		}
		_, _, _, err := Decode[cfg]([]byte(input))
		if err == nil {
			t.Fatalf("expected error for invalid yaml")
		}
	})
}
