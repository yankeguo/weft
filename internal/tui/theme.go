package tui

import (
	"image/color"
	"os"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/textarea"
	"charm.land/lipgloss/v2"
)

// DetectDarkBackgroundFromEnv guesses whether the terminal uses a dark background
// using COLORFGBG without blocking on an OSC 11 terminal query. Bubble Tea programs
// refine this automatically once tea.BackgroundColorMsg arrives.
func DetectDarkBackgroundFromEnv() bool {
	raw := strings.TrimSpace(os.Getenv("COLORFGBG"))
	if raw == "" {
		return true
	}
	parts := strings.Split(raw, ";")
	bgStr := strings.TrimSpace(parts[len(parts)-1])
	bg, err := strconv.Atoi(bgStr)
	if err != nil {
		return true
	}
	// Standard ANSI light backgrounds: 7 (light gray) and 9..15 (bright colors/white).
	if bg == 7 || (bg >= 9 && bg <= 15) {
		return false
	}
	return true
}

// Theme holds adaptive dark/light styles shared across the weft TUI.
type Theme struct {
	IsDark        bool
	HeaderBg      color.Color
	SetupHeaderBg color.Color
	AccentColor   color.Color
	SetupColor    color.Color
	FgColor       color.Color
	MutedColor    color.Color

	Brand           lipgloss.Style
	ModeBadge       lipgloss.Style
	SetupBadge      lipgloss.Style
	SetupOuterFrame lipgloss.Style
	SetupHeaderBar  lipgloss.Style
	SetupNotice     lipgloss.Style
	SetupRule       lipgloss.Style
	SetupInputBox   lipgloss.Style
	HeaderBar       lipgloss.Style
	HeaderKey       lipgloss.Style
	HeaderVal       lipgloss.Style
	Muted           lipgloss.Style
	SubtleRule      lipgloss.Style
	BadgeVision     lipgloss.Style
	BadgeThink      lipgloss.Style
	BadgeUsage      lipgloss.Style
	BadgeImage      lipgloss.Style

	UserLabel      lipgloss.Style
	UserBar        lipgloss.Style
	AssistantLabel lipgloss.Style
	SystemLabel    lipgloss.Style
	SystemBar      lipgloss.Style
	ThinkHeader    lipgloss.Style
	ThinkBody      lipgloss.Style
	ThinkBar       lipgloss.Style

	ToolRunning  lipgloss.Style
	ToolOK       lipgloss.Style
	ToolErr      lipgloss.Style
	ToolSummary  lipgloss.Style
	ToolPreview  lipgloss.Style
	ToolDuration lipgloss.Style
	Subagent     lipgloss.Style

	DiagBox     lipgloss.Style
	DiagErr     lipgloss.Style
	DiagWarn    lipgloss.Style
	ErrorText   lipgloss.Style
	SuccessText lipgloss.Style

	ApprovalBox         lipgloss.Style
	ApprovalBoxDanger   lipgloss.Style
	ApprovalTitle       lipgloss.Style
	ApprovalDangerTitle lipgloss.Style
	ApprovalKey         lipgloss.Style
	ApprovalKeyDeny     lipgloss.Style
	DiffAdd             lipgloss.Style
	DiffDel             lipgloss.Style

	PopupBox      lipgloss.Style
	PopupItem     lipgloss.Style
	PopupSelected lipgloss.Style
	PopupDesc     lipgloss.Style
	PopupCount    lipgloss.Style

	InputBoxFocused lipgloss.Style
	InputBoxBusy    lipgloss.Style
	Footer          lipgloss.Style
	FooterKey       lipgloss.Style
	ScrollNotice    lipgloss.Style
}

// DefaultTheme creates a polished theme for dark terminals.
func DefaultTheme() Theme {
	return NewTheme(true)
}

