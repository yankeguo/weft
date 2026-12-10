package setup

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/dotenv"
	"github.com/yankeguo/weft/internal/modelsdev"
	"github.com/yankeguo/weft/internal/tui"
	"github.com/yankeguo/weft/internal/ui"
)

// ErrSetupCancelled is returned when the user cancels the setup wizard with Ctrl+C / Esc.
var ErrSetupCancelled = errors.New("setup cancelled")

type wizardStyles struct {
	title        lipgloss.Style
	subtitle     lipgloss.Style
	stepActive   lipgloss.Style
	stepDone     lipgloss.Style
	stepDim      lipgloss.Style
	selected     lipgloss.Style
	badgeDefault lipgloss.Style
	badgeAction  lipgloss.Style
	badgeVision  lipgloss.Style
	badgeReason  lipgloss.Style
	badgeWarn    lipgloss.Style
	frame        lipgloss.Style
	box          lipgloss.Style
	activeBox    lipgloss.Style
	help         lipgloss.Style
	err          lipgloss.Style
	ok           lipgloss.Style
	fieldLabel   lipgloss.Style
}

func newWizardStyles(isDark bool) wizardStyles {
	ld := lipgloss.LightDark(isDark)
	pick := func(light, dark string) color.Color {
		return ld(lipgloss.Color(light), lipgloss.Color(dark))
	}

	accent := pick("#EA580C", "#F97316")
	accent2 := pick("#D97706", "#FB923C")
	amber := pick("#B45309", "#FBBF24")
	green := pick("#15803D", "#4ADE80")
	red := pick("#DC2626", "#F87171")
	cyan := pick("#0369A1", "#38BDF8")
	muted := pick("#6B7280", "#9CA3AF")
	border := pick("#D1D5DB", "#374151")
	badgeBg := pick("#E5E7EB", "#1F2937")
	fg := pick("#111827", "#F3F4F6")
	onAccent := pick("#FFFFFF", "#0B1020")

	return wizardStyles{
		title:        lipgloss.NewStyle().Bold(true).Foreground(accent),
		subtitle:     lipgloss.NewStyle().Foreground(muted),
		stepActive:   lipgloss.NewStyle().Bold(true).Foreground(onAccent).Background(accent).Padding(0, 1),
		stepDone:     lipgloss.NewStyle().Foreground(green),
		stepDim:      lipgloss.NewStyle().Foreground(muted),
		selected:     lipgloss.NewStyle().Bold(true).Foreground(accent),
		badgeDefault: lipgloss.NewStyle().Bold(true).Foreground(green).Background(badgeBg).Padding(0, 1),
		badgeAction:  lipgloss.NewStyle().Bold(true).Foreground(accent2),
		badgeVision:  lipgloss.NewStyle().Foreground(cyan).Background(badgeBg).Padding(0, 1),
		badgeReason:  lipgloss.NewStyle().Foreground(amber).Background(badgeBg).Padding(0, 1),
		badgeWarn:    lipgloss.NewStyle().Foreground(red),
		frame:        lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(accent).Padding(1, 2),
		box:          lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(border).Padding(0, 1),
		activeBox:    lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(accent).Padding(0, 1),
		help:         lipgloss.NewStyle().Foreground(muted),
		err:          lipgloss.NewStyle().Foreground(red).Bold(true),
		ok:           lipgloss.NewStyle().Foreground(green),
		fieldLabel:   lipgloss.NewStyle().Foreground(fg),
	}
}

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

type envInfo struct {
	Key        string
	InOS       bool
	OSValue    string
	InDotEnv   bool
	DotEnvVal  string
	Effective  string
	HasValue   bool // strings.TrimSpace(Effective) != ""
	FromOS     bool // InOS is true (takes precedence over ./.env per dotenv.Lookup)
	FromDotEnv bool // !InOS && InDotEnv
}

type modelWizard struct {
	ctx                context.Context
	client             *http.Client
	apiURL             string
	rootDir            string
	dotenvMap          map[string]string
	dotenvErr          string
	osLookupEnv        func(string) (string, bool)
	existingModels     []*config.ModelConfig
	hasExistingDefault bool

	step            wizardStep
	width           int
	height          int
	styles          wizardStyles
	spin            spinner.Model
	loadErr         string
	loadingCanceled bool
	errMsg          string
	cancelled       bool
	completed       bool
	pickedExisting  *config.ModelConfig
	catalog         *modelsdev.Catalog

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
	credFocus       int // 0:EnvVar, 1:APIKeyValue (when shown), 2:Save
	envVarInput     textinput.Model
	apiKeyInput     textinput.Model
	credOverrideKey bool
}

func makeWizardInput(placeholder string, width int, password bool, styles textinput.Styles) textinput.Model {
	ti := textinput.New()
	ti.Placeholder = placeholder
	ti.Prompt = ""
	ti.SetWidth(width)
	ti.SetStyles(styles)
	if password {
		ti.EchoMode = textinput.EchoPassword
		ti.EchoCharacter = '•'
	}
	return ti
}

