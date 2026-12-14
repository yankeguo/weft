package channel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/tools"
)

// ErrAccessDenied is passed to an ExplicitResponder's Finish callback when an
// inbound message is rejected by channel allow_users, allow_chats, or group_policy.
var ErrAccessDenied = errors.New("access denied by channel policy")

// Capabilities describes what a channel driver natively supports.
// It is used both to generate accurate <channel_context> guidance and for introspection.
type Capabilities struct {
	Streaming       bool
	RichCards       bool
	FileUpload      bool
	ImageUpload     bool
	HistoryRead     bool
	Reactions       bool
	GroupChats      bool
	InteractiveCard bool
	MarkdownDialect string // Human-readable summary of supported Markdown/formatting
	MaxMessageBytes int
}

// InboundAttachment represents an image or file received from an external channel.
type InboundAttachment struct {
	Kind     string // "image" | "file"
	Filename string
	MIMEType string
	Data     []byte
}

// InboundMessage is the normalized message delivered by a Driver to Runtime.
type InboundMessage struct {
	ChannelName string
	ChannelType string
	MessageID   string
	ChatID      string
	ThreadKey   string
	IsGroup     bool
	MentionedBot bool
	SenderID    string
	SenderName  string
	Text        string
	QuotedText  string
	Attachments []InboundAttachment
	ReceivedAt  time.Time

	// Optional per-request overrides (primarily used by the generic HTTP/SSE channel).
	ThinkingOverride  string
	ApprovalOverride  string
	UserOverride      string
	ExplicitResponder TurnResponder
	DriverContext     any
}

// TurnResponder owns channel-native rendering and lifecycle notifications for a single turn.
type TurnResponder interface {
	agent.Observer
	Finish(ctx context.Context, finalText string, turnErr error) error
}

// SessionAwareResponder is optionally implemented by responders that wish to emit
// or capture run/session metadata before the turn loop starts.
type SessionAwareResponder interface {
	OnRunStart(runID, user, sessionID, agentName, modelName string)
}

// ApprovalCapableResponder is optionally implemented by responders that support
// interactive human-in-the-loop tool approvals (e.g. Feishu buttons, WeCom template_card, HTTP SSE).
type ApprovalCapableResponder interface {
	Approver(sessionKey, requesterID string, isGroup bool) tools.Approver
}

// UserApprovalCapableResponder is optionally implemented by responders that can deliver
// separate interactive approval cards to an agent's configured approval_users.
type UserApprovalCapableResponder interface {
	UserApprovalRequester(sessionKey, requesterID string, isGroup bool) tools.UserApprovalRequester
}

// ToolProvider is optionally implemented by drivers to expose channel-native
// capabilities as dynamic per-turn LLM tools (e.g. channel__send_file, channel__read_history).
type ToolProvider interface {
	ToolsForTurn(inbound InboundMessage, responder TurnResponder) []tools.Tool
}

// SessionResetListener is optionally implemented by drivers that maintain per-session
// state (such as sticky tool approvals) which should be cleared on /new or /reset.
type SessionResetListener interface {
	OnSessionReset(sessionKey string)
}

// StateStoreAware is optionally implemented by drivers that persist runtime state
// (such as sticky approvals or channel-specific cursors) inside ./data/channels/<name>/.
type StateStoreAware interface {
	AttachStateStore(st *StateStore)
}

// LoggerAware is optionally implemented by drivers that wish to emit diagnostic
// or operational log lines through the Runtime's synchronized logger.
type LoggerAware interface {
	SetLogger(logf func(format string, args ...any))
}

// Driver is the minimal contract every built-in channel implements.
type Driver interface {
	Name() string
	Config() *config.ChannelConfig
	Capabilities() Capabilities
	RegisterHTTP(mux *http.ServeMux)
	Start(ctx context.Context, onMessage func(context.Context, InboundMessage)) error
	NewResponder(ctx context.Context, inbound InboundMessage) (TurnResponder, error)
	Close() error
}