// NewTheme creates a polished adaptive theme for dark or light terminals.
func NewTheme(isDark bool) Theme {
	ld := lipgloss.LightDark(isDark)
	pick := func(light, dark string) color.Color {
		return ld(lipgloss.Color(light), lipgloss.Color(dark))
	}

	accent := pick("#0D7C66", "#5EEAD4")
	accent2 := pick("#4F46E5", "#818CF8")
	orange := pick("#EA580C", "#F97316")
	orangeBg := pick("#FFF7ED", "#2A1608")
	amber := pick("#B45309", "#FBBF24")
	green := pick("#15803D", "#4ADE80")
	red := pick("#DC2626", "#F87171")
	redBg := pick("#DC2626", "#DC2626")
	cyan := pick("#0369A1", "#38BDF8")
	border := pick("#D1D5DB", "#374151")
	muted := pick("#4B5563", "#9CA3AF")
	dimText := pick("#6B7280", "#6B7280")
	fg := pick("#111827", "#F3F4F6")
	headerBg := pick("#F3F4F6", "#161B26")
	badgeBg := pick("#E5E7EB", "#1F2937")
	onAccent := pick("#FFFFFF", "#0B1020")
	onOrange := pick("#FFFFFF", "#1A0A00")
	onRed := pick("#FFFFFF", "#FFFFFF")

	return Theme{
		IsDark:        isDark,
		HeaderBg:      headerBg,
		SetupHeaderBg: orangeBg,
		AccentColor:   accent,
		SetupColor:    orange,
		FgColor:       fg,
		MutedColor:    muted,

		Brand: lipgloss.NewStyle().
			Bold(true).
			Foreground(accent),
		ModeBadge: lipgloss.NewStyle().
			Bold(true).
			Foreground(onAccent).
			Background(accent).
			Padding(0, 1),
		SetupBadge: lipgloss.NewStyle().
			Bold(true).
			Foreground(onOrange).
			Background(orange).
			Padding(0, 1),
		SetupOuterFrame: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(orange),
		SetupHeaderBar: lipgloss.NewStyle().
			Background(orangeBg).
			Foreground(fg).
			Padding(0, 1),
		SetupNotice: lipgloss.NewStyle().
			Bold(true).
			Foreground(orange),
		SetupRule: lipgloss.NewStyle().
			Foreground(orange),
		SetupInputBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(orange).
			Padding(0, 1),
		HeaderBar: lipgloss.NewStyle().
			Background(headerBg).
			Foreground(fg).
			Padding(0, 1),
		HeaderKey: lipgloss.NewStyle().
			Foreground(muted),
		HeaderVal: lipgloss.NewStyle().
			Bold(true).
			Foreground(fg),
		Muted: lipgloss.NewStyle().
			Foreground(muted),
		SubtleRule: lipgloss.NewStyle().
			Foreground(border),
		BadgeVision: lipgloss.NewStyle().
			Foreground(cyan).
			Background(badgeBg).
			Padding(0, 1),
		BadgeThink: lipgloss.NewStyle().
			Foreground(amber).
			Background(badgeBg).
			Padding(0, 1),
		BadgeUsage: lipgloss.NewStyle().
			Foreground(muted),
		BadgeImage: lipgloss.NewStyle().
			Foreground(cyan).
			Background(badgeBg).
			Padding(0, 1),

		UserLabel: lipgloss.NewStyle().
			Bold(true).
			Foreground(accent2),
		UserBar: lipgloss.NewStyle().
			Border(lipgloss.Border{Left: "┃"}, false, false, false, true).
			BorderForeground(accent2).
			PaddingLeft(1),
		AssistantLabel: lipgloss.NewStyle().
			Bold(true).
			Foreground(accent),
		SystemLabel: lipgloss.NewStyle().
			Bold(true).
			Foreground(muted),
		SystemBar: lipgloss.NewStyle().
			Border(lipgloss.Border{Left: "│"}, false, false, false, true).
			BorderForeground(border).
			PaddingLeft(1),
		ThinkHeader: lipgloss.NewStyle().
			Italic(true).
			Foreground(amber),
		ThinkBody: lipgloss.NewStyle().
			Italic(true).
			Foreground(muted),
		ThinkBar: lipgloss.NewStyle().
			Border(lipgloss.Border{Left: "┆"}, false, false, false, true).
			BorderForeground(dimText).
			PaddingLeft(1),

		ToolRunning: lipgloss.NewStyle().
			Bold(true).
			Foreground(cyan),
		ToolOK: lipgloss.NewStyle().
			Bold(true).
			Foreground(green),
		ToolErr: lipgloss.NewStyle().
			Bold(true).
			Foreground(red),
		ToolSummary: lipgloss.NewStyle().
			Foreground(fg),
		ToolPreview: lipgloss.NewStyle().
			Foreground(muted),
		ToolDuration: lipgloss.NewStyle().
			Foreground(dimText),
		Subagent: lipgloss.NewStyle().
			Bold(true).
			Foreground(amber),

		DiagBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(amber).
			Padding(0, 1),
		DiagErr: lipgloss.NewStyle().
			Bold(true).
			Foreground(red),
		DiagWarn: lipgloss.NewStyle().
			Foreground(amber),
		ErrorText: lipgloss.NewStyle().
			Bold(true).
			Foreground(red),
		SuccessText: lipgloss.NewStyle().
			Bold(true).
			Foreground(green),

		ApprovalBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(amber).
			Padding(0, 1),
		ApprovalBoxDanger: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(red).
			Padding(0, 1),
		ApprovalTitle: lipgloss.NewStyle().
			Bold(true).
			Foreground(amber),
		ApprovalDangerTitle: lipgloss.NewStyle().
			Bold(true).
			Foreground(red),
		ApprovalKey: lipgloss.NewStyle().
			Bold(true).
			Foreground(onAccent).
			Background(green).
			Padding(0, 1),
		ApprovalKeyDeny: lipgloss.NewStyle().
			Bold(true).
			Foreground(onRed).
			Background(redBg).
			Padding(0, 1),
		DiffAdd: lipgloss.NewStyle().
			Foreground(green),
		DiffDel: lipgloss.NewStyle().
			Foreground(red),

		PopupBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(border).
			Padding(0, 1),
		PopupItem: lipgloss.NewStyle().
			Foreground(fg),
		PopupSelected: lipgloss.NewStyle().
			Bold(true).
			Foreground(accent),
		PopupDesc: lipgloss.NewStyle().
			Foreground(muted),
		PopupCount: lipgloss.NewStyle().
			Foreground(dimText),

		InputBoxFocused: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(accent).
			Padding(0, 1),
		InputBoxBusy: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(border).
			Padding(0, 1),
		Footer: lipgloss.NewStyle().
			Foreground(muted),
		FooterKey: lipgloss.NewStyle().
			Bold(true).
			Foreground(fg),
		ScrollNotice: lipgloss.NewStyle().
			Bold(true).
			Foreground(amber),
	}
}

