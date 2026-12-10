package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/dotenv"
	"github.com/yankeguo/weft/internal/modelsdev"
	"github.com/yankeguo/weft/internal/ui"
)

// ErrSetupCancelled is returned when the user cancels the setup wizard with Ctrl+C / Esc.
var ErrSetupCancelled = errors.New("setup cancelled")

var (
	wizAccent  = lipgloss.AdaptiveColor{Light: "#EA580C", Dark: "#F97316"}
	wizAccent2 = lipgloss.AdaptiveColor{Light: "#D97706", Dark: "#FB923C"}
	wizAmber   = lipgloss.AdaptiveColor{Light: "#B45309", Dark: "#FBBF24"}
	wizGreen   = lipgloss.AdaptiveColor{Light: "#15803D", Dark: "#4ADE80"}
	wizRed     = lipgloss.AdaptiveColor{Light: "#DC2626", Dark: "#F87171"}
	wizCyan    = lipgloss.AdaptiveColor{Light: "#0369A1", Dark: "#38BDF8"}
	wizMuted   = lipgloss.AdaptiveColor{Light: "#6B7280", Dark: "#9CA3AF"}
	wizBorder  = lipgloss.AdaptiveColor{Light: "#D1D5DB", Dark: "#374151"}
	wizBadgeBg = lipgloss.AdaptiveColor{Light: "#E5E7EB", Dark: "#1F2937"}
	wizFg      = lipgloss.AdaptiveColor{Light: "#111827", Dark: "#F3F4F6"}

	styleTitle = lipgloss.NewStyle().
			Bold(true).
			Foreground(wizAccent)

	styleSubtitle = lipgloss.NewStyle().
			Foreground(wizMuted)

	styleStepActive = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.AdaptiveColor{Light: "#FFFFFF", Dark: "#0B1020"}).
			Background(wizAccent).
			Padding(0, 1)

	styleStepDone = lipgloss.NewStyle().
			Foreground(wizGreen)

	styleStepDim = lipgloss.NewStyle().
			Foreground(wizMuted)

	styleSelected = lipgloss.NewStyle().
			Bold(true).
			Foreground(wizAccent)

	styleBadgeDefault = lipgloss.NewStyle().
				Bold(true).
				Foreground(wizGreen).
				Background(wizBadgeBg).
				Padding(0, 1)

	styleBadgeAction = lipgloss.NewStyle().
				Bold(true).
				Foreground(wizAccent2)

	styleBadgeVision = lipgloss.NewStyle().
				Foreground(wizCyan).
				Background(wizBadgeBg).
				Padding(0, 1)

	styleBadgeReason = lipgloss.NewStyle().
				Foreground(wizAmber).
				Background(wizBadgeBg).
				Padding(0, 1)

	styleBadgeWarn = lipgloss.NewStyle().
			Foreground(wizRed)

	styleFrame = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(wizAccent).
			Padding(1, 2)

	styleBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(wizBorder).
			Padding(0, 1)

	styleActiveBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(wizAccent).
			Padding(0, 1)

	styleHelp = lipgloss.NewStyle().
			Foreground(wizMuted)

	styleError = lipgloss.NewStyle().
			Foreground(wizRed).
			Bold(true)

	styleOK = lipgloss.NewStyle().
		Foreground(wizGreen)

	styleFieldLabel = lipgloss.NewStyle().
			Foreground(wizFg)
)

var (
	wizardProtocols = []string{
		config.ProviderOpenAI,
		config.ProviderOpenAIResponses,
		config.ProviderAnthropic,
		config.ProviderGemini,
	}
	wizardEfforts = []string{
		config.EffortNone,
		config.EffortMinimal,
		config.EffortLow,
		config.EffortMedium,
		config.EffortHigh,
		config.EffortXHigh,
		config.EffortMax,
	}
)

const customProviderID = "__custom__"

// OrderedModelsForSetup returns models sorted with default: true models pinned first,
// followed by non-default models in alphabetical order.
func OrderedModelsForSetup(reg *config.Registry) []*config.ModelConfig {
	if reg == nil {
		return nil
	}
	var defaults, others []*config.ModelConfig
	for _, n := range reg.ModelNames() {
		m := reg.Models[n]
		if m.Default {
			defaults = append(defaults, m)
		} else {
			others = append(others, m)
		}
	}
	return append(defaults, others...)
}

// SetupModelChoice holds the user's decision from the unified setup model selection screen.
type SetupModelChoice struct {
	Existing *config.ModelConfig // Non-nil when user picked an existing model in ./models/
	NewDraft *ModelDraft         // Non-nil when user completed the models.dev creation wizard
	Catalog  *modelsdev.Catalog  // Cached models.dev catalog if fetched during wizard
}

type wizardStep int

const (
	stepSelectModel wizardStep = iota
	stepLoading
	stepProvider
	stepModel
	stepConfig
	stepCredentials
)

type catalogLoadedMsg struct {
	catalog *modelsdev.Catalog
	err     error
}

type modelWizard struct {
	ctx                context.Context
	client             *http.Client
	apiURL             string
	rootDir            string
	envCheck           func(string) (string, bool)
	existingModels     []*config.ModelConfig
	hasExistingDefault bool

	step           wizardStep
	width          int
	height         int
	spin           spinner.Model
	loadErr        string
	errMsg         string
	cancelled      bool
	completed      bool
	pickedExisting *config.ModelConfig
	catalog        *modelsdev.Catalog

	// Step 0: Select existing model or launch new-model wizard
	selectCursor int
	selectOffset int

	// Step 1: Provider selection
	provSearch   textinput.Model
	provFiltered []modelsdev.Provider
	provCursor   int
	provOffset   int
	selectedProv modelsdev.Provider
	isCustom     bool

	// Step 2: Model selection
	modSearch   textinput.Model
	modFiltered []modelsdev.Model
	modCursor   int
	modOffset   int
	selectedMod modelsdev.Model

	// Step 3: Model config form
	cfgFocus       int // 0:LocalName, 1:ModelID, 2:Protocol, 3:URL, 4:Default, 5:Vision, 6:Thinking, 7:Continue
	localNameInput textinput.Model
	modelIDInput   textinput.Model
	baseURLInput   textinput.Model
	protoIdx       int
	markDefault    bool
	vision         bool
	effortIdx      int
	ctxWindow      int
	maxTokens      int
	toolsOK        bool

	// Step 4: Credentials & confirm
	credFocus   int // 0:EnvVar, 1:APIKeyValue, 2:Save
	envVarInput textinput.Model
	apiKeyInput textinput.Model
}