func (m *modelWizard) applyTheme(isDark bool) {
	m.styles = newWizardStyles(isDark)
	inputStyles := textinput.DefaultStyles(isDark)
	m.provSearch.SetStyles(inputStyles)
	m.modSearch.SetStyles(inputStyles)
	m.localNameInput.SetStyles(inputStyles)
	m.modelIDInput.SetStyles(inputStyles)
	m.baseURLInput.SetStyles(inputStyles)
	m.envVarInput.SetStyles(inputStyles)
	m.apiKeyInput.SetStyles(inputStyles)
}

func newModelWizard(ctx context.Context, rootDir string, existing []*config.ModelConfig, client *http.Client, apiURL string) *modelWizard {
	return newModelWizardWithTheme(ctx, rootDir, existing, client, apiURL, true)
}

func newModelWizardWithTheme(ctx context.Context, rootDir string, existing []*config.ModelConfig, client *http.Client, apiURL string, isDark bool) *modelWizard {
	envMap, envErr := dotenv.LoadFile(filepath.Join(rootDir, ".env"))
	dotenvErrMsg := ""
	if envErr != nil {
		dotenvErrMsg = envErr.Error()
		envMap = map[string]string{}
	}
	hasDef := false
	for _, m := range existing {
		if m.Default {
			hasDef = true
			break
		}
	}
	sp := spinner.New()
	sp.Spinner = spinner.Dot
	inputStyles := textinput.DefaultStyles(isDark)

	return &modelWizard{
		ctx:                ctx,
		client:             client,
		apiURL:             apiURL,
		rootDir:            rootDir,
		dotenvMap:          envMap,
		dotenvErr:          dotenvErrMsg,
		osLookupEnv:        os.LookupEnv,
		existingModels:     existing,
		hasExistingDefault: hasDef,
		step:               stepSelectModel,
		width:              100,
		height:             32,
		styles:             newWizardStyles(isDark),
		spin:               sp,
		toolsOK:            true,
		provSearch:         makeWizardInput("Type to filter providers (e.g. anthropic, openai, deepseek)...", 54, false, inputStyles),
		modSearch:          makeWizardInput("Type to filter models (e.g. sonnet, gpt-5, r1)...", 48, false, inputStyles),
		localNameInput:     makeWizardInput("e.g. claude-sonnet-4-6", 36, false, inputStyles),
		modelIDInput:       makeWizardInput("upstream model ID", 36, false, inputStyles),
		baseURLInput:       makeWizardInput("https://api.example.com/v1", 46, false, inputStyles),
		envVarInput:        makeWizardInput("e.g. OPENAI_API_KEY", 30, false, inputStyles),
		apiKeyInput:        makeWizardInput("paste API key (optional; saved to ./.env)", 44, true, inputStyles),
	}
}

func (m *modelWizard) lookupOS(key string) (string, bool) {
	if m.osLookupEnv != nil {
		return m.osLookupEnv(key)
	}
	return os.LookupEnv(key)
}

func (m *modelWizard) inspectEnv(key string) envInfo {
	key = strings.TrimSpace(key)
	if key == "" {
		return envInfo{}
	}
	osVal, inOS := m.lookupOS(key)
	dotVal, inDot := m.dotenvMap[key]
	info := envInfo{
		Key:       key,
		InOS:      inOS,
		OSValue:   osVal,
		InDotEnv:  inDot,
		DotEnvVal: dotVal,
	}
	if inOS {
		info.FromOS = true
		info.Effective = osVal
	} else if inDot {
		info.FromDotEnv = true
		info.Effective = dotVal
	}
	info.HasValue = strings.TrimSpace(info.Effective) != ""
	return info
}

func (m *modelWizard) resolveProviderEnvVar(p modelsdev.Provider) (string, bool) {
	envs := p.EnvVars()
	// Prefer a variable explicitly defined in ./.env (and non-empty at runtime) when a
	// provider declares multiple env var names (e.g. GOOGLE_API_KEY / GEMINI_API_KEY).
	for _, k := range envs {
		if info := m.inspectEnv(k); info.InDotEnv && info.HasValue {
			return k, true
		}
	}
	for _, k := range envs {
		if info := m.inspectEnv(k); info.HasValue {
			return k, true
		}
	}
	return p.PreferredEnvVar(), false
}

