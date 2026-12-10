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
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/dotenv"
	"github.com/yankeguo/weft/internal/modelsdev"
)

// ErrSetupCancelled is returned when the user cancels the setup wizard with Ctrl+C / Esc.
var ErrSetupCancelled = errors.New("setup cancelled")

var (
	styleTitle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("86"))

	styleSubtitle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("244"))

	styleStepActive = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("15")).
			Background(lipgloss.Color("62")).
			Padding(0, 1)

	styleStepDone = lipgloss.NewStyle().
			Foreground(lipgloss.Color("42"))

	styleStepDim = lipgloss.NewStyle().
			Foreground(lipgloss.Color("240"))

	styleSelected = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("86"))

	styleBadgeDefault = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("42"))

	styleBadgeAction = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("213"))

	styleBadgeVision = lipgloss.NewStyle().
				Foreground(lipgloss.Color("45"))

	styleBadgeReason = lipgloss.NewStyle().
				Foreground(lipgloss.Color("214"))

	styleBadgeWarn = lipgloss.NewStyle().
			Foreground(lipgloss.Color("203"))

	styleBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("240")).
			Padding(0, 1)

	styleActiveBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("62")).
			Padding(0, 1)

	styleHelp = lipgloss.NewStyle().
			Foreground(lipgloss.Color("242"))

	styleError = lipgloss.NewStyle().
			Foreground(lipgloss.Color("196")).
			Bold(true)

	styleOK = lipgloss.NewStyle().
		Foreground(lipgloss.Color("42"))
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

type spinnerTickMsg time.Time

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
	spinIdx        int
	loadErr        string
	errMsg         string
	cancelled      bool
	completed      bool
	pickedExisting *config.ModelConfig
	catalog        *modelsdev.Catalog

	// Step 0: Select existing model or launch new-model wizard
	selectCursor int // 0..len(existingModels)-1 = existing, len(existingModels) = new model wizard

	// Step 1: Provider selection
	provQuery    string
	provFiltered []modelsdev.Provider
	provCursor   int
	provOffset   int
	selectedProv modelsdev.Provider
	isCustom     bool

	// Step 2: Model selection
	modQuery    string
	modFiltered []modelsdev.Model
	modCursor   int
	modOffset   int
	selectedMod modelsdev.Model

	// Step 3: Model config form
	cfgFocus    int // 0:LocalName, 1:ModelID, 2:Protocol, 3:URL, 4:Default, 5:Vision, 6:Thinking, 7:Continue
	localName   string
	modelID     string
	protoIdx    int
	baseURL     string
	markDefault bool
	vision      bool
	effortIdx   int
	ctxWindow   int
	maxTokens   int
	toolsOK     bool

	// Step 4: Credentials & confirm
	credFocus   int // 0:EnvVar, 1:APIKeyValue, 2:Save
	envVar      string
	apiKeyValue string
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
	return &modelWizard{
		ctx:                ctx,
		client:             client,
		apiURL:             apiURL,
		rootDir:            rootDir,
		envCheck:           dotenv.Lookup(envMap),
		existingModels:     existing,
		hasExistingDefault: hasDef,
		step:               stepSelectModel,
		width:              96,
		height:             30,
		toolsOK:            true,
	}
}

func (m *modelWizard) Init() tea.Cmd {
	return nil
}

func (m *modelWizard) startCatalogFetchCmd() tea.Cmd {
	if m.catalog != nil {
		m.step = stepProvider
		m.refreshProviders()
		return nil
	}
	m.step = stepLoading
	m.loadErr = ""
	return tea.Batch(
		func() tea.Msg {
			cat, err := modelsdev.Fetch(m.ctx, m.client, m.apiURL)
			return catalogLoadedMsg{catalog: cat, err: err}
		},
		tea.Tick(120*time.Millisecond, func(t time.Time) tea.Msg {
			return spinnerTickMsg(t)
		}),
	)
}