func makeWizardInput(placeholder string, width int, password bool) textinput.Model {
	ti := textinput.New()
	ti.Placeholder = placeholder
	ti.Prompt = ""
	ti.Width = width
	if password {
		ti.EchoMode = textinput.EchoPassword
		ti.EchoCharacter = '•'
	}
	return ti
}

func newModelWizard(ctx context.Context, rootDir string, existing []*config.ModelConfig, client *http.Client, apiURL string) *modelWizard {
	envMap, _ := dotenv.LoadFile(filepath.Join(rootDir, ".env"))
	hasDef := false
	for _, m := range existing {
		if m.Default {
			hasDef = true
			break
		}
	}
	sp := spinner.New()
	sp.Spinner = spinner.Dot

	return &modelWizard{
		ctx:                ctx,
		client:             client,
		apiURL:             apiURL,
		rootDir:            rootDir,
		envCheck:           dotenv.Lookup(envMap),
		existingModels:     existing,
		hasExistingDefault: hasDef,
		step:               stepSelectModel,
		width:              100,
		height:             32,
		spin:               sp,
		toolsOK:            true,
		provSearch:         makeWizardInput("Type to filter providers (e.g. anthropic, openai, deepseek)...", 54, false),
		modSearch:          makeWizardInput("Type to filter models (e.g. sonnet, gpt-5, r1)...", 48, false),
		localNameInput:     makeWizardInput("e.g. claude-sonnet-4-6", 36, false),
		modelIDInput:       makeWizardInput("upstream model ID", 36, false),
		baseURLInput:       makeWizardInput("https://api.example.com/v1", 46, false),
		envVarInput:        makeWizardInput("e.g. OPENAI_API_KEY", 30, false),
		apiKeyInput:        makeWizardInput("paste API key (optional; saved to ./.env)", 44, true),
	}
}

func (m *modelWizard) Init() tea.Cmd {
	return m.spin.Tick
}

func (m *modelWizard) startCatalogFetchCmd() tea.Cmd {
	if m.catalog != nil {
		m.step = stepProvider
		m.provSearch.Focus()
		m.refreshProviders()
		return textinput.Blink
	}
	m.step = stepLoading
	m.loadErr = ""
	return tea.Batch(
		m.spin.Tick,
		func() tea.Msg {
			cat, err := modelsdev.Fetch(m.ctx, m.client, m.apiURL)
			return catalogLoadedMsg{catalog: cat, err: err}
		},
	)
}

func (m *modelWizard) listHeight() int {
	h := m.height - 17
	if h < 5 {
		h = 5
	}
	if h > 14 {
		h = 14
	}
	return h
}

func (m *modelWizard) frameWidth() int {
	w := m.width - 4
	if w > 104 {
		w = 104
	}
	if w < 56 {
		w = max(40, m.width-2)
	}
	return w
}

func (m *modelWizard) refreshProviders() {
	query := m.provSearch.Value()
	var list []modelsdev.Provider
	if m.catalog != nil {
		list = m.catalog.FilterProviders(query)
	}
	custom := modelsdev.Provider{
		ID:   customProviderID,
		Name: "Custom / Manual Endpoint (Ollama, vLLM, Proxy, etc.)",
		NPM:  "@ai-sdk/openai-compatible",
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" || strings.Contains("custom manual ollama vllm proxy openai-compatible", q) {
		list = append(list, custom)
	}
	m.provFiltered = list
	if m.provCursor >= len(list) {
		m.provCursor = max(0, len(list)-1)
	}
	m.provOffset = adjustScroll(m.provCursor, m.provOffset, m.listHeight())
}

func (m *modelWizard) refreshModels() {
	if m.catalog == nil {
		m.modFiltered = nil
		return
	}
	m.modFiltered = m.catalog.FilterModels(m.selectedProv.ID, m.modSearch.Value())
	if m.modCursor >= len(m.modFiltered) {
		m.modCursor = max(0, len(m.modFiltered)-1)
	}
	m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.listHeight())
}

func (m *modelWizard) populateDraftFromSelection() {
	m.markDefault = !m.hasExistingDefault
	if m.isCustom {
		m.localNameInput.SetValue("custom-model")
		m.modelIDInput.SetValue("")
		m.protoIdx = 0 // openai
		m.baseURLInput.SetValue("http://localhost:11434/v1")
		m.vision = false
		m.effortIdx = 0 // none
		m.ctxWindow = 128000
		m.maxTokens = 8192
		m.toolsOK = true
		m.envVarInput.SetValue("")
		m.apiKeyInput.SetValue("")
		return
	}

	proto := m.selectedProv.WeftProtocol()
	m.protoIdx = indexOfString(wizardProtocols, proto, 0)
	m.baseURLInput.SetValue(m.selectedProv.EffectiveBaseURL())
	m.localNameInput.SetValue(m.selectedMod.SuggestedLocalName())
	m.modelIDInput.SetValue(m.selectedMod.ID)
	m.vision = m.selectedMod.SupportsVision()
	m.toolsOK = m.selectedMod.ToolCall
	if !m.toolsOK && m.selectedMod.Family == "" {
		m.toolsOK = true
	}
	m.ctxWindow = m.selectedMod.Limit.Context
	m.maxTokens = m.selectedMod.Limit.Output
	if eff := m.selectedMod.DefaultThinkingEffort(); eff != "" {
		m.effortIdx = indexOfString(wizardEfforts, eff, 0)
	} else {
		m.effortIdx = 0
	}
	m.envVarInput.SetValue(m.selectedProv.PreferredEnvVar())
	m.apiKeyInput.SetValue("")
}