func (m *modelWizard) dotEnvVarNames(exclude string) []string {
	if len(m.dotenvMap) == 0 {
		return nil
	}
	var names []string
	for k, v := range m.dotenvMap {
		if k == exclude || strings.TrimSpace(v) == "" {
			continue
		}
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

func maskSecretValue(v string) string {
	k := strings.TrimSpace(v)
	if k == "" {
		return ""
	}
	runes := []rune(k)
	switch {
	case len(runes) <= 8:
		return "****"
	case len(runes) < 16:
		return string(runes[:2]) + "…" + string(runes[len(runes)-2:])
	default:
		return string(runes[:4]) + "…" + string(runes[len(runes)-4:])
	}
}

func (m *modelWizard) showAPIKeyInput() bool {
	if m.credOverrideKey || strings.TrimSpace(m.apiKeyInput.Value()) != "" {
		return true
	}
	ev := strings.TrimSpace(m.envVarInput.Value())
	if ev == "" {
		return false
	}
	st := m.inspectEnv(ev)
	if st.HasValue {
		return false
	}
	if st.InOS && !st.HasValue {
		// OS env sets this variable to empty string and shadows ./.env at runtime.
		return false
	}
	return true
}

func (m *modelWizard) canReplaceDotEnvKey() bool {
	if m.showAPIKeyInput() {
		return false
	}
	ev := strings.TrimSpace(m.envVarInput.Value())
	if ev == "" {
		return false
	}
	st := m.inspectEnv(ev)
	return st.HasValue && st.FromDotEnv
}

func (m *modelWizard) initialCredFocus() int {
	ev := strings.TrimSpace(m.envVarInput.Value())
	if ev == "" {
		return 0
	}
	st := m.inspectEnv(ev)
	if st.HasValue || strings.TrimSpace(m.apiKeyInput.Value()) != "" {
		return 2
	}
	if st.InOS && !st.HasValue {
		return 0
	}
	return 1
}

func (m *modelWizard) credFocusOrder() []int {
	if m.showAPIKeyInput() {
		return []int{0, 1, 2}
	}
	return []int{0, 2}
}

func (m *modelWizard) stepCredFocus(delta int) {
	order := m.credFocusOrder()
	idx := slices.Index(order, m.credFocus)
	if idx < 0 {
		m.credFocus = order[len(order)-1]
		return
	}
	m.credFocus = order[(idx+delta+len(order))%len(order)]
}

func (m *modelWizard) syncAPIKeyPlaceholder() {
	if m.credOverrideKey {
		m.apiKeyInput.Placeholder = "paste new API key to overwrite ./.env"
	} else {
		m.apiKeyInput.Placeholder = "paste API key (optional; saved to ./.env)"
	}
}

func (m *modelWizard) Init() tea.Cmd {
	return tea.Batch(m.spin.Tick, tea.RequestBackgroundColor)
}

func (m *modelWizard) startCatalogFetchCmd() tea.Cmd {
	if m.catalog != nil {
		m.step = stepProvider
		m.provSearch.Focus()
		m.refreshProviders()
		return textinput.Blink
	}
	m.step = stepLoading
	m.loadingCanceled = false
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

func (m *modelWizard) modelListHeight() int {
	// Leave vertical space for the selected model details card so 24-row terminals do not clip.
	h := m.height - 23
	if h < 3 {
		h = 3
	}
	if h > 10 {
		h = 10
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
	m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.modelListHeight())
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
		m.credOverrideKey = false
		m.syncAPIKeyPlaceholder()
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
	envVar, _ := m.resolveProviderEnvVar(m.selectedProv)
	m.envVarInput.SetValue(envVar)
	m.apiKeyInput.SetValue("")
	m.credOverrideKey = false
	m.syncAPIKeyPlaceholder()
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
	case tea.BackgroundColorMsg:
		m.applyTheme(msg.IsDark())
		return m, nil

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.syncInputWidths()
		m.selectOffset = adjustScroll(m.selectCursor, m.selectOffset, m.listHeight())
		m.provOffset = adjustScroll(m.provCursor, m.provOffset, m.listHeight())
		m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.modelListHeight())
		return m, nil

	case tea.MouseWheelMsg:
		return m.handleMouseWheel(msg)

	case tea.PasteMsg:
		m.errMsg = ""
		switch m.step {
		case stepProvider:
			prev := m.provSearch.Value()
			var cmd tea.Cmd
			m.provSearch, cmd = m.provSearch.Update(msg)
			if m.provSearch.Value() != prev {
				m.provCursor = 0
				m.refreshProviders()
			}
			return m, cmd
		case stepModel:
			prev := m.modSearch.Value()
			var cmd tea.Cmd
			m.modSearch, cmd = m.modSearch.Update(msg)
			if m.modSearch.Value() != prev {
				m.modCursor = 0
				m.refreshModels()
			}
			return m, cmd
		default:
			return m.forwardToActiveInput(msg)
		}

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
			if msg.catalog != nil && msg.catalog.FromFallback {
				m.loadErr = "Unable to reach models.dev — using built-in snapshot."
			}
		}
		if m.loadingCanceled {
			return m, nil
		}
		m.step = stepProvider
		m.provSearch.Focus()
		m.refreshProviders()
		return m, textinput.Blink

	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			m.cancelled = true
			return m, tea.Quit
		}
		m.errMsg = ""
		switch m.step {
		case stepSelectModel:
			return m.updateSelectModel(msg)
		case stepLoading:
			if msg.Code == tea.KeyEsc {
				m.loadingCanceled = true
				m.step = stepSelectModel
				return m, nil
			}
			return m, nil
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
			prev := m.envVarInput.Value()
			m.envVarInput, cmd = m.envVarInput.Update(msg)
			if m.envVarInput.Value() != prev {
				if strings.TrimSpace(m.apiKeyInput.Value()) == "" {
					m.credOverrideKey = false
				}
				m.syncAPIKeyPlaceholder()
			}
		case 1:
			m.apiKeyInput, cmd = m.apiKeyInput.Update(msg)
		}
	}
	return m, cmd
}

