package tui

import "github.com/charmbracelet/lipgloss"

// Theme holds adaptive dark/light styles shared across the weft TUI.
type Theme struct {
	Brand       lipgloss.Style
	ModeBadge       lipgloss.Style
	SetupBadge      lipgloss.Style
	SetupOuterFrame lipgloss.Style
	SetupHeaderBar  lipgloss.Style
	SetupNotice     lipgloss.Style
	SetupRule       lipgloss.Style
	SetupInputBox   lipgloss.Style
	HeaderBar       lipgloss.Style
	HeaderKey   lipgloss.Style
	HeaderVal   lipgloss.Style
	Muted       lipgloss.Style
	SubtleRule  lipgloss.Style
	BadgeVision lipgloss.Style
	BadgeThink  lipgloss.Style
	BadgeUsage  lipgloss.Style
	BadgeImage  lipgloss.Style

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

	ApprovalBox     lipgloss.Style
	ApprovalTitle   lipgloss.Style
	ApprovalKey     lipgloss.Style
	ApprovalKeyDeny lipgloss.Style
	DiffAdd         lipgloss.Style
	DiffDel         lipgloss.Style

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

// DefaultTheme creates a polished adaptive theme for dark and light terminals.
func DefaultTheme() Theme {
	accent := lipgloss.AdaptiveColor{Light: "#0D7C66", Dark: "#5EEAD4"}
	accent2 := lipgloss.AdaptiveColor{Light: "#4F46E5", Dark: "#818CF8"}
	orange := lipgloss.AdaptiveColor{Light: "#EA580C", Dark: "#F97316"}
	orangeBg := lipgloss.AdaptiveColor{Light: "#FFF7ED", Dark: "#2A1608"}
	amber := lipgloss.AdaptiveColor{Light: "#B45309", Dark: "#FBBF24"}
	green := lipgloss.AdaptiveColor{Light: "#15803D", Dark: "#4ADE80"}
	red := lipgloss.AdaptiveColor{Light: "#DC2626", Dark: "#F87171"}
	cyan := lipgloss.AdaptiveColor{Light: "#0369A1", Dark: "#38BDF8"}
	border := lipgloss.AdaptiveColor{Light: "#D1D5DB", Dark: "#374151"}
	muted := lipgloss.AdaptiveColor{Light: "#6B7280", Dark: "#9CA3AF"}
	dimText := lipgloss.AdaptiveColor{Light: "#9CA3AF", Dark: "#6B7280"}
	fg := lipgloss.AdaptiveColor{Light: "#111827", Dark: "#F3F4F6"}
	headerBg := lipgloss.AdaptiveColor{Light: "#F3F4F6", Dark: "#161B26"}
	badgeBg := lipgloss.AdaptiveColor{Light: "#E5E7EB", Dark: "#1F2937"}

	return Theme{
		Brand: lipgloss.NewStyle().
			Bold(true).
			Foreground(accent),
		ModeBadge: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.AdaptiveColor{Light: "#FFFFFF", Dark: "#0B1020"}).
			Background(accent).
			Padding(0, 1),
		SetupBadge: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.AdaptiveColor{Light: "#FFFFFF", Dark: "#1A0A00"}).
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
		ApprovalTitle: lipgloss.NewStyle().
			Bold(true).
			Foreground(amber),
		ApprovalKey: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.AdaptiveColor{Light: "#FFFFFF", Dark: "#0B1020"}).
			Background(green).
			Padding(0, 1),
		ApprovalKeyDeny: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.AdaptiveColor{Light: "#FFFFFF", Dark: "#FFFFFF"}).
			Background(red).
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