func (m *modelWizard) focusConfigField() tea.Cmd {
	m.localNameInput.Blur()
	m.modelIDInput.Blur()
	m.baseURLInput.Blur()
	switch m.cfgFocus {
	case 0:
		m.localNameInput.Focus()
		m.localNameInput.CursorEnd()
		return textinput.Blink
	case 1:
		m.modelIDInput.Focus()
		m.modelIDInput.CursorEnd()
		return textinput.Blink
	case 3:
		m.baseURLInput.Focus()
		m.baseURLInput.CursorEnd()
		return textinput.Blink
	}
	return nil
}

func (m *modelWizard) focusCredField() tea.Cmd {
	m.envVarInput.Blur()
	m.apiKeyInput.Blur()
	switch m.credFocus {
	case 0:
		m.envVarInput.Focus()
		m.envVarInput.CursorEnd()
		return textinput.Blink
	case 1:
		m.apiKeyInput.Focus()
		m.apiKeyInput.CursorEnd()
		return textinput.Blink
	}
	return nil
}

func (m *modelWizard) draft() ModelDraft {
	eff := wizardEfforts[m.effortIdx]
	if eff == config.EffortNone {
		eff = ""
	}
	return ModelDraft{
		LocalName:      strings.TrimSpace(m.localNameInput.Value()),
		Provider:       wizardProtocols[m.protoIdx],
		URL:            strings.TrimSpace(m.baseURLInput.Value()),
		ModelID:        strings.TrimSpace(m.modelIDInput.Value()),
		EnvVar:         strings.TrimSpace(m.envVarInput.Value()),
		APIKeyValue:    strings.TrimSpace(m.apiKeyInput.Value()),
		Default:        m.markDefault,
		Vision:         m.vision,
		Tools:          m.toolsOK,
		Streaming:      true,
		ContextWindow:  m.ctxWindow,
		MaxTokens:      m.maxTokens,
		ThinkingEffort: eff,
	}
}

func (m *modelWizard) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.syncInputWidths()
		m.selectOffset = adjustScroll(m.selectCursor, m.selectOffset, m.listHeight())
		m.provOffset = adjustScroll(m.provCursor, m.provOffset, m.listHeight())
		m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.listHeight())
		return m, nil

	case tea.MouseMsg:
		return m.handleMouse(msg)

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd

	case catalogLoadedMsg:
		if msg.err != nil {
			m.loadErr = fmt.Sprintf("Unable to fetch models.dev (%v). Falling back to Custom / Manual setup.", msg.err)
			m.catalog = &modelsdev.Catalog{}
		} else {
			m.catalog = msg.catalog
		}
		m.step = stepProvider
		m.provSearch.Focus()
		m.refreshProviders()
		return m, textinput.Blink

	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			m.cancelled = true
			return m, tea.Quit
		}
		m.errMsg = ""
		switch m.step {
		case stepSelectModel:
			return m.updateSelectModel(msg)
		case stepProvider:
			return m.updateProvider(msg)
		case stepModel:
			return m.updateModel(msg)
		case stepConfig:
			return m.updateConfig(msg)
		case stepCredentials:
			return m.updateCredentials(msg)
		}
	}

	// Pass blink / non-key messages to active textinput.
	return m.forwardToActiveInput(msg)
}

func (m *modelWizard) forwardToActiveInput(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch m.step {
	case stepProvider:
		m.provSearch, cmd = m.provSearch.Update(msg)
	case stepModel:
		m.modSearch, cmd = m.modSearch.Update(msg)
	case stepConfig:
		switch m.cfgFocus {
		case 0:
			m.localNameInput, cmd = m.localNameInput.Update(msg)
		case 1:
			m.modelIDInput, cmd = m.modelIDInput.Update(msg)
		case 3:
			m.baseURLInput, cmd = m.baseURLInput.Update(msg)
		}
	case stepCredentials:
		switch m.credFocus {
		case 0:
			m.envVarInput, cmd = m.envVarInput.Update(msg)
		case 1:
			m.apiKeyInput, cmd = m.apiKeyInput.Update(msg)
		}
	}
	return m, cmd
}

func (m *modelWizard) syncInputWidths() {
	fw := m.frameWidth()
	searchW := max(24, fw-24)
	m.provSearch.Width = searchW
	m.modSearch.Width = max(20, fw-36)
	fieldW := max(24, fw-32)
	m.localNameInput.Width = min(44, fieldW)
	m.modelIDInput.Width = min(44, fieldW)
	m.baseURLInput.Width = min(56, fieldW)
	m.envVarInput.Width = min(36, fieldW)
	m.apiKeyInput.Width = min(52, fieldW)
}

func (m *modelWizard) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if msg.Button != tea.MouseButtonWheelUp && msg.Button != tea.MouseButtonWheelDown {
		return m, nil
	}
	delta := 1
	if msg.Button == tea.MouseButtonWheelUp {
		delta = -1
	}
	switch m.step {
	case stepSelectModel:
		total := len(m.existingModels) + 1
		m.selectCursor = clampInt(m.selectCursor+delta, 0, max(0, total-1))
		m.selectOffset = adjustScroll(m.selectCursor, m.selectOffset, m.listHeight())
	case stepProvider:
		m.provCursor = clampInt(m.provCursor+delta, 0, max(0, len(m.provFiltered)-1))
		m.provOffset = adjustScroll(m.provCursor, m.provOffset, m.listHeight())
	case stepModel:
		m.modCursor = clampInt(m.modCursor+delta, 0, max(0, len(m.modFiltered)-1))
		m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.listHeight())
	}
	return m, nil
}