func (m *modelWizard) syncInputWidths() {
	innerW := max(40, m.frameWidth()-6)
	m.provSearch.SetWidth(max(18, innerW-20))
	provLabelW := lipgloss.Width(m.selectedProv.Name)
	if provLabelW > innerW/3 {
		provLabelW = innerW / 3
	}
	m.modSearch.SetWidth(max(14, innerW-provLabelW-24))
	fieldW := max(20, innerW-24)
	m.localNameInput.SetWidth(min(44, fieldW))
	m.modelIDInput.SetWidth(min(44, fieldW))
	m.baseURLInput.SetWidth(min(56, fieldW))
	m.envVarInput.SetWidth(min(36, fieldW))
	m.apiKeyInput.SetWidth(min(52, fieldW))
}

func (m *modelWizard) handleMouseWheel(msg tea.MouseWheelMsg) (tea.Model, tea.Cmd) {
	if msg.Button != tea.MouseWheelUp && msg.Button != tea.MouseWheelDown {
		return m, nil
	}
	delta := 1
	if msg.Button == tea.MouseWheelUp {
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
		m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.modelListHeight())
	}
	return m, nil
}

func (m *modelWizard) updateSelectModel(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	totalItems := len(m.existingModels) + 1
	switch msg.Code {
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

func (m *modelWizard) updateProvider(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.Code {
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
		m.syncInputWidths()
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

func (m *modelWizard) updateModel(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.Code {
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
			m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.modelListHeight())
		}
		return m, nil
	case tea.KeyDown:
		if m.modCursor+1 < len(m.modFiltered) {
			m.modCursor++
			m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.modelListHeight())
		}
		return m, nil
	case tea.KeyPgUp:
		m.modCursor = max(0, m.modCursor-m.modelListHeight())
		m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.modelListHeight())
		return m, nil
	case tea.KeyPgDown:
		m.modCursor = min(max(0, len(m.modFiltered)-1), m.modCursor+m.modelListHeight())
		m.modOffset = adjustScroll(m.modCursor, m.modOffset, m.modelListHeight())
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

func (m *modelWizard) updateConfig(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	const totalFields = 8 // 0..6 fields, 7 = Continue button
	switch msg.String() {
	case "esc":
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
	case "up", "shift+tab":
		m.cfgFocus = (m.cfgFocus + totalFields - 1) % totalFields
		return m, m.focusConfigField()
	case "down", "tab":
		m.cfgFocus = (m.cfgFocus + 1) % totalFields
		return m, m.focusConfigField()
	case "left":
		if m.cycleConfigOption(-1) {
			return m, nil
		}
	case "right", "space":
		if m.cycleConfigOption(1) {
			return m, nil
		}
	case "enter":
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
		if rawURL := strings.TrimSpace(m.baseURLInput.Value()); rawURL != "" &&
			!strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") && !strings.Contains(rawURL, "${") {
			m.errMsg = "Base URL must start with http:// or https:// (or use ${VAR})."
			m.cfgFocus = 3
			return m, m.focusConfigField()
		}
		m.localNameInput.Blur()
		m.modelIDInput.Blur()
		m.baseURLInput.Blur()
		m.credFocus = m.initialCredFocus()
		m.syncAPIKeyPlaceholder()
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

func (m *modelWizard) updateCredentials(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		if m.credOverrideKey && m.credFocus == 1 {
			m.apiKeyInput.SetValue("")
			m.credOverrideKey = false
			m.syncAPIKeyPlaceholder()
			m.credFocus = 2
			return m, m.focusCredField()
		}
		m.envVarInput.Blur()
		m.apiKeyInput.Blur()
		m.step = stepConfig
		return m, m.focusConfigField()
	case "up", "shift+tab":
		m.stepCredFocus(-1)
		return m, m.focusCredField()
	case "down", "tab":
		m.stepCredFocus(1)
		return m, m.focusCredField()
	case "r":
		if m.credFocus != 0 && m.canReplaceDotEnvKey() {
			m.credOverrideKey = true
			m.syncAPIKeyPlaceholder()
			m.credFocus = 1
			return m, m.focusCredField()
		}
	case "enter":
		switch m.credFocus {
		case 0:
			if ev := strings.TrimSpace(m.envVarInput.Value()); ev != "" && !isValidEnvVarName(ev) {
				m.errMsg = "Environment variable name must match [A-Za-z_][A-Za-z0-9_]* (e.g. OPENAI_API_KEY)."
				return m, m.focusCredField()
			}
			if m.showAPIKeyInput() {
				m.credFocus = 1
			} else {
				m.credFocus = 2
			}
			return m, m.focusCredField()
		case 1:
			m.credFocus = 2
			return m, m.focusCredField()
		default:
			ev := strings.TrimSpace(m.envVarInput.Value())
			if ev != "" && !isValidEnvVarName(ev) {
				m.errMsg = "Environment variable name must match [A-Za-z_][A-Za-z0-9_]* (e.g. OPENAI_API_KEY)."
				m.credFocus = 0
				return m, m.focusCredField()
			}
			if strings.TrimSpace(m.apiKeyInput.Value()) != "" && ev == "" {
				m.errMsg = "Provide an environment variable name to store the API key in .env."
				m.credFocus = 0
				return m, m.focusCredField()
			}
			m.completed = true
			return m, tea.Quit
		}
	}

	return m.forwardToActiveInput(msg)
}

func (m *modelWizard) View() tea.View {
	var body strings.Builder

	if m.step == stepSelectModel {
		body.WriteString(m.styles.stepActive.Render("⚠ SETUP MODE"))
		body.WriteString("  " + m.styles.title.Render("weft setup"))
		body.WriteString("  " + m.styles.subtitle.Render("Choose a model or configure a new one"))
		body.WriteString("\n\n")
		body.WriteString(m.viewSelectModel())
		return m.makeView(m.placeFrame(body.String()))
	}

	body.WriteString(m.styles.stepActive.Render("⚠ SETUP MODE"))
	body.WriteString("  " + m.styles.title.Render("weft setup — Configure Model"))
	body.WriteString("  ")
	srcLabel := "(source: models.dev)"
	if m.catalog != nil && m.catalog.FromFallback {
		srcLabel = "(source: built-in models.dev snapshot)"
	}
	body.WriteString(m.styles.subtitle.Render(srcLabel))
	body.WriteString("\n")
	body.WriteString(m.renderStepsHeader())
	body.WriteString("\n\n")

	if m.loadErr != "" {
		body.WriteString(m.styles.badgeWarn.Render("⚠ " + m.loadErr))
		body.WriteString("\n\n")
	}

	switch m.step {
	case stepLoading:
		fmt.Fprintf(&body, "%s Fetching model catalog from %s...\n",
			m.styles.selected.Render(m.spin.View()), m.apiURLOrDefault())
		body.WriteString("\n" + m.styles.help.Render("Esc back · Ctrl+C cancel"))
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
		body.WriteString("\n" + m.styles.err.Render("✗ "+m.errMsg))
	}
	return m.makeView(m.placeFrame(body.String()))
}

func (m *modelWizard) makeView(content string) tea.View {
	v := tea.NewView(content)
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = "weft setup"
	return v
}

func (m *modelWizard) placeFrame(content string) string {
	card := m.styles.frame.Width(m.frameWidth()).Render(content)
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
		sb.WriteString(m.styles.subtitle.Render("No models configured in ./models/ yet. Start the guided wizard to add your first default model:"))
		sb.WriteString("\n\n")
	} else {
		sb.WriteString(m.styles.subtitle.Render("Default models appear first. Pick one for this setup session, or add a new model via models.dev:"))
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
				cursor = m.styles.selected.Render("▸ ")
				label = m.styles.badgeAction.Render(label)
			} else {
				label = m.styles.subtitle.Render(label)
			}
			sb.WriteString(cursor + label + "\n")
			continue
		}

		mod := m.existingModels[i]
		cursor := "  "
		namePlain := padRightDisplay(truncateDisplay(mod.Name, nameCol), nameCol)
		nameStyled := namePlain
		if i == m.selectCursor {
			cursor = m.styles.selected.Render("▸ ")
			nameStyled = m.styles.selected.Render(namePlain)
		}
		metaPlain := padRightDisplay(truncateDisplay(fmt.Sprintf("%s / %s", mod.Provider, mod.EffectiveModelID()), metaCol), metaCol)
		metaStyled := m.styles.subtitle.Render(metaPlain)

		var badges []string
		if mod.Default {
			badges = append(badges, m.styles.badgeDefault.Render("★ default"))
		}
		if mod.Vision {
			badges = append(badges, m.styles.badgeVision.Render("vision"))
		}
		if mod.Thinking.Enabled {
			badges = append(badges, m.styles.badgeReason.Render("thinking"))
		}
		if len(mod.MissingEnvVars) > 0 {
			badges = append(badges, m.styles.badgeWarn.Render("⚠ unset key"))
		}
		sb.WriteString(cursor + nameStyled + " " + metaStyled)
		if len(badges) > 0 {
			sb.WriteString(" " + strings.Join(badges, " "))
		}
		sb.WriteString("\n")
	}

	if totalItems > h {
		sb.WriteString(m.renderScrollStatus(m.selectCursor, m.selectOffset, end, totalItems) + "\n")
	}

	sb.WriteString("\n" + m.styles.help.Render("↑/↓ navigate · Enter select · Esc/Ctrl+C cancel"))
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
			parts = append(parts, m.styles.stepActive.Render(item.name))
		case m.step > item.step:
			parts = append(parts, m.styles.stepDone.Render("✓ "+item.name))
		default:
			parts = append(parts, m.styles.stepDim.Render(item.name))
		}
	}
	return strings.Join(parts, "  →  ")
}

