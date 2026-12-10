package llm

import (
	"context"
	"strings"
	"testing"
)

func TestReadSSE(t *testing.T) {
	t.Run("multi-line data, comments, crlf", func(t *testing.T) {
		stream := ": keep-alive\r\n" +
			"event: message\r\n" +
			"id: 1\r\n" +
			"data: line1\r\n" +
			"data: line2\r\n" +
			"\r\n" +
			"data: [DONE]\n\n"

		var events []SSEEvent
		err := ReadSSE(context.Background(), strings.NewReader(stream), func(ev SSEEvent) error {
			events = append(events, ev)
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(events) != 2 {
			t.Fatalf("got %d events, want 2: %+v", len(events), events)
		}
		if events[0].Event != "message" || events[0].ID != "1" || events[0].Data != "line1\nline2" {
			t.Fatalf("unexpected event[0]: %+v", events[0])
		}
		if events[1].Data != "[DONE]" {
			t.Fatalf("unexpected event[1]: %+v", events[1])
		}
	})

	t.Run("large line exceeding 128KB", func(t *testing.T) {
		big := strings.Repeat("a", 200*1024)
		stream := "data: " + big + "\n\n"
		var got string
		err := ReadSSE(context.Background(), strings.NewReader(stream), func(ev SSEEvent) error {
			got = ev.Data
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != big {
			t.Fatalf("got length %d, want %d", len(got), len(big))
		}
	})
}

func TestAPIErrorFormatting(t *testing.T) {
	err := &APIError{
		Provider:   "anthropic",
		StatusCode: 401,
		Body:       `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`,
	}
	got := err.Error()
	if got != "anthropic API error (HTTP 401): authentication_error: invalid x-api-key" {
		t.Fatalf("unexpected formatted API error: %q", got)
	}

	gemErr := &APIError{
		Provider:   "gemini",
		StatusCode: 400,
		Body:       `[{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"bad schema"}}]`,
	}
	if g := gemErr.Error(); !strings.Contains(g, "INVALID_ARGUMENT") || !strings.Contains(g, "bad schema") {
		t.Fatalf("unexpected Gemini array API error: %q", g)
	}
}

func TestReadSSEBOMCRAndEmptyData(t *testing.T) {
	stream := "\xef\xbb\xbfevent: ignored_empty\r\r" +
		"event: ping\rdata: ok\r\r"

	var events []SSEEvent
	err := ReadSSE(context.Background(), strings.NewReader(stream), func(ev SSEEvent) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("ReadSSE error: %v", err)
	}
	if len(events) != 1 || events[0].Event != "ping" || events[0].Data != "ok" {
		t.Fatalf("unexpected events: %+v", events)
	}
}