func (m *modelWizard) updateSelectModel(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	totalItems := len(m.existingModels) + 1
	switch msg.Type {
	case tea.KeyEsc:
		m.cancelled = true
		return m, tea.Quit
	case tea.KeyUp:
		if m.selectCursor > 0 {
			m.selectCursor--
			m.selectOffset = adjustScroll(m.selectCursor, m.selectOffset, m.listHeight())
		}
	case tea.KeyDown:
		if m.selectCursor+1 < totalItems {
			m.selectCursor++
			m.selectOffset = adjustScroll(m.selectCursor, m.selectOffset, m.listHeight())
		}
	case tea.KeyPgUp:
		m.selectCursor = max(0, m.selectCursor-m.listHeight())
		m.selectOffset = adjustScroll(m.selectCursor, m.selectOffset, m.listHeight())
	case tea.KeyPgDown:
		m.selectCursor = min(max(0, totalItems-1), m.selectCursor+m.listHeight())
		m.selectOffset = adjustScroll(m.selectCursor, m.selectOffset, m.listHeight())
	case tea.KeyEnter:
		if m.selectCursor < len(m.existingModels) {
			m.pickedExisting = m.existingModels[m.selectCursor]
			m.completed = true
			return m, tea.Quit
		}
		return m, m.startCatalogFetchCmd()
	}
	return m, nil
}

func (m *modelWizard) updateProvider(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc:
		if m.provSearch.Value() != "" {
			m.provSearch.SetValue("")
			m.provCursor = 0
			m.refreshProviders()
			return m, nil
		}
		m.provSearch.Blur()
		m.step = stepSelectModel
		return m, nil
	case tea.KeyUp:
		if m.provCursor > 0 {
			m.provCursor--
			m.provOffset = adjustScroll(m.provCursor, m.provOffset, m.listHeight())
		}
		return m, nil
	case tea.KeyDown:
		if m.provCursor+1 < len(m.provFiltered) {
			m.provCursor++
			m.provOffset = adjustScroll(m.provCursor, m.provOffset, m.listHeight())
		}
		return m, nil
	case tea.KeyPgUp:
		m.provCursor = max(0, m.provCursor-m.listHeight())
		m.provOffset = adjustScroll(m.provCursor, m.provOffset, m.listHeight())
		return m, nil
	case tea.KeyPgDown:
		m.provCursor = min(max(0, len(m.provFiltered)-1), m.provCursor+m.listHeight())
		m.provOffset = adjustScroll(m.provCursor, m.provOffset, m.listHeight())
		return m, nil
	case tea.KeyEnter:
		if len(m.provFiltered) == 0 {
			return m, nil
		}
		picked := m.provFiltered[m.provCursor]
		m.selectedProv = picked
		m.provSearch.Blur()
		if picked.ID == customProviderID {
			m.isCustom = true
			m.populateDraftFromSelection()
			m.cfgFocus = 0
			m.step = stepConfig
			return m, m.focusConfigField()
		}
		m.isCustom = false
		m.modSearch.SetValue("")
		m.modSearch.Focus()
		m.modCursor = 0
		m.modOffset = 0
		m.refreshModels()
		m.step = stepModel
		return m, textinput.Blink
	}

	prev := m.provSearch.Value()
	var cmd tea.Cmd
	m.provSearch, cmd = m.provSearch.Update(msg)
	if m.provSearch.Value() != prev {
		m.provCursor = 0
		m.refreshProviders()
	}
	return m, cmd
}

func (m *modelWizard) updateModel(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc:
		if m.modSearch.Value() != "" {
			m.modSearch.SetValue("")
			m.modCursor = 0
			m.refreshModels()
			return m, nil
		}
		m.modSearch.Blur()
		m.provSearch.Focus()
		m.step = stepProvider
		return m, textinput.Blink
	case tea.KeyUp:
		if m.modCursor > 0 {
			m.modCursor--
			m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.listHeight())
		}
		return m, nil
	case tea.KeyDown:
		if m.modCursor+1 < len(m.modFiltered) {
			m.modCursor++
			m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.listHeight())
		}
		return m, nil
	case tea.KeyPgUp:
		m.modCursor = max(0, m.modCursor-m.listHeight())
		m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.listHeight())
		return m, nil
	case tea.KeyPgDown:
		m.modCursor = min(max(0, len(m.modFiltered)-1), m.modCursor+m.listHeight())
		m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.listHeight())
		return m, nil
	case tea.KeyEnter:
		if len(m.modFiltered) == 0 {
			return m, nil
		}
		m.selectedMod = m.modFiltered[m.modCursor]
		m.modSearch.Blur()
		m.populateDraftFromSelection()
		m.cfgFocus = 0
		m.step = stepConfig
		return m, m.focusConfigField()
	}

	prev := m.modSearch.Value()
	var cmd tea.Cmd
	m.modSearch, cmd = m.modSearch.Update(msg)
	if m.modSearch.Value() != prev {
		m.modCursor = 0
		m.refreshModels()
	}
	return m, cmd
}