// BuildChannelContext renders the stable, prompt-cache-friendly <channel_context> block
// describing the active channel's real capabilities, formatting constraints, exposed
// channel tools, and optional user-authored instructions from ./channels/<name>.md.
func BuildChannelContext(cfg *config.ChannelConfig, caps Capabilities, isGroup bool, channelTools []tools.Tool) string {
	var sb strings.Builder
	chName := ""
	chType := ""
	if cfg != nil {
		chName = cfg.Name
		chType = cfg.Type
	}
	scope := "direct message"
	if isGroup {
		scope = "group chat"
	}
	fmt.Fprintf(&sb, "Channel: %s (type=%s, context=%s)\n", chName, chType, scope)
	if caps.MarkdownDialect != "" {
		fmt.Fprintf(&sb, "Formatting: %s\n", caps.MarkdownDialect)
	}
	if caps.MaxMessageBytes > 0 {
		fmt.Fprintf(&sb, "Message Limit: ~%d bytes per message (keep responses concise or split cleanly)\n", caps.MaxMessageBytes)
	}

	var toolNames []string
	for _, t := range channelTools {
		if t != nil {
			toolNames = append(toolNames, t.Name())
		}
	}
	if len(toolNames) > 0 {
		fmt.Fprintf(&sb, "Available Channel Tools: %s\n", strings.Join(toolNames, ", "))
	} else {
		sb.WriteString("Available Channel Tools: none (respond with text only)\n")
	}

	if cfg != nil && strings.TrimSpace(cfg.Instructions) != "" {
		sb.WriteString("\nChannel Guidelines:\n")
		sb.WriteString(strings.TrimSpace(cfg.Instructions))
	}
	return strings.TrimSpace(sb.String())
}

// FormatInboundUserText prepends dynamic per-message context (sender, quote, staged files)
// to the user's message rather than the system prompt so prefix prompt caching stays intact.
// Untrusted metadata values are sanitized so they cannot break out of <message_meta>.
func FormatInboundUserText(msg InboundMessage, stagedFiles []string, notes []string) string {
	var meta []string
	if msg.IsGroup {
		sender := sanitizeMetaSingleLine(msg.SenderName)
		if sender == "" {
			sender = sanitizeMetaSingleLine(msg.SenderID)
		}
		if sender != "" {
			meta = append(meta, fmt.Sprintf("Sender: %s (group chat)", sender))
		}
	} else if s := sanitizeMetaSingleLine(msg.SenderName); s != "" {
		meta = append(meta, fmt.Sprintf("Sender: %s", s))
	}
	if q := sanitizeMetaBlock(strings.TrimSpace(msg.QuotedText)); q != "" {
		meta = append(meta, fmt.Sprintf("Quoted message:\n> %s", strings.ReplaceAll(q, "\n", "\n> ")))
	}
	if len(stagedFiles) > 0 {
		cleanFiles := make([]string, 0, len(stagedFiles))
		for _, f := range stagedFiles {
			if cf := sanitizeMetaSingleLine(f); cf != "" {
				cleanFiles = append(cleanFiles, cf)
			}
		}
		if len(cleanFiles) > 0 {
			meta = append(meta, "Attached files saved in workspace:\n- "+strings.Join(cleanFiles, "\n- "))
		}
	}
	for _, n := range notes {
		if cn := sanitizeMetaSingleLine(n); cn != "" {
			meta = append(meta, "Note: "+cn)
		}
	}

	body := strings.TrimSpace(msg.Text)
	if len(meta) == 0 {
		return body
	}
	header := "<message_meta>\n" + strings.Join(meta, "\n") + "\n</message_meta>"
	if body == "" {
		return header
	}
	return header + "\n\n" + body
}

func sanitizeMetaSingleLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return sanitizeMetaBlock(strings.TrimSpace(s))
}

func sanitizeMetaBlock(s string) string {
	if s == "" {
		return ""
	}
	// Neutralize any case variant of <message_meta> / </message_meta> so untrusted
	// sender names, quotes, or filenames cannot prematurely close the metadata block.
	lower := strings.ToLower(s)
	if !strings.Contains(lower, "message_meta") {
		return s
	}
	var out strings.Builder
	out.Grow(len(s) + 16)
	for i := 0; i < len(s); {
		if s[i] == '<' {
			rest := lower[i:]
			if strings.HasPrefix(rest, "</message_meta>") {
				out.WriteString("&lt;/message_meta&gt;")
				i += len("</message_meta>")
				continue
			}
			if strings.HasPrefix(rest, "<message_meta>") {
				out.WriteString("&lt;message_meta&gt;")
				i += len("<message_meta>")
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}