func (m *modelWizard) listHeight() int {
	h := m.height - 14
	if h < 6 {
		h = 6
	}
	if h > 16 {
		h = 16
	}
	return h
}

func (m *modelWizard) refreshProviders() {
	var list []modelsdev.Provider
	if m.catalog != nil {
		list = m.catalog.FilterProviders(m.provQuery)
	}
	custom := modelsdev.Provider{
		ID:   customProviderID,
		Name: "Custom / Manual Endpoint (Ollama, vLLM, Proxy, etc.)",
		NPM:  "@ai-sdk/openai-compatible",
	}
	q := strings.ToLower(strings.TrimSpace(m.provQuery))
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
	m.modFiltered = m.catalog.FilterModels(m.selectedProv.ID, m.modQuery)
	if m.modCursor >= len(m.modFiltered) {
		m.modCursor = max(0, len(m.modFiltered)-1)
	}
	m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.listHeight())
}

func (m *modelWizard) populateDraftFromSelection() {
	m.markDefault = !m.hasExistingDefault
	if m.isCustom {
		m.localName = "custom-model"
		m.modelID = ""
		m.protoIdx = 0 // openai
		m.baseURL = "http://localhost:11434/v1"
		m.vision = false
		m.effortIdx = 0 // none
		m.ctxWindow = 128000
		m.maxTokens = 8192
		m.toolsOK = true
		m.envVar = ""
		m.apiKeyValue = ""
		return
	}

	proto := m.selectedProv.WeftProtocol()
	m.protoIdx = indexOfString(wizardProtocols, proto, 0)
	m.baseURL = m.selectedProv.EffectiveBaseURL()
	m.localName = m.selectedMod.SuggestedLocalName()
	m.modelID = m.selectedMod.ID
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
	m.envVar = m.selectedProv.PreferredEnvVar()
	m.apiKeyValue = ""
}