func (m *modelWizard) updateConfig(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	const totalFields = 8 // 0..6 fields, 7 = Continue button
	switch msg.Type {
	case tea.KeyEsc:
		m.localNameInput.Blur()
		m.modelIDInput.Blur()
		m.baseURLInput.Blur()
		if m.isCustom {
			m.provSearch.Focus()
			m.step = stepProvider
		} else {
			m.modSearch.Focus()
			m.step = stepModel
		}
		return m, textinput.Blink
	case tea.KeyUp, tea.KeyShiftTab:
		m.cfgFocus = (m.cfgFocus + totalFields - 1) % totalFields
		return m, m.focusConfigField()
	case tea.KeyDown, tea.KeyTab:
		m.cfgFocus = (m.cfgFocus + 1) % totalFields
		return m, m.focusConfigField()
	case tea.KeyLeft:
		if m.cycleConfigOption(-1) {
			return m, nil
		}
	case tea.KeyRight, tea.KeySpace:
		if m.cycleConfigOption(1) {
			return m, nil
		}
	case tea.KeyEnter:
		if m.cfgFocus < totalFields-1 {
			m.cfgFocus++
			return m, m.focusConfigField()
		}
		localName := strings.TrimSpace(m.localNameInput.Value())
		if localName == "" {
			m.errMsg = "Model file name is required."
			m.cfgFocus = 0
			return m, m.focusConfigField()
		}
		if strings.Contains(localName, "..") || strings.ContainsAny(localName, "\\\x00") {
			m.errMsg = "Model file name must not contain '..' or backslashes."
			m.cfgFocus = 0
			return m, m.focusConfigField()
		}
		if strings.TrimSpace(m.modelIDInput.Value()) == "" {
			m.errMsg = "Upstream model ID is required."
			m.cfgFocus = 1
			return m, m.focusConfigField()
		}
		m.localNameInput.Blur()
		m.modelIDInput.Blur()
		m.baseURLInput.Blur()
		m.credFocus = 1
		if strings.TrimSpace(m.envVarInput.Value()) == "" {
			m.credFocus = 0
		}
		m.step = stepCredentials
		return m, m.focusCredField()
	}

	return m.forwardToActiveInput(msg)
}

func (m *modelWizard) cycleConfigOption(delta int) bool {
	switch m.cfgFocus {
	case 2:
		m.protoIdx = (m.protoIdx + delta + len(wizardProtocols)) % len(wizardProtocols)
		if m.isCustom || m.selectedProv.API == "" {
			m.baseURLInput.SetValue(config.DefaultBaseURL(wizardProtocols[m.protoIdx]))
		}
		return true
	case 4:
		m.markDefault = !m.markDefault
		return true
	case 5:
		m.vision = !m.vision
		return true
	case 6:
		m.effortIdx = (m.effortIdx + delta + len(wizardEfforts)) % len(wizardEfforts)
		return true
	default:
		return false
	}
}
func (m *modelWizard) updateCredentials(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	const totalFields = 3 // 0:EnvVar, 1:APIKeyValue, 2:Save
	switch msg.Type {
	case tea.KeyEsc:
		m.envVarInput.Blur()
		m.apiKeyInput.Blur()
		m.step = stepConfig
		return m, m.focusConfigField()
	case tea.KeyUp, tea.KeyShiftTab:
		m.credFocus = (m.credFocus + totalFields - 1) % totalFields
		return m, m.focusCredField()
	case tea.KeyDown, tea.KeyTab:
		m.credFocus = (m.credFocus + 1) % totalFields
		return m, m.focusCredField()
	case tea.KeyEnter:
		if m.credFocus < totalFields-1 {
			m.credFocus++
			return m, m.focusCredField()
		}
		if strings.TrimSpace(m.apiKeyInput.Value()) != "" && strings.TrimSpace(m.envVarInput.Value()) == "" {
			m.errMsg = "Provide an environment variable name to store the API key in .env."
			m.credFocus = 0
			return m, m.focusCredField()
		}
		m.completed = true
		return m, tea.Quit
	}

	return m.forwardToActiveInput(msg)
}

func (m *modelWizard) View() string {
	var body strings.Builder

	if m.step == stepSelectModel {
		body.WriteString(styleStepActive.Render("⚠ SETUP MODE"))
		body.WriteString("  " + styleTitle.Render("weft setup"))
		body.WriteString("  " + styleSubtitle.Render("Choose a model or configure a new one"))
		body.WriteString("\n\n")
		body.WriteString(m.viewSelectModel())
		return m.placeFrame(body.String())
	}

	body.WriteString(styleStepActive.Render("⚠ SETUP MODE"))
	body.WriteString("  " + styleTitle.Render("weft setup — Configure Model"))
	body.WriteString("  ")
	body.WriteString(styleSubtitle.Render("(source: models.dev)"))
	body.WriteString("\n")
	body.WriteString(m.renderStepsHeader())
	body.WriteString("\n\n")

	if m.loadErr != "" {
		body.WriteString(styleBadgeWarn.Render("⚠ " + m.loadErr))
		body.WriteString("\n\n")
	}

	switch m.step {
	case stepLoading:
		fmt.Fprintf(&body, "%s Fetching model catalog from %s...\n",
			styleSelected.Render(m.spin.View()), m.apiURLOrDefault())
		body.WriteString("\n" + styleHelp.Render("Ctrl+C to cancel"))
	case stepProvider:
		body.WriteString(m.viewProvider())
	case stepModel:
		body.WriteString(m.viewModel())
	case stepConfig:
		body.WriteString(m.viewConfig())
	case stepCredentials:
		body.WriteString(m.viewCredentials())
	}

	if m.errMsg != "" {
		body.WriteString("\n" + styleError.Render("✗ "+m.errMsg))
	}
	return m.placeFrame(body.String())
}

func (m *modelWizard) placeFrame(content string) string {
	card := styleFrame.Width(m.frameWidth()).Render(content)
	if m.width > 0 && m.height > 0 {
		return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, card)
	}
	return card
}

