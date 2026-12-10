package llm

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
)

// SSEEvent represents a single parsed Server-Sent Event.
type SSEEvent struct {
	Event string
	Data  string
	ID    string
}

// ReadSSE parses an SSE stream using bufio.Reader without any line-length limit.
func ReadSSE(ctx context.Context, r io.Reader, onEvent func(SSEEvent) error) error {
	br := bufio.NewReaderSize(r, 64*1024)

	var (
		eventName string
		eventID   string
		dataLines []string
	)

	dispatch := func() error {
		if len(dataLines) == 0 && eventName == "" {
			return nil
		}
		ev := SSEEvent{
			Event: eventName,
			Data:  strings.Join(dataLines, "\n"),
			ID:    eventID,
		}
		eventName = ""
		dataLines = dataLines[:0]
		if onEvent != nil {
			return onEvent(ev)
		}
		return nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		lineBytes, err := br.ReadBytes('\n')
		if len(lineBytes) > 0 {
			line := strings.TrimRight(string(lineBytes), "\r\n")
			if line == "" {
				if derr := dispatch(); derr != nil {
					return derr
				}
			} else if strings.HasPrefix(line, ":") {
				// SSE comment line; ignore.
			} else {
				field, value, found := strings.Cut(line, ":")
				if found && strings.HasPrefix(value, " ") {
					value = value[1:]
				}
				switch field {
				case "event":
					eventName = value
				case "data":
					dataLines = append(dataLines, value)
				case "id":
					if !strings.ContainsRune(value, 0) {
						eventID = value
					}
				}
			}
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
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
}