func (m *modelWizard) draft() ModelDraft {
	eff := wizardEfforts[m.effortIdx]
	if eff == config.EffortNone {
		eff = ""
	}
	return ModelDraft{
		LocalName:      strings.TrimSpace(m.localName),
		Provider:       wizardProtocols[m.protoIdx],
		URL:            strings.TrimSpace(m.baseURL),
		ModelID:        strings.TrimSpace(m.modelID),
		EnvVar:         strings.TrimSpace(m.envVar),
		APIKeyValue:    strings.TrimSpace(m.apiKeyValue),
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
		return m, nil

	case spinnerTickMsg:
		if m.step == stepLoading {
			m.spinIdx = (m.spinIdx + 1) % 4
			return m, tea.Tick(120*time.Millisecond, func(t time.Time) tea.Msg {
				return spinnerTickMsg(t)
			})
		}
		return m, nil

	case catalogLoadedMsg:
		if msg.err != nil {
			m.loadErr = fmt.Sprintf("Unable to fetch models.dev (%v). Falling back to Custom / Manual setup.", msg.err)
			m.catalog = &modelsdev.Catalog{}
		} else {
			m.catalog = msg.catalog
		}
		m.step = stepProvider
		m.refreshProviders()
		return m, nil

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
	return m, nil
}

func (m *modelWizard) updateSelectModel(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	totalItems := len(m.existingModels) + 1 // last item is "+ Configure a new model"
	switch msg.Type {
	case tea.KeyEsc:
		m.cancelled = true
		return m, tea.Quit
	case tea.KeyUp:
		if m.selectCursor > 0 {
			m.selectCursor--
		}
	case tea.KeyDown:
		if m.selectCursor+1 < totalItems {
			m.selectCursor++
		}
	case tea.KeyEnter:
		if m.selectCursor < len(m.existingModels) {
			m.pickedExisting = m.existingModels[m.selectCursor]
			m.completed = true
			return m, tea.Quit
		}
		// User selected "+ Configure a new model (models.dev wizard)"
		return m, m.startCatalogFetchCmd()
	}
	return m, nil
}

func (m *modelWizard) updateProvider(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc:
		if m.provQuery != "" {
			m.provQuery = ""
			m.refreshProviders()
			return m, nil
		}
		m.step = stepSelectModel
		return m, nil
	case tea.KeyUp:
		if m.provCursor > 0 {
			m.provCursor--
			m.provOffset = adjustScroll(m.provCursor, m.provOffset, m.listHeight())
		}
	case tea.KeyDown:
		if m.provCursor+1 < len(m.provFiltered) {
			m.provCursor++
			m.provOffset = adjustScroll(m.provCursor, m.provOffset, m.listHeight())
		}
	case tea.KeyPgUp:
		m.provCursor = max(0, m.provCursor-m.listHeight())
		m.provOffset = adjustScroll(m.provCursor, m.provOffset, m.listHeight())
	case tea.KeyPgDown:
		m.provCursor = min(max(0, len(m.provFiltered)-1), m.provCursor+m.listHeight())
		m.provOffset = adjustScroll(m.provCursor, m.provOffset, m.listHeight())
	case tea.KeyBackspace:
		m.provQuery = dropLastRune(m.provQuery)
		m.provCursor = 0
		m.refreshProviders()
	case tea.KeyEnter:
		if len(m.provFiltered) == 0 {
			return m, nil
		}
		picked := m.provFiltered[m.provCursor]
		m.selectedProv = picked
		if picked.ID == customProviderID {
			m.isCustom = true
			m.populateDraftFromSelection()
			m.cfgFocus = 0
			m.step = stepConfig
		} else {
			m.isCustom = false
			m.modQuery = ""
			m.modCursor = 0
			m.modOffset = 0
			m.refreshModels()
			m.step = stepModel
		}
	case tea.KeyRunes, tea.KeySpace:
		m.provQuery += keyText(msg)
		m.provCursor = 0
		m.refreshProviders()
	}
	return m, nil
}

func (m *modelWizard) updateModel(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc:
		if m.modQuery != "" {
			m.modQuery = ""
			m.refreshModels()
			return m, nil
		}
		m.step = stepProvider
		return m, nil
	case tea.KeyUp:
		if m.modCursor > 0 {
			m.modCursor--
			m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.listHeight())
		}
	case tea.KeyDown:
		if m.modCursor+1 < len(m.modFiltered) {
			m.modCursor++
			m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.listHeight())
		}
	case tea.KeyPgUp:
		m.modCursor = max(0, m.modCursor-m.listHeight())
		m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.listHeight())
	case tea.KeyPgDown:
		m.modCursor = min(max(0, len(m.modFiltered)-1), m.modCursor+m.listHeight())
		m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.listHeight())
	case tea.KeyBackspace:
		m.modQuery = dropLastRune(m.modQuery)
		m.modCursor = 0
		m.refreshModels()
	case tea.KeyEnter:
		if len(m.modFiltered) == 0 {
			return m, nil
		}
		m.selectedMod = m.modFiltered[m.modCursor]
		m.populateDraftFromSelection()
		m.cfgFocus = 0
		m.step = stepConfig
	case tea.KeyRunes, tea.KeySpace:
		m.modQuery += keyText(msg)
		m.modCursor = 0
		m.refreshModels()
	}
	return m, nil
}