func (m *modelWizard) viewSelectModel() string {
	var sb strings.Builder
	innerW := max(40, m.frameWidth()-6)
	totalItems := len(m.existingModels) + 1

	if len(m.existingModels) == 0 {
		sb.WriteString(styleSubtitle.Render("No models configured in ./models/ yet. Start the guided wizard to add your first default model:"))
		sb.WriteString("\n\n")
	} else {
		sb.WriteString(styleSubtitle.Render("Default models appear first. Pick one for this setup session, or add a new model via models.dev:"))
		sb.WriteString("\n\n")
	}

	h := m.listHeight()
	end := min(totalItems, m.selectOffset+h)
	nameCol := min(24, max(16, innerW/4))
	metaCol := min(32, max(18, innerW/3))

	for i := m.selectOffset; i < end; i++ {
		if i == len(m.existingModels) {
			if len(m.existingModels) > 0 && i > m.selectOffset {
				sb.WriteString("\n")
			}
			cursor := "  "
			label := "+ Configure a new model (models.dev wizard)"
			if m.selectCursor == i {
				cursor = styleSelected.Render("▸ ")
				label = styleBadgeAction.Render(label)
			} else {
				label = styleSubtitle.Render(label)
			}
			sb.WriteString(cursor + label + "\n")
			continue
		}

		mod := m.existingModels[i]
		cursor := "  "
		namePlain := padRightDisplay(truncateDisplay(mod.Name, nameCol), nameCol)
		nameStyled := namePlain
		if i == m.selectCursor {
			cursor = styleSelected.Render("▸ ")
			nameStyled = styleSelected.Render(namePlain)
		}
		metaPlain := padRightDisplay(truncateDisplay(fmt.Sprintf("%s / %s", mod.Provider, mod.EffectiveModelID()), metaCol), metaCol)
		metaStyled := styleSubtitle.Render(metaPlain)

		var badges []string
		if mod.Default {
			badges = append(badges, styleBadgeDefault.Render("★ default"))
		}
		if mod.Vision {
			badges = append(badges, styleBadgeVision.Render("vision"))
		}
		if mod.Thinking.Enabled {
			badges = append(badges, styleBadgeReason.Render("thinking"))
		}
		if len(mod.MissingEnvVars) > 0 {
			badges = append(badges, styleBadgeWarn.Render("⚠ unset key"))
		}
		sb.WriteString(cursor + nameStyled + " " + metaStyled)
		if len(badges) > 0 {
			sb.WriteString(" " + strings.Join(badges, " "))
		}
		sb.WriteString("\n")
	}

	if totalItems > h {
		sb.WriteString(renderScrollStatus(m.selectCursor, m.selectOffset, end, totalItems) + "\n")
	}

	sb.WriteString("\n" + styleHelp.Render("↑/↓ navigate · Enter select · Esc/Ctrl+C cancel"))
	return sb.String()
}

func (m *modelWizard) apiURLOrDefault() string {
	if strings.TrimSpace(m.apiURL) != "" {
		return m.apiURL
	}
	return modelsdev.DefaultAPIURL
}

func (m *modelWizard) renderStepsHeader() string {
	labels := []struct {
		step wizardStep
		name string
	}{
		{stepProvider, "1. Provider"},
		{stepModel, "2. Model"},
		{stepConfig, "3. Parameters"},
		{stepCredentials, "4. API Key"},
	}
	parts := make([]string, 0, len(labels))
	for _, item := range labels {
		switch {
		case m.step == item.step:
			parts = append(parts, styleStepActive.Render(item.name))
		case m.step > item.step:
			parts = append(parts, styleStepDone.Render("✓ "+item.name))
		default:
			parts = append(parts, styleStepDim.Render(item.name))
		}
	}
	return strings.Join(parts, "  →  ")
}

func (m *modelWizard) viewProvider() string {
	var sb strings.Builder
	innerW := max(40, m.frameWidth()-6)
	searchBox := styleActiveBox.Width(innerW).Render(
		styleSubtitle.Render("Filter: ") + m.provSearch.View() +
			"  " + styleSubtitle.Render(fmt.Sprintf("(%d)", len(m.provFiltered))),
	)
	sb.WriteString(searchBox + "\n\n")

	h := m.listHeight()
	end := min(len(m.provFiltered), m.provOffset+h)
	nameCol := min(28, max(18, innerW/3))
	metaMax := max(16, innerW-nameCol-4)

	for i := m.provOffset; i < end; i++ {
		p := m.provFiltered[i]
		cursor := "  "
		if p.ID == customProviderID {
			name := truncateDisplay(p.Name, innerW-4)
			if i == m.provCursor {
				cursor = styleSelected.Render("▸ ")
				name = styleSelected.Render(name)
			}
			sb.WriteString(cursor + name + "\n")
			continue
		}
		namePlain := padRightDisplay(truncateDisplay(p.Name, nameCol), nameCol)
		nameStyled := namePlain
		if i == m.provCursor {
			cursor = styleSelected.Render("▸ ")
			nameStyled = styleSelected.Render(namePlain)
		}
		meta := styleSubtitle.Render(truncateDisplay(fmt.Sprintf("[%s] %d models · %s", p.ID, len(p.Models), p.WeftProtocol()), metaMax))
		sb.WriteString(cursor + nameStyled + " " + meta + "\n")
	}
	if len(m.provFiltered) == 0 {
		sb.WriteString(styleSubtitle.Render("  (no providers match your filter)\n"))
	} else if len(m.provFiltered) > h {
		sb.WriteString(renderScrollStatus(m.provCursor, m.provOffset, end, len(m.provFiltered)) + "\n")
	}

	sb.WriteString("\n" + styleHelp.Render("Type to filter · ↑/↓ navigate · PgUp/PgDn page · Enter select · Esc back"))
	return sb.String()
}