// TextareaStyles builds adaptive Bubbles v2 textarea styles with a clean transparent
// cursor line so both light and dark terminals render crisply.
func (t Theme) TextareaStyles(isSetup bool) textarea.Styles {
	st := textarea.DefaultStyles(t.IsDark)
	promptColor := t.AccentColor
	if isSetup {
		promptColor = t.SetupColor
	}

	st.Focused.Base = lipgloss.NewStyle().Foreground(t.FgColor)
	st.Focused.Text = lipgloss.NewStyle().Foreground(t.FgColor)
	st.Focused.CursorLine = lipgloss.NewStyle()
	st.Focused.Prompt = lipgloss.NewStyle().Bold(true).Foreground(promptColor)
	st.Focused.Placeholder = lipgloss.NewStyle().Foreground(t.MutedColor)
	st.Focused.EndOfBuffer = lipgloss.NewStyle()

	st.Blurred.Base = lipgloss.NewStyle().Foreground(t.MutedColor)
	st.Blurred.Text = lipgloss.NewStyle().Foreground(t.MutedColor)
	st.Blurred.CursorLine = lipgloss.NewStyle()
	st.Blurred.Prompt = lipgloss.NewStyle().Foreground(t.MutedColor)
	st.Blurred.Placeholder = lipgloss.NewStyle().Foreground(t.MutedColor)
	st.Blurred.EndOfBuffer = lipgloss.NewStyle()

	st.Cursor.Color = promptColor
	return st
}