func (m *modelWizard) updateConfig(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	const totalFields = 8 // 0..6 fields, 7 = Continue button
	switch msg.Type {
	case tea.KeyEsc:
		if m.isCustom {
			m.step = stepProvider
		} else {
			m.step = stepModel
		}
		return m, nil
	case tea.KeyUp, tea.KeyShiftTab:
		m.cfgFocus = (m.cfgFocus + totalFields - 1) % totalFields
		return m, nil
	case tea.KeyDown, tea.KeyTab:
		m.cfgFocus = (m.cfgFocus + 1) % totalFields
		return m, nil
	case tea.KeyLeft:
		switch m.cfgFocus {
		case 2:
			m.protoIdx = (m.protoIdx + len(wizardProtocols) - 1) % len(wizardProtocols)
			if m.isCustom || m.selectedProv.API == "" {
				m.baseURL = config.DefaultBaseURL(wizardProtocols[m.protoIdx])
			}
		case 4:
			m.markDefault = !m.markDefault
		case 5:
			m.vision = !m.vision
		case 6:
			m.effortIdx = (m.effortIdx + len(wizardEfforts) - 1) % len(wizardEfforts)
		}
		return m, nil
	case tea.KeyRight:
		switch m.cfgFocus {
		case 2:
			m.protoIdx = (m.protoIdx + 1) % len(wizardProtocols)
			if m.isCustom || m.selectedProv.API == "" {
				m.baseURL = config.DefaultBaseURL(wizardProtocols[m.protoIdx])
			}
		case 4:
			m.markDefault = !m.markDefault
		case 5:
			m.vision = !m.vision
		case 6:
			m.effortIdx = (m.effortIdx + 1) % len(wizardEfforts)
		}
		return m, nil
	case tea.KeyEnter:
		if m.cfgFocus < totalFields-1 {
			m.cfgFocus++
			return m, nil
		}
		if strings.TrimSpace(m.localName) == "" {
			m.errMsg = "Model file name is required."
			m.cfgFocus = 0
			return m, nil
		}
		if strings.TrimSpace(m.modelID) == "" {
			m.errMsg = "Upstream model ID is required."
			m.cfgFocus = 1
			return m, nil
		}
		m.credFocus = 1
		if m.envVar == "" {
			m.credFocus = 0
		}
		m.step = stepCredentials
		return m, nil
	case tea.KeyBackspace:
		switch m.cfgFocus {
		case 0:
			m.localName = dropLastRune(m.localName)
		case 1:
			m.modelID = dropLastRune(m.modelID)
		case 3:
			m.baseURL = dropLastRune(m.baseURL)
		}
		return m, nil
	case tea.KeySpace:
		switch m.cfgFocus {
		case 2:
			m.protoIdx = (m.protoIdx + 1) % len(wizardProtocols)
		case 4:
			m.markDefault = !m.markDefault
		case 5:
			m.vision = !m.vision
		case 6:
			m.effortIdx = (m.effortIdx + 1) % len(wizardEfforts)
		}
		return m, nil
	case tea.KeyRunes:
		txt := keyText(msg)
		switch m.cfgFocus {
		case 0:
			m.localName += txt
		case 1:
			m.modelID += txt
		case 3:
			m.baseURL += txt
		}
	}
	return m, nil
}

func (m *modelWizard) updateCredentials(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	const totalFields = 3 // 0:EnvVar, 1:APIKeyValue, 2:Save
	switch msg.Type {
	case tea.KeyEsc:
		m.step = stepConfig
		return m, nil
	case tea.KeyUp, tea.KeyShiftTab:
		m.credFocus = (m.credFocus + totalFields - 1) % totalFields
		return m, nil
	case tea.KeyDown, tea.KeyTab:
		m.credFocus = (m.credFocus + 1) % totalFields
		return m, nil
	case tea.KeyBackspace:
		switch m.credFocus {
		case 0:
			m.envVar = dropLastRune(m.envVar)
		case 1:
			m.apiKeyValue = dropLastRune(m.apiKeyValue)
		}
		return m, nil
	case tea.KeyEnter:
		if m.credFocus < totalFields-1 {
			m.credFocus++
			return m, nil
		}
		if strings.TrimSpace(m.apiKeyValue) != "" && strings.TrimSpace(m.envVar) == "" {
			m.errMsg = "Provide an environment variable name to store the API key in .env."
			m.credFocus = 0
			return m, nil
		}
		m.completed = true
		return m, tea.Quit
	case tea.KeyRunes, tea.KeySpace:
		txt := strings.TrimSpace(keyText(msg))
		switch m.credFocus {
		case 0:
			m.envVar += txt
		case 1:
			m.apiKeyValue += txt
		}
	}
	return m, nil
}