func (m *modelWizard) viewModel() string {
	var sb strings.Builder
	innerW := max(40, m.frameWidth()-6)
	searchBox := styleActiveBox.Width(innerW).Render(
		styleSelected.Render(m.selectedProv.Name) + styleSubtitle.Render("  /  Filter: ") + m.modSearch.View() +
			"  " + styleSubtitle.Render(fmt.Sprintf("(%d)", len(m.modFiltered))),
	)
	sb.WriteString(searchBox + "\n\n")

	h := m.listHeight()
	end := min(len(m.modFiltered), m.modOffset+h)
	idCol := min(36, max(20, innerW*4/9))
	limCol := 9

	for i := m.modOffset; i < end; i++ {
		mod := m.modFiltered[i]
		cursor := "  "
		idPlain := padRightDisplay(truncateDisplay(mod.ID, idCol), idCol)
		idStyled := idPlain
		if i == m.modCursor {
			cursor = styleSelected.Render("▸ ")
			idStyled = styleSelected.Render(idPlain)
		}
		limPlain := ""
		if mod.Limit.Context > 0 {
			limPlain = fmt.Sprintf("ctx:%dk", mod.Limit.Context/1000)
		}
		limStyled := styleSubtitle.Render(padRightDisplay(limPlain, limCol))

		var badges []string
		if mod.SupportsVision() {
			badges = append(badges, styleBadgeVision.Render("vision"))
		}
		if mod.Reasoning {
			badges = append(badges, styleBadgeReason.Render("thinking"))
		}
		if strings.EqualFold(mod.Status, "deprecated") {
			badges = append(badges, styleBadgeWarn.Render("deprecated"))
		}
		sb.WriteString(cursor + idStyled + " " + limStyled)
		if len(badges) > 0 {
			sb.WriteString(" " + strings.Join(badges, " "))
		}
		sb.WriteString("\n")
	}
	if len(m.modFiltered) == 0 {
		sb.WriteString(styleSubtitle.Render("  (no models match your filter)\n"))
	} else if len(m.modFiltered) > h {
		sb.WriteString(renderScrollStatus(m.modCursor, m.modOffset, end, len(m.modFiltered)) + "\n")
	}

	if len(m.modFiltered) > 0 && m.modCursor < len(m.modFiltered) {
		cur := m.modFiltered[m.modCursor]
		var info strings.Builder
		fmt.Fprintf(&info, "%s  %s", styleSelected.Render(cur.Name), styleSubtitle.Render("("+cur.ID+")"))
		var stats []string
		if cur.Limit.Context > 0 {
			stats = append(stats, fmt.Sprintf("Context: %dk", cur.Limit.Context/1000))
		}
		if cur.Limit.Output > 0 {
			stats = append(stats, fmt.Sprintf("Max Output: %d", cur.Limit.Output))
		}
		if cur.Cost.Input > 0 || cur.Cost.Output > 0 {
			stats = append(stats, fmt.Sprintf("Cost: $%.2f / $%.2f per 1M", cur.Cost.Input, cur.Cost.Output))
		}
		stats = append(stats, fmt.Sprintf("Tools: %v", cur.ToolCall))
		if len(stats) > 0 {
			info.WriteString("\n" + strings.Join(stats, "  ·  "))
		}
		if opts := cur.EffortOptions(); len(opts) > 0 {
			info.WriteString("\n" + styleSubtitle.Render("Thinking efforts: "+strings.Join(opts, ", ")))
		}
		if cur.Description != "" {
			info.WriteString("\n" + styleSubtitle.Render(truncateDisplay(cur.Description, max(50, innerW-4))))
		}
		sb.WriteString("\n" + styleBox.Width(innerW).Render(info.String()) + "\n")
	}

	sb.WriteString("\n" + styleHelp.Render("Type to filter · ↑/↓ navigate · PgUp/PgDn page · Enter select · Esc back"))
	return sb.String()
}

func (m *modelWizard) viewConfig() string {
	var sb strings.Builder
	defaultHint := "mark default: true in front matter"
	if m.hasExistingDefault {
		defaultHint = "another default model already exists (←/→ toggle)"
	}
	boolPill := func(v bool) string {
		if v {
			return "◀ yes ▶"
		}
		return "◀ no ▶"
	}
	rows := []struct {
		idx   int
		label string
		val   string
		hint  string
	}{
		{0, "Model file name", m.localNameInput.View(), "saved as ./models/" + strings.TrimSpace(m.localNameInput.Value()) + ".md"},
		{1, "Upstream model ID", m.modelIDInput.View(), "API model identifier"},
		{2, "Protocol", "◀ " + wizardProtocols[m.protoIdx] + " ▶", "←/→ switch protocol"},
		{3, "Base URL", m.baseURLInput.View(), "API endpoint base URL"},
		{4, "Set as default", boolPill(m.markDefault), defaultHint},
		{5, "Vision (images)", boolPill(m.vision), "←/→ or Space to toggle"},
		{6, "Thinking effort", "◀ " + wizardEfforts[m.effortIdx] + " ▶", "←/→ switch effort"},
	}

	const labelCol = 18
	for _, r := range rows {
		cursor := "  "
		val := r.val
		if m.cfgFocus == r.idx {
			cursor = styleSelected.Render("▸ ")
			if r.idx == 2 || r.idx == 4 || r.idx == 5 || r.idx == 6 {
				val = styleSelected.Render(val)
			}
		}
		labelStyled := styleFieldLabel.Render(padRightDisplay(r.label, labelCol))
		sb.WriteString(cursor + labelStyled + " : " + val + "\n")
		if m.cfgFocus == r.idx && r.hint != "" {
			sb.WriteString(strings.Repeat(" ", labelCol+5) + styleSubtitle.Render(r.hint) + "\n")
		}
	}

	sb.WriteString("\n")
	btn := "  [ Continue to API Key → ]"
	if m.cfgFocus == 7 {
		btn = styleStepActive.Render("▸ Continue to API Key →")
	}
	sb.WriteString(btn + "\n\n")
	sb.WriteString(styleHelp.Render("↑/↓/Tab switch field · ←/→ cycle options · Enter next · Esc back"))
	return sb.String()
}