func (m *modelWizard) viewProvider() string {
	var sb strings.Builder
	innerW := max(40, m.frameWidth()-6)
	searchBox := m.styles.activeBox.Width(innerW).Render(
		m.styles.subtitle.Render("Filter: ") + m.provSearch.View() +
			"  " + m.styles.subtitle.Render(fmt.Sprintf("(%d)", len(m.provFiltered))),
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
				cursor = m.styles.selected.Render("▸ ")
				name = m.styles.selected.Render(name)
			}
			sb.WriteString(cursor + name + "\n")
			continue
		}
		namePlain := padRightDisplay(truncateDisplay(p.Name, nameCol), nameCol)
		nameStyled := namePlain
		if i == m.provCursor {
			cursor = m.styles.selected.Render("▸ ")
			nameStyled = m.styles.selected.Render(namePlain)
		}
		meta := m.styles.subtitle.Render(truncateDisplay(fmt.Sprintf("[%s] %d models · %s", p.ID, len(p.Models), p.WeftProtocol()), metaMax))
		sb.WriteString(cursor + nameStyled + " " + meta + "\n")
	}
	if len(m.provFiltered) == 0 {
		sb.WriteString(m.styles.subtitle.Render("  (no providers match your filter)\n"))
	} else if len(m.provFiltered) > h {
		sb.WriteString(m.renderScrollStatus(m.provCursor, m.provOffset, end, len(m.provFiltered)) + "\n")
	}

	sb.WriteString("\n" + m.styles.help.Render("Type to filter · ↑/↓ navigate · PgUp/PgDn page · Enter select · Esc back"))
	return sb.String()
}

