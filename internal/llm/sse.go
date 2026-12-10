package llm

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	// maxSSEEventBytes caps the maximum size of a single SSE line or accumulated event
	// payload to prevent unbounded memory consumption from malformed streams.
	maxSSEEventBytes = 32 * 1024 * 1024
)

// SSEEvent represents a single parsed Server-Sent Event.
type SSEEvent struct {
	Event string
	Data  string
	ID    string
}

// ReadSSE parses an SSE stream with a generous 32 MiB event cap, stripping an optional
// leading UTF-8 BOM and handling LF, CRLF, and bare CR line endings per WHATWG SSE.
func ReadSSE(ctx context.Context, r io.Reader, onEvent func(SSEEvent) error) error {
	br := bufio.NewReaderSize(r, 64*1024)

	var (
		eventName   string
		eventID     string
		dataLines   []string
		dataBytes   int
		firstLine   = true
		pendingCRLF bool
	)

	dispatch := func() error {
		if len(dataLines) == 0 {
			eventName = ""
			dataBytes = 0
			return nil
		}
		ev := SSEEvent{
			Event: eventName,
			Data:  strings.Join(dataLines, "\n"),
			ID:    eventID,
		}
		eventName = ""
		dataLines = dataLines[:0]
		dataBytes = 0
		if onEvent != nil {
			return onEvent(ev)
		}
		return nil
	}

	processLine := func(line string) error {
		if firstLine {
			firstLine = false
			line = strings.TrimPrefix(line, "\xef\xbb\xbf")
		}
		if line == "" {
			return dispatch()
		}
		if strings.HasPrefix(line, ":") {
			return nil
		}
		field, value, found := strings.Cut(line, ":")
		if found && strings.HasPrefix(value, " ") {
			value = value[1:]
		}
		switch field {
		case "event":
			eventName = value
		case "data":
			dataBytes += len(value) + 1
			if dataBytes > maxSSEEventBytes {
				return fmt.Errorf("sse event exceeds maximum size (%d bytes)", maxSSEEventBytes)
			}
			dataLines = append(dataLines, value)
		case "id":
			if !strings.ContainsRune(value, 0) {
				eventID = value
			}
		}
		return nil
	}

	var lineBuf bytes.Buffer
	bytesSinceCheck := 0
	for {
		if bytesSinceCheck == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		b, err := br.ReadByte()
		if err == nil {
			bytesSinceCheck++
			if bytesSinceCheck >= 4096 {
				bytesSinceCheck = 0
			}
			if pendingCRLF {
				pendingCRLF = false
				if b == '\n' {
					continue
				}
			}
			if b == '\r' || b == '\n' {
				if b == '\r' {
					pendingCRLF = true
				}
				if perr := processLine(lineBuf.String()); perr != nil {
					return perr
				}
				lineBuf.Reset()
				bytesSinceCheck = 0
				continue
			}
			if lineBuf.Len() >= maxSSEEventBytes {
				return fmt.Errorf("sse line exceeds maximum size (%d bytes)", maxSSEEventBytes)
			}
			lineBuf.WriteByte(b)
			continue
		}

		if errors.Is(err, io.EOF) {
			if lineBuf.Len() > 0 {
				if perr := processLine(lineBuf.String()); perr != nil {
					return perr
				}
			}
			if len(dataLines) > 0 {
				return dispatch()
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
}