func (m *modelWizard) View() string {
	var sb strings.Builder

	if m.step == stepSelectModel {
		sb.WriteString(styleTitle.Render("weft setup — Choose or Configure a Model"))
		sb.WriteString("\n\n")
		sb.WriteString(m.viewSelectModel())
		return sb.String()
	}

	sb.WriteString(styleTitle.Render("weft setup — Configure New Model"))
	sb.WriteString("  ")
	sb.WriteString(styleSubtitle.Render("(source: models.dev)"))
	sb.WriteString("\n")
	sb.WriteString(m.renderStepsHeader())
	sb.WriteString("\n\n")

	if m.loadErr != "" {
		sb.WriteString(styleBadgeWarn.Render("⚠ " + m.loadErr))
		sb.WriteString("\n\n")
	}

	switch m.step {
	case stepLoading:
		frames := []string{"⠋", "⠙", "⠹", "⠸"}
		fmt.Fprintf(&sb, "%s Fetching model catalog from %s...\n", styleSelected.Render(frames[m.spinIdx]), m.apiURLOrDefault())
		sb.WriteString("\n" + styleHelp.Render("Ctrl+C to cancel"))
	case stepProvider:
		sb.WriteString(m.viewProvider())
	case stepModel:
		sb.WriteString(m.viewModel())
	case stepConfig:
		sb.WriteString(m.viewConfig())
	case stepCredentials:
		sb.WriteString(m.viewCredentials())
	}

	if m.errMsg != "" {
		sb.WriteString("\n" + styleError.Render("Error: "+m.errMsg) + "\n")
	}
	return sb.String()
}

func (m *modelWizard) viewSelectModel() string {
	var sb strings.Builder
	if len(m.existingModels) == 0 {
		sb.WriteString(styleSubtitle.Render("No models configured in ./models/ yet. Start the guided wizard to add your first default model:"))
		sb.WriteString("\n\n")
	} else {
		sb.WriteString(styleSubtitle.Render("Choose an existing model for this setup session, or configure a new one via models.dev:"))
		sb.WriteString("\n\n")
		for i, mod := range m.existingModels {
			cursor := "  "
			name := mod.Name
			if i == m.selectCursor {
				cursor = styleSelected.Render("▸ ")
				name = styleSelected.Render(mod.Name)
			}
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
			meta := styleSubtitle.Render(fmt.Sprintf("%s / %s", mod.Provider, mod.EffectiveModelID()))
			fmt.Fprintf(&sb, "%s%-24s %-34s %s\n", cursor, name, meta, strings.Join(badges, " "))
		}
		sb.WriteString("\n")
	}

	newIdx := len(m.existingModels)
	cursor := "  "
	label := "+ Configure a new model (models.dev wizard)"
	if m.selectCursor == newIdx {
		cursor = styleSelected.Render("▸ ")
		label = styleBadgeAction.Render(label)
	} else {
		label = styleSubtitle.Render(label)
	}
	fmt.Fprintf(&sb, "%s%s\n", cursor, label)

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
		{stepCredentials, "4. API Key & Save"},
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
	fmt.Fprintf(&sb, "Search provider: %s▌  %s\n\n",
		styleSelected.Render(m.provQuery),
		styleSubtitle.Render(fmt.Sprintf("(%d matching)", len(m.provFiltered))),
	)

	h := m.listHeight()
	end := min(len(m.provFiltered), m.provOffset+h)
	for i := m.provOffset; i < end; i++ {
		p := m.provFiltered[i]
		cursor := "  "
		name := p.Name
		if i == m.provCursor {
			cursor = styleSelected.Render("▸ ")
			name = styleSelected.Render(p.Name)
		}
		if p.ID == customProviderID {
			fmt.Fprintf(&sb, "%s%s\n", cursor, name)
		} else {
			meta := styleSubtitle.Render(fmt.Sprintf("[%s] %d models · %s", p.ID, len(p.Models), p.WeftProtocol()))
			fmt.Fprintf(&sb, "%s%-28s %s\n", cursor, name, meta)
		}
	}
	if len(m.provFiltered) == 0 {
		sb.WriteString(styleSubtitle.Render("  (no providers match your filter)\n"))
	}

	sb.WriteString("\n" + styleHelp.Render("Type to filter · ↑/↓ navigate · Enter select · Esc back"))
	return sb.String()
}