func (m *modelWizard) viewModel() string {
	var sb strings.Builder
	innerW := max(40, m.frameWidth()-6)
	provLabel := truncateDisplay(m.selectedProv.Name, max(12, innerW/3))
	searchBox := m.styles.activeBox.Width(innerW).Render(
		m.styles.selected.Render(provLabel) + m.styles.subtitle.Render("  /  Filter: ") + m.modSearch.View() +
			"  " + m.styles.subtitle.Render(fmt.Sprintf("(%d)", len(m.modFiltered))),
	)
	sb.WriteString(searchBox + "\n\n")

	h := m.modelListHeight()
	end := min(len(m.modFiltered), m.modOffset+h)
	idCol := min(36, max(20, innerW*4/9))
	limCol := 9

	for i := m.modOffset; i < end; i++ {
		mod := m.modFiltered[i]
		cursor := "  "
		idPlain := padRightDisplay(truncateDisplay(mod.ID, idCol), idCol)
		idStyled := idPlain
		if i == m.modCursor {
			cursor = m.styles.selected.Render("▸ ")
			idStyled = m.styles.selected.Render(idPlain)
		}
		limPlain := ""
		if mod.Limit.Context > 0 {
			limPlain = fmt.Sprintf("ctx:%dk", mod.Limit.Context/1000)
		}
		limStyled := m.styles.subtitle.Render(padRightDisplay(limPlain, limCol))

		var badges []string
		if mod.SupportsVision() {
			badges = append(badges, m.styles.badgeVision.Render("vision"))
		}
		if mod.Reasoning {
			badges = append(badges, m.styles.badgeReason.Render("thinking"))
		}
		if strings.EqualFold(mod.Status, "deprecated") {
			badges = append(badges, m.styles.badgeWarn.Render("deprecated"))
		}
		sb.WriteString(cursor + idStyled + " " + limStyled)
		if len(badges) > 0 {
			sb.WriteString(" " + strings.Join(badges, " "))
		}
		sb.WriteString("\n")
	}
	if len(m.modFiltered) == 0 {
		sb.WriteString(m.styles.subtitle.Render("  (no models match your filter)\n"))
	} else if len(m.modFiltered) > h {
		sb.WriteString(m.renderScrollStatus(m.modCursor, m.modOffset, end, len(m.modFiltered)) + "\n")
	}

	if len(m.modFiltered) > 0 && m.modCursor < len(m.modFiltered) {
		cur := m.modFiltered[m.modCursor]
		var info strings.Builder
		fmt.Fprintf(&info, "%s  %s", m.styles.selected.Render(cur.Name), m.styles.subtitle.Render("("+cur.ID+")"))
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
			info.WriteString("\n" + m.styles.subtitle.Render("Thinking efforts: "+strings.Join(opts, ", ")))
		}
		if cur.Description != "" {
			info.WriteString("\n" + m.styles.subtitle.Render(truncateDisplay(cur.Description, max(50, innerW-4))))
		}
		sb.WriteString("\n" + m.styles.box.Width(innerW).Render(info.String()) + "\n")
	}

	sb.WriteString("\n" + m.styles.help.Render("Type to filter · ↑/↓ navigate · PgUp/PgDn page · Enter select · Esc back"))
	return sb.String()
}