func (m *modelWizard) viewCredentials() string {
	var sb strings.Builder
	const labelCol = 18

	envCursor := "  "
	if m.credFocus == 0 {
		envCursor = styleSelected.Render("▸ ")
	}
	envStatus := styleSubtitle.Render("leave empty for unauthenticated local model")
	if ev := strings.TrimSpace(m.envVarInput.Value()); ev != "" {
		if existing, ok := m.envCheck(ev); ok && existing != "" {
			envStatus = styleOK.Render("✓ already set in environment / .env")
		} else {
			envStatus = styleBadgeWarn.Render("○ not yet set — paste key below to save to ./.env")
		}
	}
	sb.WriteString(envCursor + styleFieldLabel.Render(padRightDisplay("Env variable name", labelCol)) + " : " + m.envVarInput.View() + "\n")
	sb.WriteString(strings.Repeat(" ", labelCol+5) + envStatus + "\n")

	keyCursor := "  "
	if m.credFocus == 1 {
		keyCursor = styleSelected.Render("▸ ")
	}
	sb.WriteString(keyCursor + styleFieldLabel.Render(padRightDisplay("API key (to .env)", labelCol)) + " : " + m.apiKeyInput.View() + "\n")

	sb.WriteString("\n")
	preview, _ := RenderModelMarkdown(m.draft())
	sb.WriteString(styleSubtitle.Render(fmt.Sprintf("Preview — ./models/%s.md:", strings.TrimSpace(m.localNameInput.Value()))) + "\n")
	sb.WriteString(styleActiveBox.Width(max(40, m.frameWidth()-6)).Render(strings.TrimRight(preview, "\n")) + "\n\n")

	btn := "  [ Save model & enter Setup TUI ]"
	if m.credFocus == 2 {
		btn = styleStepActive.Render("▸ Save model & enter Setup TUI")
	}
	sb.WriteString(btn + "\n\n")
	sb.WriteString(styleHelp.Render("↑/↓/Tab switch field · Enter confirm & save · Esc back · Ctrl+C cancel"))
	return sb.String()
}

// RunSetupModelSelector presents the unified model selection screen (default models pinned first,
// always including "+ Configure a new model (models.dev wizard)").
func RunSetupModelSelector(
	ctx context.Context,
	rootDir string,
	existing []*config.ModelConfig,
	isTTY bool,
	in io.Reader,
	out io.Writer,
	client *http.Client,
	apiURL string,
) (*SetupModelChoice, error) {
	if !isTTY {
		return runLineSetupModelSelector(existing, in, out)
	}
	wiz := newModelWizard(ctx, rootDir, existing, client, apiURL)
	prog := tea.NewProgram(
		wiz,
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
		tea.WithContext(ctx),
	)
	finalModel, err := prog.Run()
	if err != nil {
		return nil, err
	}
	res := finalModel.(*modelWizard)
	if res.cancelled || !res.completed {
		return nil, ErrSetupCancelled
	}
	if res.pickedExisting != nil {
		return &SetupModelChoice{
			Existing: res.pickedExisting,
			Catalog:  res.catalog,
		}, nil
	}
	d := res.draft()
	return &SetupModelChoice{
		NewDraft: &d,
		Catalog:  res.catalog,
	}, nil
}

func runLineSetupModelSelector(models []*config.ModelConfig, in io.Reader, out io.Writer) (*SetupModelChoice, error) {
	if len(models) == 0 {
		return nil, errors.New("no models configured in ./models/; run `weft setup` in an interactive terminal to launch the models.dev wizard")
	}
	fmt.Fprintln(out, "Select a model for setup (default models listed first):")
	for i, m := range models {
		tag := ""
		if m.Default {
			tag = " [default]"
		}
		fmt.Fprintf(out, "  [%d] %s%s (%s / %s)\n", i+1, m.Name, tag, m.Provider, m.EffectiveModelID())
	}
	fmt.Fprintf(out, "  [%d] + Configure a new model (models.dev wizard, requires TTY)\n", len(models)+1)
	fmt.Fprint(out, "Enter number or model name: ")

	line, err := ui.ReadLineUnbuffered(in)
	if err != nil && line == "" {
		return nil, ErrSetupCancelled
	}
	choice := strings.TrimSpace(line)
	if choice == "" {
		return &SetupModelChoice{Existing: models[0]}, nil
	}
	if idx, err := strconv.Atoi(choice); err == nil {
		if idx >= 1 && idx <= len(models) {
			return &SetupModelChoice{Existing: models[idx-1]}, nil
		}
		if idx == len(models)+1 {
			return nil, errors.New("models.dev wizard requires an interactive terminal (TTY)")
		}
	}
	for _, m := range models {
		if m.Name == choice {
			return &SetupModelChoice{Existing: m}, nil
		}
	}
	return nil, fmt.Errorf("invalid model selection %q", choice)
}

func renderScrollStatus(cursor, offset, end, total int) string {
	status := fmt.Sprintf("  %d / %d", cursor+1, total)
	if offset > 0 {
		status += " · ↑ more"
	}
	if end < total {
		status += " · ↓ more"
	}
	return styleSubtitle.Render(status)
}

func adjustScroll(cursor, offset, height int) int {
	if cursor < offset {
		return cursor
	}
	if cursor >= offset+height {
		return cursor - height + 1
	}
	return offset
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func indexOfString(list []string, target string, fallback int) int {
	for i, item := range list {
		if item == target {
			return i
		}
	}
	return fallback
}

func truncateDisplay(s string, maxW int) string {
	if maxW <= 0 || lipgloss.Width(s) <= maxW {
		return s
	}
	if maxW <= 2 {
		runes := []rune(s)
		if len(runes) > maxW {
			return string(runes[:maxW])
		}
		return s
	}
	target := maxW - 1
	var sb strings.Builder
	w := 0
	for _, r := range s {
		rw := lipgloss.Width(string(r))
		if w+rw > target {
			break
		}
		sb.WriteRune(r)
		w += rw
	}
	return sb.String() + "…"
}

func padRightDisplay(s string, targetW int) string {
	w := lipgloss.Width(s)
	if w >= targetW {
		return s
	}
	return s + strings.Repeat(" ", targetW-w)
}