func (m *modelWizard) viewModel() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Provider: %s  |  Search model: %s▌  %s\n\n",
		styleSelected.Render(m.selectedProv.Name),
		styleSelected.Render(m.modQuery),
		styleSubtitle.Render(fmt.Sprintf("(%d models)", len(m.modFiltered))),
	)

	h := m.listHeight()
	end := min(len(m.modFiltered), m.modOffset+h)
	for i := m.modOffset; i < end; i++ {
		mod := m.modFiltered[i]
		cursor := "  "
		idStr := mod.ID
		if i == m.modCursor {
			cursor = styleSelected.Render("▸ ")
			idStr = styleSelected.Render(mod.ID)
		}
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
		lim := ""
		if mod.Limit.Context > 0 {
			lim = styleSubtitle.Render(fmt.Sprintf("ctx:%dk", mod.Limit.Context/1000))
		}
		fmt.Fprintf(&sb, "%s%-38s %s %s\n", cursor, idStr, lim, strings.Join(badges, " "))
	}

	if len(m.modFiltered) > 0 && m.modCursor < len(m.modFiltered) {
		cur := m.modFiltered[m.modCursor]
		var info strings.Builder
		fmt.Fprintf(&info, "%s (%s)", cur.Name, cur.ID)
		if cur.Limit.Context > 0 || cur.Limit.Output > 0 {
			fmt.Fprintf(&info, "\nContext: %d  |  Max Output: %d  |  Tools: %v  |  Vision: %v",
				cur.Limit.Context, cur.Limit.Output, cur.ToolCall, cur.SupportsVision())
		}
		if opts := cur.EffortOptions(); len(opts) > 0 {
			fmt.Fprintf(&info, "\nThinking efforts: %s", strings.Join(opts, ", "))
		}
		if cur.Description != "" {
			fmt.Fprintf(&info, "\n%s", truncateRunes(cur.Description, 140))
		}
		sb.WriteString("\n" + styleBox.Render(info.String()) + "\n")
	}

	sb.WriteString("\n" + styleHelp.Render("Type to filter · ↑/↓ navigate · Enter select · Esc back"))
	return sb.String()
}