func (m *modelWizard) viewConfig() string {
	var sb strings.Builder
	defaultHint := "mark default: true in front matter"
	defaultWarn := false
	if m.hasExistingDefault {
		if m.markDefault {
			defaultHint = "⚠ another default model already exists (weft check will warn)"
			defaultWarn = true
		} else {
			defaultHint = "another default model already exists (←/→ toggle)"
		}
	}
	localName := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(m.localNameInput.Value()), ".md"))
	localHint := "saved as ./models/" + localName + ".md"
	localWarn := false
	if localName != "" && m.modelFileExists(localName) {
		localHint = "⚠ will overwrite existing ./models/" + localName + ".md"
		localWarn = true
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
		warn  bool
	}{
		{0, "Model file name", m.localNameInput.View(), localHint, localWarn},
		{1, "Upstream model ID", m.modelIDInput.View(), "API model identifier", false},
		{2, "Protocol", "◀ " + wizardProtocols[m.protoIdx] + " ▶", "←/→ switch protocol", false},
		{3, "Base URL", m.baseURLInput.View(), "API endpoint base URL", false},
		{4, "Set as default", boolPill(m.markDefault), defaultHint, defaultWarn},
		{5, "Vision (images)", boolPill(m.vision), "←/→ or Space to toggle", false},
		{6, "Thinking effort", "◀ " + wizardEfforts[m.effortIdx] + " ▶", "←/→ switch effort", false},
	}

	const labelCol = 18
	for _, r := range rows {
		cursor := "  "
		val := r.val
		if m.cfgFocus == r.idx {
			cursor = m.styles.selected.Render("▸ ")
			if r.idx == 2 || r.idx == 4 || r.idx == 5 || r.idx == 6 {
				val = m.styles.selected.Render(val)
			}
		}
		labelStyled := m.styles.fieldLabel.Render(padRightDisplay(r.label, labelCol))
		sb.WriteString(cursor + labelStyled + " : " + val + "\n")
		if (m.cfgFocus == r.idx || r.warn) && r.hint != "" {
			hintStyle := m.styles.subtitle
			if r.warn {
				hintStyle = m.styles.badgeWarn
			}
			sb.WriteString(strings.Repeat(" ", labelCol+5) + hintStyle.Render(r.hint) + "\n")
		}
	}

	sb.WriteString("\n")
	btn := "  [ Continue to API Key → ]"
	if m.cfgFocus == 7 {
		btn = m.styles.stepActive.Render("▸ Continue to API Key →")
	}
	sb.WriteString(btn + "\n\n")
	sb.WriteString(m.styles.help.Render("↑/↓/Tab switch field · ←/→ cycle options · Enter next · Esc back"))
	return sb.String()
}

func (m *modelWizard) viewCredentials() string {
	var sb strings.Builder
	const labelCol = 18
	innerW := max(40, m.frameWidth()-6)
	statusMaxW := max(24, innerW-labelCol-5)
	extraLines := 0

	envCursor := "  "
	if m.credFocus == 0 {
		envCursor = m.styles.selected.Render("▸ ")
	}
	ev := strings.TrimSpace(m.envVarInput.Value())
	st := m.inspectEnv(ev)
	showKeyInput := m.showAPIKeyInput()

	var envStatus string
	switch {
	case ev == "":
		envStatus = m.styles.subtitle.Render("leave empty for unauthenticated local model")
	case !isValidEnvVarName(ev):
		envStatus = m.styles.badgeWarn.Render(truncateDisplay(
			"⚠ invalid name — use [A-Za-z_][A-Za-z0-9_]* (e.g. OPENAI_API_KEY)",
			statusMaxW,
		))
	case st.HasValue && st.FromOS && st.InDotEnv:
		if st.OSValue == st.DotEnvVal {
			envStatus = m.styles.ok.Render(truncateDisplay(
				fmt.Sprintf("✓ Ready — set in OS env & ./.env (%s)", maskSecretValue(st.Effective)),
				statusMaxW,
			))
		} else if strings.TrimSpace(st.DotEnvVal) != "" {
			envStatus = m.styles.ok.Render(truncateDisplay(
				fmt.Sprintf("✓ Ready — OS env (%s) overrides ./.env (%s)", maskSecretValue(st.Effective), maskSecretValue(st.DotEnvVal)),
				statusMaxW,
			))
		} else {
			envStatus = m.styles.ok.Render(truncateDisplay(
				fmt.Sprintf("✓ Ready — set in OS env (%s), no need to re-enter", maskSecretValue(st.Effective)),
				statusMaxW,
			))
		}
	case st.HasValue && st.FromOS:
		envStatus = m.styles.ok.Render(truncateDisplay(
			fmt.Sprintf("✓ Ready — set in OS env (%s), no need to re-enter", maskSecretValue(st.Effective)),
			statusMaxW,
		))
	case st.HasValue && st.FromDotEnv:
		if showKeyInput {
			envStatus = m.styles.ok.Render(truncateDisplay(
				fmt.Sprintf("✓ Currently set in ./.env (%s)", maskSecretValue(st.Effective)),
				statusMaxW,
			))
		} else {
			envStatus = m.styles.ok.Render(truncateDisplay(
				fmt.Sprintf("✓ Ready — set in ./.env (%s), no need to re-enter", maskSecretValue(st.Effective)),
				statusMaxW,
			))
		}
	case st.InOS && !st.HasValue:
		if st.InDotEnv && strings.TrimSpace(st.DotEnvVal) != "" {
			envStatus = m.styles.badgeWarn.Render(truncateDisplay(
				fmt.Sprintf("⚠ OS env sets %s to empty string (shadows ./.env)", ev),
				statusMaxW,
			))
		} else {
			envStatus = m.styles.badgeWarn.Render(truncateDisplay(
				fmt.Sprintf("⚠ OS env sets %s to empty string — unset it or rename var", ev),
				statusMaxW,
			))
		}
	default:
		envStatus = m.styles.badgeWarn.Render(truncateDisplay(
			"○ not yet set — paste key below to save to ./.env",
			statusMaxW,
		))
	}

	sb.WriteString(envCursor + m.styles.fieldLabel.Render(padRightDisplay("Env variable name", labelCol)) + " : " + m.envVarInput.View() + "\n")
	sb.WriteString(strings.Repeat(" ", labelCol+5) + envStatus + "\n")

	if m.credFocus == 0 && (ev == "" || !st.HasValue) {
		if vars := m.dotEnvVarNames(ev); len(vars) > 0 {
			displayVars := vars
			more := ""
			if len(displayVars) > 4 {
				more = fmt.Sprintf(" (+%d more)", len(displayVars)-4)
				displayVars = displayVars[:4]
			}
			hint := fmt.Sprintf("In ./.env: %s%s", strings.Join(displayVars, ", "), more)
			sb.WriteString(strings.Repeat(" ", labelCol+5) + m.styles.subtitle.Render(truncateDisplay(hint, statusMaxW)) + "\n")
			extraLines++
		}
	}

	if showKeyInput {
		keyCursor := "  "
		if m.credFocus == 1 {
			keyCursor = m.styles.selected.Render("▸ ")
		}
		sb.WriteString(keyCursor + m.styles.fieldLabel.Render(padRightDisplay("API key (to .env)", labelCol)) + " : " + m.apiKeyInput.View() + "\n")

		typedKey := strings.TrimSpace(m.apiKeyInput.Value())
		if typedKey != "" && ev != "" && st.InOS {
			sb.WriteString(strings.Repeat(" ", labelCol+5) + m.styles.badgeWarn.Render(truncateDisplay(
				fmt.Sprintf("⚠ OS env %s takes precedence over ./.env at runtime", ev),
				statusMaxW,
			)) + "\n")
			extraLines++
		} else if typedKey != "" && ev != "" && st.InDotEnv {
			sb.WriteString(strings.Repeat(" ", labelCol+5) + m.styles.badgeWarn.Render(truncateDisplay(
				fmt.Sprintf("⚠ will overwrite existing %s in ./.env (mode 0600)", ev),
				statusMaxW,
			)) + "\n")
			extraLines++
		} else if m.credOverrideKey {
			sb.WriteString(strings.Repeat(" ", labelCol+5) + m.styles.subtitle.Render(truncateDisplay(
				"leave blank or press Esc to keep existing ./.env value",
				statusMaxW,
			)) + "\n")
			extraLines++
		}
	} else {
		// Saving 1 vertical row compared to when the API key input row is rendered.
		extraLines--
	}

	if m.dotenvErr != "" {
		sb.WriteString(m.styles.badgeWarn.Render(truncateDisplay("⚠ Could not parse ./.env: "+m.dotenvErr, innerW)) + "\n")
		extraLines++
	}

	sb.WriteString("\n")
	preview, previewErr := RenderModelMarkdown(m.draft())
	if previewErr != nil {
		preview = "(" + previewErr.Error() + ")"
	}
	previewLines := strings.Split(strings.TrimRight(preview, "\n"), "\n")
	maxPreviewLines := max(3, m.height-18-extraLines)
	if len(previewLines) > maxPreviewLines {
		omitted := len(previewLines) - maxPreviewLines + 1
		previewLines = append(previewLines[:maxPreviewLines-1], fmt.Sprintf("... (%d more lines)", omitted))
	}
	previewBody := strings.Join(previewLines, "\n")
	localName := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(m.localNameInput.Value()), ".md"))
	sb.WriteString(m.styles.subtitle.Render(fmt.Sprintf("Preview — ./models/%s.md:", localName)) + "\n")
	sb.WriteString(m.styles.activeBox.Width(innerW).Render(previewBody) + "\n\n")

	btn := "  [ Save model & enter Setup TUI ]"
	if m.credFocus == 2 {
		btn = m.styles.stepActive.Render("▸ Save model & enter Setup TUI")
	}
	sb.WriteString(btn + "\n\n")
	helpText := "↑/↓/Tab switch field · Enter confirm & save · Esc back · Ctrl+C cancel"
	if m.canReplaceDotEnvKey() {
		helpText = "↑/↓/Tab switch · r replace key in ./.env · Enter confirm & save · Esc back"
	}
	sb.WriteString(m.styles.help.Render(helpText))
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
	isDark := tui.DetectDarkBackgroundFromEnv()
	wiz := newModelWizardWithTheme(ctx, rootDir, existing, client, apiURL, isDark)
	prog := tea.NewProgram(
		wiz,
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

func (m *modelWizard) modelFileExists(localName string) bool {
	norm := strings.Trim(filepath.ToSlash(strings.TrimSuffix(strings.TrimSpace(localName), ".md")), "/")
	if norm == "" {
		return false
	}
	for _, em := range m.existingModels {
		if em.Name == norm {
			return true
		}
	}
	if m.rootDir == "" || strings.Contains(norm, "..") || strings.ContainsAny(norm, "\\\x00") {
		return false
	}
	_, err := os.Stat(filepath.Join(m.rootDir, "models", filepath.FromSlash(norm)+".md"))
	return err == nil
}

func (m *modelWizard) renderScrollStatus(cursor, offset, end, total int) string {
	status := fmt.Sprintf("  %d / %d", cursor+1, total)
	if offset > 0 {
		status += " · ↑ more"
	}
	if end < total {
		status += " · ↓ more"
	}
	return m.styles.subtitle.Render(status)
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