func (m *modelWizard) viewConfig() string {
	var sb strings.Builder
	defaultHint := "mark default: true in front matter"
	if m.hasExistingDefault {
		defaultHint = "another default model already exists (←/→ toggle)"
	}
	rows := []struct {
		idx   int
		label string
		val   string
		hint  string
	}{
		{0, "Model file name", m.localName, "saved as ./models/" + m.localName + ".md"},
		{1, "Upstream model ID", m.modelID, "API model identifier"},
		{2, "Protocol", "◀ " + wizardProtocols[m.protoIdx] + " ▶", "←/→ switch protocol"},
		{3, "Base URL", m.baseURL, "API endpoint base URL"},
		{4, "Set as default", fmt.Sprintf("◀ %v ▶", m.markDefault), defaultHint},
		{5, "Vision (images)", fmt.Sprintf("◀ %v ▶", m.vision), "←/→ or Space to toggle"},
		{6, "Thinking effort", "◀ " + wizardEfforts[m.effortIdx] + " ▶", "←/→ switch effort"},
	}

	for _, r := range rows {
		cursor := "  "
		val := r.val
		if m.cfgFocus == r.idx {
			cursor = styleSelected.Render("▸ ")
			if r.idx == 0 || r.idx == 1 || r.idx == 3 {
				val = styleSelected.Render(val + "▌")
			} else {
				val = styleSelected.Render(val)
			}
		}
		fmt.Fprintf(&sb, "%s%-18s : %-36s %s\n", cursor, r.label, val, styleSubtitle.Render(r.hint))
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

	envVal := m.envVar
	envCursor := "  "
	if m.credFocus == 0 {
		envCursor = styleSelected.Render("▸ ")
		envVal = styleSelected.Render(envVal + "▌")
	}
	envStatus := styleSubtitle.Render("(leave empty for unauthenticated local model)")
	if strings.TrimSpace(m.envVar) != "" {
		if existing, ok := m.envCheck(strings.TrimSpace(m.envVar)); ok && existing != "" {
			envStatus = styleOK.Render("✓ already configured in environment / .env")
		} else {
			envStatus = styleBadgeWarn.Render("○ not yet set — paste key below to save to ./.env")
		}
	}
	fmt.Fprintf(&sb, "%s%-18s : %-28s %s\n", envCursor, "Env variable name", envVal, envStatus)

	masked := strings.Repeat("•", len([]rune(m.apiKeyValue)))
	keyCursor := "  "
	if m.credFocus == 1 {
		keyCursor = styleSelected.Render("▸ ")
		masked = styleSelected.Render(masked + "▌")
	}
	fmt.Fprintf(&sb, "%s%-18s : %-28s %s\n", keyCursor, "API key (to .env)", masked,
		styleSubtitle.Render("(optional; press Enter to skip)"))

	sb.WriteString("\n")
	preview, _ := RenderModelMarkdown(m.draft())
	sb.WriteString(styleSubtitle.Render(fmt.Sprintf("Preview — ./models/%s.md:", strings.TrimSpace(m.localName))) + "\n")
	sb.WriteString(styleActiveBox.Render(strings.TrimRight(preview, "\n")) + "\n\n")

	btn := "  [ Save model & enter Setup REPL ]"
	if m.credFocus == 2 {
		btn = styleStepActive.Render("▸ Save model & enter Setup REPL")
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
	prog := tea.NewProgram(wiz, tea.WithAltScreen())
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

	line, err := readLineUnbuffered(in)
	if err != nil && line == "" {
		return nil, ErrSetupCancelled
	}
	choice := strings.TrimSpace(line)
	if choice == "" {
		// Default to first item (the pinned default model if any).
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

func readLineUnbuffered(r io.Reader) (string, error) {
	var buf []byte
	var b [1]byte
	for {
		n, err := r.Read(b[:])
		if n > 0 {
			if b[0] == '\n' {
				return strings.TrimRight(string(buf), "\r"), nil
			}
			buf = append(buf, b[0])
		}
		if err != nil {
			if len(buf) > 0 {
				return strings.TrimRight(string(buf), "\r"), nil
			}
			return "", err
		}
	}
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

func dropLastRune(s string) string {
	r := []rune(s)
	if len(r) == 0 {
		return ""
	}
	return string(r[:len(r)-1])
}

func keyText(msg tea.KeyMsg) string {
	if msg.Type == tea.KeySpace {
		return " "
	}
	return string(msg.Runes)
}

func indexOfString(list []string, target string, fallback int) int {
	for i, item := range list {
		if item == target {
			return i
		}
	}
	return fallback
}

func truncateRunes(s string, maxChars int) string {
	r := []rune(s)
	if len(r) <= maxChars {
		return s
	}
	return string(r[:maxChars]) + "..."
}
