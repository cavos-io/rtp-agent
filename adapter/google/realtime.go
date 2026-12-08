package google

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio"
	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/library/logger"
	cavosmath "github.com/cavos-io/rtp-agent/library/math"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"github.com/cavos-io/rtp-agent/library/utils/images"
	"google.golang.org/genai"
)

const (
	defaultGoogleRealtimeGeminiModel = "gemini-2.5-flash-native-audio-preview-12-2025"
	defaultGoogleRealtimeVertexModel = "gemini-live-2.5-flash-native-audio"
	defaultGoogleRealtimeVoice       = "Puck"
	defaultGoogleRealtimeLocation    = "us-central1"
	googleRealtimeInputSampleRate    = 16000
	googleRealtimeInputChannels      = 1
	googleRealtimeOutputSampleRate   = 24000
	googleRealtimeOutputChannels     = 1
)

var googleRealtimeGenerateReplyTimeout = 5 * time.Second

var (
	knownGoogleRealtimeGeminiModels = map[string]struct{}{
		"gemini-3.1-flash-live-preview":                 {},
		"gemini-2.5-flash-native-audio-preview-12-2025": {},
	}
	knownGoogleRealtimeVertexModels = map[string]struct{}{
		"gemini-live-2.5-flash-native-audio": {},
	}
)

type RealtimeModel struct {
	mu                        sync.Mutex
	apiKey                    string
	instructions              string
	instructionsSet           bool
	model                     string
	voice                     string
	language                  string
	vertexAI                  bool
	project                   string
	location                  string
	modalities                []string
	turnDetection             bool
	inputAudioTranscription   bool
	outputAudioTranscription  bool
	candidateCount            int
	maxOutputTokens           int
	maxOutputTokensSet        bool
	topP                      float64
	topPSet                   bool
	topK                      int
	topKSet                   bool
	presencePenalty           float64
	presencePenaltySet        bool
	frequencyPenalty          float64
	frequencyPenaltySet       bool
	temperature               float64
	temperatureSet            bool
	toolBehavior              any
	toolBehaviorSet           bool
	toolResponseScheduling    any
	toolResponseSchedulingSet bool
	proactivity               bool
	proactivitySet            bool
	affectiveDialog           bool
	affectiveDialogSet        bool
	contextWindowCompression  *genai.ContextWindowCompressionConfig
	thinkingConfig            *genai.ThinkingConfig
	mediaResolution           genai.MediaResolution
	imageEncodeOptions        images.EncodeOptions
	httpOptions               *genai.HTTPOptions
	connectOptions            llm.APIConnectOptions
	realtimeInputConfig       *genai.RealtimeInputConfig
	sessionResumptionHandle   string
	apiVersion                string
	apiVersionSet             bool
	connector                 googleRealtimeConnector
	sessions                  map[*googleRealtimeSession]struct{}
}

type RealtimeOption func(*googleRealtimeOptions)

// Deprecated: use RealtimeOption.
type GoogleRealtimeOption = RealtimeOption

type googleRealtimeOptions struct {
	model                     string
	modelSet                  bool
	instructions              string
	instructionsSet           bool
	voice                     string
	voiceSet                  bool
	language                  string
	vertexAI                  *bool
	project                   string
	projectSet                bool
	location                  string
	locationSet               bool
	modalities                []string
	modalitiesSet             bool
	turnDetection             *bool
	inputAudioTranscription   *bool
	outputAudioTranscription  *bool
	candidateCount            int
	maxOutputTokens           int
	maxOutputTokensSet        bool
	topP                      float64
	topPSet                   bool
	topK                      int
	topKSet                   bool
	presencePenalty           float64
	presencePenaltySet        bool
	frequencyPenalty          float64
	frequencyPenaltySet       bool
	temperature               float64
	temperatureSet            bool
	toolBehavior              any
	toolBehaviorSet           bool
	toolResponseScheduling    any
	toolResponseSchedulingSet bool
	proactivity               bool
	proactivitySet            bool
	affectiveDialog           bool
	affectiveDialogSet        bool
	contextWindowCompression  *genai.ContextWindowCompressionConfig
	thinkingConfig            *genai.ThinkingConfig
	mediaResolution           genai.MediaResolution
	imageEncodeOptions        images.EncodeOptions
	imageEncodeOptionsSet     bool
	httpOptions               *genai.HTTPOptions
	apiVersion                string
	apiVersionSet             bool
	connectOptions            *llm.APIConnectOptions
	realtimeInputConfig       *genai.RealtimeInputConfig
	sessionResumptionHandle   string
	connector                 googleRealtimeConnector
}

type googleRealtimeConnector interface {
	Connect(context.Context, string, *genai.LiveConnectConfig) (googleRealtimeLiveSession, error)
}

type googleRealtimeLiveSession interface {
	SendRealtimeInput(genai.LiveRealtimeInput) error
	SendClientContent(genai.LiveClientContentInput) error
	SendToolResponse(genai.LiveToolResponseInput) error
	Receive() (*genai.LiveServerMessage, error)
	Close() error
}

func WithGoogleRealtimeModel(model string) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.model = model
		options.modelSet = true
	}
}

func WithGoogleRealtimeInstructions(instructions string) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.instructions = instructions
		options.instructionsSet = true
	}
}

func WithGoogleRealtimeVoice(voice string) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.voice = voice
		options.voiceSet = true
	}
}

func WithGoogleRealtimeLanguage(language string) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.language = language
	}
}

func WithGoogleRealtimeVertexAI(enabled bool) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.vertexAI = &enabled
	}
}

func WithGoogleRealtimeProject(project string) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.project = project
		options.projectSet = true
	}
}

func WithGoogleRealtimeLocation(location string) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.location = location
		options.locationSet = true
	}
}

func WithGoogleRealtimeModalities(modalities []string) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.modalities = append([]string(nil), modalities...)
		options.modalitiesSet = true
	}
}

func WithGoogleRealtimeTurnDetection(enabled bool) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.turnDetection = &enabled
	}
}

func WithGoogleRealtimeInputAudioTranscription(enabled bool) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.inputAudioTranscription = &enabled
	}
}

func WithGoogleRealtimeOutputAudioTranscription(enabled bool) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.outputAudioTranscription = &enabled
	}
}

func WithGoogleRealtimeCandidateCount(count int) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.candidateCount = count
	}
}

func WithGoogleRealtimeMaxOutputTokens(tokens int) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.maxOutputTokens = tokens
		options.maxOutputTokensSet = true
	}
}

func WithGoogleRealtimeTopP(topP float64) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.topP = topP
		options.topPSet = true
	}
}

func WithGoogleRealtimeTopK(topK int) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.topK = topK
		options.topKSet = true
	}
}

func WithGoogleRealtimePresencePenalty(penalty float64) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.presencePenalty = penalty
		options.presencePenaltySet = true
	}
}

func WithGoogleRealtimeFrequencyPenalty(penalty float64) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.frequencyPenalty = penalty
		options.frequencyPenaltySet = true
	}
}

func WithGoogleRealtimeTemperature(temperature float64) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.temperature = temperature
		options.temperatureSet = true
	}
}

func WithGoogleRealtimeToolBehavior(behavior any) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.toolBehavior = behavior
		options.toolBehaviorSet = true
	}
}

func WithGoogleRealtimeToolResponseScheduling(scheduling any) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.toolResponseScheduling = scheduling
		options.toolResponseSchedulingSet = true
	}
}

func WithGoogleRealtimeProactivity(enabled bool) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.proactivity = enabled
		options.proactivitySet = true
	}
}

func WithGoogleRealtimeAffectiveDialog(enabled bool) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.affectiveDialog = enabled
		options.affectiveDialogSet = true
	}
}

func WithGoogleRealtimeContextWindowCompression(config *genai.ContextWindowCompressionConfig) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.contextWindowCompression = config
	}
}

func WithGoogleRealtimeThinkingConfig(config *genai.ThinkingConfig) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.thinkingConfig = config
	}
}

func WithGoogleRealtimeMediaResolution(resolution genai.MediaResolution) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.mediaResolution = resolution
	}
}

func WithGoogleRealtimeImageEncodeOptions(encodeOptions images.EncodeOptions) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.imageEncodeOptions = encodeOptions
		options.imageEncodeOptionsSet = true
	}
}

func WithGoogleRealtimeHTTPOptions(httpOptions *genai.HTTPOptions) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.httpOptions = httpOptions
	}
}

func WithGoogleRealtimeAPIVersion(apiVersion string) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.apiVersion = apiVersion
		options.apiVersionSet = true
	}
}

func WithGoogleRealtimeConnectOptions(connectOptions llm.APIConnectOptions) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.connectOptions = &connectOptions
	}
}

func WithGoogleRealtimeInputConfig(config *genai.RealtimeInputConfig) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.realtimeInputConfig = config
	}
}

func WithGoogleRealtimeSessionResumptionHandle(handle string) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.sessionResumptionHandle = handle
	}
}

func WithGoogleRealtimeConnector(connector googleRealtimeConnector) RealtimeOption {
	return func(options *googleRealtimeOptions) {
		options.connector = connector
	}
}

func NewRealtimeModel(apiKey string, opts ...RealtimeOption) (*RealtimeModel, error) {
	options := googleRealtimeOptions{}
	for _, opt := range opts {
		opt(&options)
	}
	vertexAI := googleRealtimeDefaultVertexAI()
	if options.vertexAI != nil {
		vertexAI = *options.vertexAI
	}
	modelName := options.model
	if !options.modelSet {
		if vertexAI {
			modelName = defaultGoogleRealtimeVertexModel
		} else {
			modelName = defaultGoogleRealtimeGeminiModel
		}
	}
	if err := validateGoogleRealtimeModelAPI(modelName, vertexAI); err != nil {
		return nil, err
	}
	if apiKey == "" {
		apiKey = os.Getenv("GOOGLE_API_KEY")
	}
	project := options.project
	if !options.projectSet {
		project = os.Getenv("GOOGLE_CLOUD_PROJECT")
	}
	location := options.location
	if !options.locationSet {
		location = os.Getenv("GOOGLE_CLOUD_LOCATION")
	}
	if vertexAI {
		if location == "" && !options.locationSet {
			location = defaultGoogleRealtimeLocation
		}
		if project == "" || location == "" {
			return nil, errors.New("project is required for VertexAI via project option or GOOGLE_CLOUD_PROJECT environment variable")
		}
		apiKey = ""
	} else {
		project = ""
		location = ""
		if apiKey == "" {
			return nil, errors.New("API key is required for Google API either via api_key or GOOGLE_API_KEY environment variable")
		}
	}
	voice := options.voice
	if !options.voiceSet {
		voice = defaultGoogleRealtimeVoice
	}
	modalities := options.modalities
	if !options.modalitiesSet {
		modalities = []string{"AUDIO"}
	} else {
		modalities = append([]string(nil), modalities...)
	}
	turnDetection := true
	if options.turnDetection != nil {
		turnDetection = *options.turnDetection
	}
	if googleRealtimeManualActivityDetection(options.realtimeInputConfig) {
		turnDetection = false
	}
	inputAudioTranscription := true
	if options.inputAudioTranscription != nil {
		inputAudioTranscription = *options.inputAudioTranscription
	}
	outputAudioTranscription := true
	if options.outputAudioTranscription != nil {
		outputAudioTranscription = *options.outputAudioTranscription
	}
	candidateCount := options.candidateCount
	if candidateCount == 0 {
		candidateCount = 1
	}
	connectOptions := llm.DefaultAPIConnectOptions()
	if options.connectOptions != nil {
		connectOptions = *options.connectOptions
	}
	if err := connectOptions.Validate(); err != nil {
		return nil, err
	}
	apiVersion := "v1beta"
	if options.apiVersionSet {
		apiVersion = options.apiVersion
	} else if !vertexAI && ((options.proactivitySet && options.proactivity) || (options.affectiveDialogSet && options.affectiveDialog)) {
		apiVersion = "v1alpha"
	}
	return &RealtimeModel{
		apiKey:                    apiKey,
		instructions:              options.instructions,
		instructionsSet:           options.instructionsSet,
		model:                     modelName,
		voice:                     voice,
		language:                  options.language,
		vertexAI:                  vertexAI,
		project:                   project,
		location:                  location,
		modalities:                modalities,
		turnDetection:             turnDetection,
		inputAudioTranscription:   inputAudioTranscription,
		outputAudioTranscription:  outputAudioTranscription,
		candidateCount:            candidateCount,
		maxOutputTokens:           options.maxOutputTokens,
		maxOutputTokensSet:        options.maxOutputTokensSet,
		topP:                      options.topP,
		topPSet:                   options.topPSet,
		topK:                      options.topK,
		topKSet:                   options.topKSet,
		presencePenalty:           options.presencePenalty,
		presencePenaltySet:        options.presencePenaltySet,
		frequencyPenalty:          options.frequencyPenalty,
		frequencyPenaltySet:       options.frequencyPenaltySet,
		temperature:               options.temperature,
		temperatureSet:            options.temperatureSet,
		toolBehavior:              options.toolBehavior,
		toolBehaviorSet:           options.toolBehaviorSet,
		toolResponseScheduling:    options.toolResponseScheduling,
		toolResponseSchedulingSet: options.toolResponseSchedulingSet,
		proactivity:               options.proactivity,
		proactivitySet:            options.proactivitySet,
		affectiveDialog:           options.affectiveDialog,
		affectiveDialogSet:        options.affectiveDialogSet,
		contextWindowCompression:  options.contextWindowCompression,
		thinkingConfig:            options.thinkingConfig,
		mediaResolution:           options.mediaResolution,
		imageEncodeOptions:        googleRealtimeImageEncodeOptions(options),
		httpOptions:               options.httpOptions,
		connectOptions:            connectOptions,
		realtimeInputConfig:       options.realtimeInputConfig,
		sessionResumptionHandle:   options.sessionResumptionHandle,
		apiVersion:                apiVersion,
		apiVersionSet:             options.apiVersionSet,
		connector:                 options.connector,
	}, nil
}

func googleRealtimeImageEncodeOptions(options googleRealtimeOptions) images.EncodeOptions {
	if options.imageEncodeOptionsSet {
		return options.imageEncodeOptions
	}
	return images.NewEncodeOptions()
}

func (m *RealtimeModel) UpdateOptions(opts ...RealtimeOption) {
	if m == nil {
		return
	}
	options := googleRealtimeOptions{}
	for _, opt := range opts {
		opt(&options)
	}
	sessions := make(map[*googleRealtimeSession]struct{})
	m.mu.Lock()
	if options.voiceSet {
		m.voice = options.voice
		for session := range m.sessions {
			sessions[session] = struct{}{}
		}
	}
	if options.temperatureSet {
		m.temperature = options.temperature
		m.temperatureSet = true
		for session := range m.sessions {
			sessions[session] = struct{}{}
		}
	}
	if options.toolBehaviorSet {
		m.toolBehavior = options.toolBehavior
		m.toolBehaviorSet = true
		for session := range m.sessions {
			sessions[session] = struct{}{}
		}
	}
	if options.toolResponseSchedulingSet {
		m.toolResponseScheduling = options.toolResponseScheduling
		m.toolResponseSchedulingSet = true
		for session := range m.sessions {
			sessions[session] = struct{}{}
		}
	}
	m.mu.Unlock()
	for session := range sessions {
		if options.voiceSet || options.temperatureSet || options.toolBehaviorSet {
			_ = session.reconnectWithModelOptions(googleRealtimeReconnectOptions{
				voice:           options.voice,
				voiceSet:        options.voiceSet,
				temperature:     options.temperature,
				temperatureSet:  options.temperatureSet,
				toolBehavior:    options.toolBehavior,
				toolBehaviorSet: options.toolBehaviorSet,
			})
		}
		if options.toolResponseSchedulingSet {
			session.updateToolResponseScheduling(options.toolResponseScheduling)
		}
	}
}

type googleRealtimeReconnectOptions struct {
	voice           string
	voiceSet        bool
	temperature     float64
	temperatureSet  bool
	toolBehavior    any
	toolBehaviorSet bool
}

func googleRealtimeDefaultVertexAI() bool {
	value := strings.ToLower(os.Getenv("GOOGLE_GENAI_USE_VERTEXAI"))
	return value == "true" || value == "1"
}

func validateGoogleRealtimeModelAPI(model string, vertexAI bool) error {
	if vertexAI {
		if _, ok := knownGoogleRealtimeGeminiModels[model]; ok {
			return fmt.Errorf("Model %q is a Gemini API model, but vertexai=True", model)
		}
		return nil
	}
	if _, ok := knownGoogleRealtimeVertexModels[model]; ok {
		return fmt.Errorf("Model %q is a VertexAI model, but vertexai=False", model)
	}
	return nil
}

func googleRealtime1008ErrorHint(err error) string {
	if err == nil {
		return ""
	}
	message := strings.ToLower(err.Error())
	if !strings.Contains(message, "1008") && !strings.Contains(message, "policy violation") {
		return ""
	}
	return "\n\nHint: A 1008 policy violation error often indicates that the model name " +
		"doesn't match the API being used. VertexAI models typically start with " +
		"'gemini-live-', while Gemini API models start with 'gemini-2.' or similar. " +
		"Please verify your model name matches your API configuration."
}

func (m *RealtimeModel) Model() string {
	if m == nil {
		return defaultGoogleRealtimeGeminiModel
	}
	return m.model
}

func (m *RealtimeModel) Provider() string {
	if m != nil && m.vertexAI {
		return "Vertex AI"
	}
	return "Gemini"
}

func (m *RealtimeModel) Capabilities() llm.RealtimeCapabilities {
	mutable := true
	if m != nil && strings.Contains(m.model, "3.1") {
		mutable = false
	}
	return llm.RealtimeCapabilities{
		MessageTruncation:       false,
		TurnDetection:           m == nil || m.turnDetection,
		UserTranscription:       m == nil || m.inputAudioTranscription,
		AutoToolReplyGeneration: true,
		AudioOutput:             m == nil || googleRealtimeHasAudioModality(m.modalities),
		ManualFunctionCalls:     false,
		MutableChatContext:      mutable,
		MutableInstructions:     mutable,
		MutableTools:            false,
		PerResponseToolChoice:   false,
	}
}

func googleRealtimeHasAudioModality(modalities []string) bool {
	for _, modality := range modalities {
		if strings.EqualFold(modality, "AUDIO") {
			return true
		}
	}
	return false
}

func (m *RealtimeModel) Session() (llm.RealtimeSession, error) {
	if m == nil {
		return nil, errors.New("google realtime model is nil")
	}
	connector := m.connector
	if connector == nil {
		connector = googleRealtimeDefaultConnector{model: m}
	}
	ctx, cancel := context.WithCancel(context.Background())
	config := m.liveConnectConfig()
	liveSession, err := googleRealtimeConnectWithRetry(ctx, connector, m.Model(), config, m.connectOptions)
	if err != nil {
		cancel()
		return nil, llm.NewAPIConnectionError(fmt.Sprintf("Failed to connect to Gemini Live: %v%s", err, googleRealtime1008ErrorHint(err)))
	}
	capabilities := m.Capabilities()
	session := &googleRealtimeSession{
		owner:                    m,
		ctx:                      ctx,
		cancel:                   cancel,
		connector:                connector,
		liveSession:              liveSession,
		liveConfig:               config,
		modelName:                m.Model(),
		provider:                 m.Provider(),
		instructions:             m.instructions,
		voice:                    m.voice,
		temperature:              m.temperature,
		temperatureSet:           m.temperatureSet,
		vertexAI:                 m.vertexAI,
		audioOutput:              capabilities.AudioOutput,
		outputAudioTranscription: m.outputAudioTranscription,
		mutableInstructions:      capabilities.MutableInstructions,
		mutableChatContext:       capabilities.MutableChatContext,
		chatCtx:                  llm.EmptyChatContext(),
		toolBehavior:             m.toolBehavior,
		toolResponseScheduling:   m.toolResponseScheduling,
		eventCh:                  make(chan llm.RealtimeEvent, 16),
		audioStream:              audio.NewAudioByteStream(googleRealtimeInputSampleRate, googleRealtimeInputChannels, googleRealtimeInputSampleRate/20),
		inputAudio:               &googleRealtimeInputAudioNormalizer{},
		imageEncodeOptions:       m.imageEncodeOptions,
		sessionResumptionHandle:  m.sessionResumptionHandle,
		manualActivityDetection:  googleRealtimeManualActivityDetection(m.realtimeInputConfig) || !m.turnDetection,
		suppressActivityStart:    googleRealtimeNoInterruption(m.realtimeInputConfig),
	}
	m.registerSession(session)
	go session.receiveLoop(liveSession)
	return session, nil
}

func googleRealtimeConnectWithRetry(ctx context.Context, connector googleRealtimeConnector, modelName string, config *genai.LiveConnectConfig, options llm.APIConnectOptions) (googleRealtimeLiveSession, error) {
	var lastErr error
	for attempt := 0; ; attempt++ {
		connectCtx := ctx
		cancel := func() {}
		if options.Timeout > 0 {
			connectCtx, cancel = context.WithTimeout(ctx, options.Timeout)
		}
		liveSession, err := connector.Connect(connectCtx, modelName, config)
		cancel()
		if err == nil {
			return liveSession, nil
		}
		lastErr = err
		if attempt >= options.MaxRetry {
			return nil, lastErr
		}
		interval := options.IntervalForRetry(attempt)
		if interval <= 0 {
			continue
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (m *RealtimeModel) registerSession(session *googleRealtimeSession) {
	if m == nil || session == nil {
		return
	}
	m.mu.Lock()
	if m.sessions == nil {
		m.sessions = make(map[*googleRealtimeSession]struct{})
	}
	m.sessions[session] = struct{}{}
	m.mu.Unlock()
}

func (m *RealtimeModel) unregisterSession(session *googleRealtimeSession) {
	if m == nil || session == nil {
		return
	}
	m.mu.Lock()
	delete(m.sessions, session)
	m.mu.Unlock()
}

func (m *RealtimeModel) Close() error { return nil }

func (m *RealtimeModel) liveConnectConfig() *genai.LiveConnectConfig {
	config := &genai.LiveConnectConfig{
		HTTPOptions:        googleRealtimeHTTPOptions(m.httpOptions, m.apiVersion, !m.apiVersionSet, m.connectOptions),
		ResponseModalities: googleRealtimeModalities(m.modalities),
		SpeechConfig: &genai.SpeechConfig{
			VoiceConfig: &genai.VoiceConfig{
				PrebuiltVoiceConfig: &genai.PrebuiltVoiceConfig{VoiceName: m.voice},
			},
			LanguageCode: m.language,
		},
		SessionResumption: &genai.SessionResumptionConfig{Handle: m.sessionResumptionHandle},
	}
	if m.instructionsSet {
		config.SystemInstruction = &genai.Content{Parts: []*genai.Part{{Text: m.instructions}}}
	}
	if m.inputAudioTranscription {
		config.InputAudioTranscription = &genai.AudioTranscriptionConfig{}
	}
	if m.outputAudioTranscription {
		config.OutputAudioTranscription = &genai.AudioTranscriptionConfig{}
	}
	if m.proactivitySet {
		value := m.proactivity
		config.Proactivity = &genai.ProactivityConfig{ProactiveAudio: &value}
	}
	if m.affectiveDialogSet {
		value := m.affectiveDialog
		config.EnableAffectiveDialog = &value
	}
	if m.contextWindowCompression != nil {
		config.ContextWindowCompression = m.contextWindowCompression
	}
	if m.realtimeInputConfig != nil {
		config.RealtimeInputConfig = m.realtimeInputConfig
	} else if !m.turnDetection {
		config.RealtimeInputConfig = &genai.RealtimeInputConfig{
			AutomaticActivityDetection: &genai.AutomaticActivityDetection{Disabled: true},
		}
	}
	if m.temperatureSet {
		value := float32(m.temperature)
		config.Temperature = &value
	}
	if m.topPSet {
		value := float32(m.topP)
		config.TopP = &value
	}
	if m.topKSet {
		value := float32(m.topK)
		config.TopK = &value
	}
	if m.maxOutputTokensSet {
		config.MaxOutputTokens = int32(m.maxOutputTokens)
	}
	if m.thinkingConfig != nil {
		config.ThinkingConfig = m.thinkingConfig
	}
	if m.mediaResolution != "" {
		config.MediaResolution = m.mediaResolution
	}
	return config
}

func googleRealtimeHTTPOptions(options *genai.HTTPOptions, apiVersion string, defaultAPIVersion bool, connectOptions llm.APIConnectOptions) *genai.HTTPOptions {
	var clone genai.HTTPOptions
	if options != nil {
		clone = *options
		if options.Timeout != nil {
			timeout := *options.Timeout
			clone.Timeout = &timeout
		}
		if options.Headers != nil {
			clone.Headers = make(http.Header, len(options.Headers)+1)
			for key, values := range options.Headers {
				for _, value := range values {
					clone.Headers.Add(key, value)
				}
			}
		}
		if options.ExtraBody != nil {
			clone.ExtraBody = make(map[string]any, len(options.ExtraBody))
			for key, value := range options.ExtraBody {
				clone.ExtraBody[key] = value
			}
		}
	}
	if clone.APIVersion == "" {
		clone.APIVersion = apiVersion
	}
	if clone.APIVersion == "" && defaultAPIVersion {
		clone.APIVersion = "v1beta"
	}
	if clone.Timeout == nil {
		timeout := connectOptions.Timeout
		clone.Timeout = &timeout
	}
	if clone.Headers == nil {
		clone.Headers = http.Header{}
	}
	for key := range clone.Headers {
		if strings.EqualFold(key, "x-goog-api-client") {
			delete(clone.Headers, key)
		}
	}
	clone.Headers.Set("x-goog-api-client", "livekit-agents/"+PluginVersion)
	return &clone
}

func googleRealtimeModalities(modalities []string) []genai.Modality {
	out := make([]genai.Modality, 0, len(modalities))
	for _, modality := range modalities {
		switch strings.ToUpper(modality) {
		case "AUDIO":
			out = append(out, genai.ModalityAudio)
		case "TEXT":
			out = append(out, genai.ModalityText)
		}
	}
	return out
}

func googleRealtimeChatContextTurns(chatCtx *llm.ChatContext) ([]*genai.Content, error) {
	injectDummy := false
	contentCtx := chatCtx.Copy(llm.ChatContextCopyOptions{ExcludeFunctionCall: true})
	turnsMap, _ := contentCtx.ToProviderFormat("google", llm.ChatContextProviderFormatOptions{
		InjectDummyUserMessage: &injectDummy,
	})
	turns := make([]*genai.Content, 0, len(turnsMap))
	for _, turnMap := range turnsMap {
		data, err := json.Marshal(turnMap)
		if err != nil {
			return nil, err
		}
		var turn genai.Content
		if err := json.Unmarshal(data, &turn); err != nil {
			return nil, err
		}
		if len(turn.Parts) > 0 {
			turns = append(turns, &turn)
		}
	}
	return turns, nil
}

func googleRealtimeToolResponses(chatCtx *llm.ChatContext, vertexAI bool, scheduling any, silentScheduling bool) []*genai.FunctionResponse {
	responses := make([]*genai.FunctionResponse, 0)
	for _, item := range chatCtx.Items {
		output, ok := item.(*llm.FunctionCallOutput)
		if !ok {
			continue
		}
		payload := map[string]any{"output": output.Output}
		if output.IsError {
			payload = map[string]any{"error": output.Output}
		}
		response := &genai.FunctionResponse{
			Name:     output.Name,
			Response: payload,
		}
		switch value := scheduling.(type) {
		case genai.FunctionResponseScheduling:
			response.Scheduling = value
		case string:
			response.Scheduling = genai.FunctionResponseScheduling(value)
		}
		if output.SuppressReply {
			if !vertexAI && silentScheduling {
				response.Scheduling = genai.FunctionResponseSchedulingSilent
			} else {
				logger.Logger.Warnw("Gemini may reply to a silent tool result; silent scheduling requires non-blocking tools on the Gemini API", nil, "tool", output.Name)
			}
		}
		if !vertexAI {
			response.ID = output.CallID
		}
		responses = append(responses, response)
	}
	return responses
}

type googleRealtimeDefaultConnector struct {
	model *RealtimeModel
}

func (c googleRealtimeDefaultConnector) Connect(ctx context.Context, modelName string, config *genai.LiveConnectConfig) (googleRealtimeLiveSession, error) {
	apiVersion := "v1beta"
	defaultAPIVersion := true
	if c.model != nil && c.model.apiVersionSet {
		apiVersion = c.model.apiVersion
		defaultAPIVersion = false
	} else if c.model != nil && c.model.apiVersion != "" {
		apiVersion = c.model.apiVersion
	}
	httpOptions := googleRealtimeHTTPOptions(c.model.httpOptions, apiVersion, defaultAPIVersion, c.model.connectOptions)
	clientConfig := &genai.ClientConfig{
		APIKey:      c.model.apiKey,
		HTTPOptions: *httpOptions,
	}
	if c.model.vertexAI {
		clientConfig.Backend = genai.BackendVertexAI
		clientConfig.Project = c.model.project
		clientConfig.Location = c.model.location
	} else {
		clientConfig.Backend = genai.BackendGeminiAPI
	}
	client, err := genai.NewClient(ctx, clientConfig)
	if err != nil {
		return nil, err
	}
	connectConfig := googleRealtimeCloneLiveConfig(config)
	if connectConfig != nil {
		connectConfig.HTTPOptions = nil
	}
	return client.Live.Connect(ctx, modelName, connectConfig)
}

type googleRealtimeSession struct {
	owner                    *RealtimeModel
	ctx                      context.Context
	cancel                   context.CancelFunc
	connector                googleRealtimeConnector
	liveSession              googleRealtimeLiveSession
	liveConfig               *genai.LiveConnectConfig
	modelName                string
	provider                 string
	instructions             string
	voice                    string
	temperature              float64
	temperatureSet           bool
	vertexAI                 bool
	audioOutput              bool
	outputAudioTranscription bool
	mutableInstructions      bool
	mutableChatContext       bool
	chatCtx                  *llm.ChatContext
	tools                    []llm.Tool
	toolBehavior             any
	toolResponseScheduling   any
	eventCh                  chan llm.RealtimeEvent
	audioStream              *audio.AudioByteStream
	inputAudio               *googleRealtimeInputAudioNormalizer
	imageEncodeOptions       images.EncodeOptions
	generation               *googleRealtimeGeneration
	responseSeq              int
	pendingReply             bool
	pendingReplyAt           time.Time
	sessionResumptionHandle  string
	inputID                  string
	inputSeq                 int
	inputText                string
	manualActivityDetection  bool
	inUserActivity           bool
	suppressActivityStart    bool
	closeOnce                sync.Once
	closed                   bool
	sendMu                   sync.Mutex
	mu                       sync.Mutex
}

type googleRealtimeGeneration struct {
	responseID    string
	messageCh     chan llm.MessageGeneration
	functionCh    chan *llm.FunctionCall
	textCh        chan string
	audioCh       chan *model.AudioFrame
	modalitiesCh  chan []string
	outputText    string
	audioChClosed bool
	createdAt     time.Time
	firstTokenAt  time.Time
	completedAt   time.Time
	closed        bool
}

func (s *googleRealtimeSession) UpdateInstructions(instructions string) error {
	if s == nil {
		return nil
	}
	if s.instructions == instructions {
		return nil
	}
	s.instructions = instructions
	googleRealtimeSetConfigInstructions(s.liveConfig, instructions)
	if !s.mutableInstructions || s.isClosed() {
		return nil
	}
	liveSession := s.activeLiveSession()
	if liveSession == nil {
		return nil
	}
	role := ""
	if s.vertexAI {
		role = "model"
	}
	turnComplete := false
	return s.sendClientContentWithReconnect(liveSession, genai.LiveClientContentInput{
		Turns: []*genai.Content{{
			Role:  role,
			Parts: []*genai.Part{{Text: instructions}},
		}},
		TurnComplete: &turnComplete,
	})
}
func (s *googleRealtimeSession) UpdateChatContext(chatCtx *llm.ChatContext) error {
	if s == nil || chatCtx == nil {
		return nil
	}
	nextCtx := chatCtx.Copy(llm.ChatContextCopyOptions{
		ExcludeHandoff:      true,
		ExcludeInstructions: true,
		ExcludeEmptyMessage: true,
		ExcludeConfigUpdate: true,
	})
	if s.chatCtx == nil {
		s.chatCtx = llm.EmptyChatContext()
	}
	diffOps := llm.ComputeChatCtxDiff(s.chatCtx, nextCtx)
	appendCtx := llm.EmptyChatContext()
	for _, create := range diffOps.ToCreate {
		itemID := create[1]
		if itemID == nil {
			continue
		}
		if item := nextCtx.GetByID(*itemID); item != nil {
			appendCtx.Items = append(appendCtx.Items, item)
		}
	}
	if len(appendCtx.Items) == 0 || s.isClosed() {
		s.chatCtx = nextCtx
		return nil
	}
	liveSession := s.activeLiveSession()
	if liveSession == nil {
		s.chatCtx = nextCtx
		return nil
	}
	if s.mutableChatContext {
		turns, err := googleRealtimeChatContextTurns(appendCtx)
		if err != nil {
			return err
		}
		if len(turns) > 0 {
			turnComplete := false
			if err := s.sendClientContentWithReconnect(liveSession, genai.LiveClientContentInput{
				Turns:        turns,
				TurnComplete: &turnComplete,
			}); err != nil {
				return err
			}
		}
	}
	s.mu.Lock()
	scheduling, behavior := s.toolResponseScheduling, googleRealtimeToolBehavior(s.toolBehavior)
	s.mu.Unlock()
	responses := googleRealtimeToolResponses(appendCtx, s.vertexAI, scheduling, behavior == genai.BehaviorNonBlocking)
	if len(responses) == 0 {
		s.chatCtx = nextCtx
		return nil
	}
	if err := s.sendToolResponseWithReconnect(liveSession, genai.LiveToolResponseInput{FunctionResponses: responses}); err != nil {
		return err
	}
	s.chatCtx = nextCtx
	return nil
}
func (s *googleRealtimeSession) UpdateTools(tools []llm.Tool) error {
	return s.reconnectWithTools(tools)
}
func (s *googleRealtimeSession) UpdateOptions(options llm.RealtimeSessionOptions) error {
	if googleRealtimeSessionOptionsNoop(options) {
		return nil
	}
	voiceSet := googleRealtimeVoiceOptionGiven(options)
	turnDetectionSet := googleRealtimeTurnDetectionOptionGiven(options)
	if voiceSet || turnDetectionSet {
		return s.reconnectWithVoiceTurnDetection(
			options.Voice,
			voiceSet,
			googleRealtimeTurnDetectionEnabled(options.TurnDetection),
			turnDetectionSet,
		)
	}
	return nil
}

func googleRealtimeSessionOptionsNoop(options llm.RealtimeSessionOptions) bool {
	return !googleRealtimeVoiceOptionGiven(options) &&
		!options.SpeedSet &&
		!options.MaxResponseOutputTokensSet &&
		!options.TruncationSet &&
		!options.TracingSet &&
		!options.ReasoningSet &&
		!googleRealtimeTurnDetectionOptionGiven(options) &&
		!options.InputAudioTranscriptionSet &&
		!options.InputAudioNoiseReductionSet
}

func googleRealtimeVoiceOptionGiven(options llm.RealtimeSessionOptions) bool {
	return options.VoiceSet || options.Voice != ""
}

func googleRealtimeTurnDetectionOptionGiven(options llm.RealtimeSessionOptions) bool {
	return options.TurnDetectionSet || options.TurnDetection != nil
}

func googleRealtimeTurnDetectionEnabled(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	default:
		return value != nil
	}
}

func (s *googleRealtimeSession) reconnectWithVoiceTurnDetection(voice string, voiceSet bool, turnDetection bool, turnDetectionSet bool) error {
	if s == nil || s.isClosed() {
		return nil
	}
	s.mu.Lock()
	manual := !turnDetection
	voiceChanged := voiceSet && s.voice != voice
	turnDetectionChanged := turnDetectionSet && s.manualActivityDetection != manual
	if !voiceChanged && !turnDetectionChanged {
		s.mu.Unlock()
		return nil
	}
	connector := s.connector
	modelName := s.modelName
	config := googleRealtimeCloneLiveConfig(s.liveConfig)
	oldSession := s.liveSession
	connectOptions := s.currentConnectOptions()
	s.mu.Unlock()
	if connector == nil || config == nil {
		return errors.New("google realtime session option update is not implemented")
	}
	if voiceSet {
		googleRealtimeSetConfigVoice(config, voice)
	}
	if turnDetectionSet {
		if turnDetection {
			config.RealtimeInputConfig = nil
		} else {
			config.RealtimeInputConfig = &genai.RealtimeInputConfig{
				AutomaticActivityDetection: &genai.AutomaticActivityDetection{Disabled: true},
			}
		}
	}
	if oldSession != nil {
		_ = oldSession.Close()
	}
	s.finishCurrentGeneration()
	nextSession, err := googleRealtimeConnectWithRetry(s.ctx, connector, modelName, config, connectOptions)
	if err != nil {
		return googleRealtimeReconnectError(err)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = nextSession.Close()
		return nil
	}
	s.liveSession = nextSession
	s.liveConfig = config
	if voiceSet {
		s.voice = voice
	}
	if turnDetectionSet {
		s.manualActivityDetection = googleRealtimeManualActivityDetection(config.RealtimeInputConfig)
		s.suppressActivityStart = googleRealtimeNoInterruption(config.RealtimeInputConfig)
		s.inUserActivity = false
	}
	var chatCtx *llm.ChatContext
	if s.chatCtx != nil {
		chatCtx = s.chatCtx.Copy(llm.ChatContextCopyOptions{})
	}
	s.mu.Unlock()
	if err := s.replayChatContext(nextSession, chatCtx); err != nil {
		s.clearLiveSession(nextSession)
		_ = nextSession.Close()
		return err
	}
	go s.receiveLoop(nextSession)
	return nil
}

func (s *googleRealtimeSession) reconnectWithModelOptions(options googleRealtimeReconnectOptions) error {
	if s == nil || s.isClosed() {
		return nil
	}
	s.mu.Lock()
	changed := false
	if options.voiceSet && s.voice != options.voice {
		changed = true
	}
	if options.temperatureSet && (!s.temperatureSet || s.temperature != options.temperature) {
		changed = true
	}
	if options.toolBehaviorSet && googleRealtimeToolBehavior(s.toolBehavior) != googleRealtimeToolBehavior(options.toolBehavior) {
		changed = true
	}
	if !changed {
		s.mu.Unlock()
		return nil
	}
	connector := s.connector
	modelName := s.modelName
	config := googleRealtimeCloneLiveConfig(s.liveConfig)
	oldSession := s.liveSession
	tools := append([]llm.Tool(nil), s.tools...)
	connectOptions := s.currentConnectOptions()
	s.mu.Unlock()
	if connector == nil || config == nil {
		return errors.New("google realtime session option update is not implemented")
	}
	if options.voiceSet {
		googleRealtimeSetConfigVoice(config, options.voice)
	}
	if options.temperatureSet {
		googleRealtimeSetConfigTemperature(config, options.temperature)
	}
	if options.toolBehaviorSet {
		config.Tools = googleRealtimeToolsConfig(tools, options.toolBehavior)
	}
	if oldSession != nil {
		_ = oldSession.Close()
	}
	s.finishCurrentGeneration()
	nextSession, err := googleRealtimeConnectWithRetry(s.ctx, connector, modelName, config, connectOptions)
	if err != nil {
		return googleRealtimeReconnectError(err)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = nextSession.Close()
		return nil
	}
	s.liveSession = nextSession
	s.liveConfig = config
	if options.voiceSet {
		s.voice = options.voice
	}
	if options.temperatureSet {
		s.temperature = options.temperature
		s.temperatureSet = true
	}
	if options.toolBehaviorSet {
		s.toolBehavior = options.toolBehavior
	}
	var chatCtx *llm.ChatContext
	if s.chatCtx != nil {
		chatCtx = s.chatCtx.Copy(llm.ChatContextCopyOptions{})
	}
	s.mu.Unlock()
	if err := s.replayChatContext(nextSession, chatCtx); err != nil {
		s.clearLiveSession(nextSession)
		_ = nextSession.Close()
		return err
	}
	go s.receiveLoop(nextSession)
	return nil
}

func (s *googleRealtimeSession) reconnectWithTools(tools []llm.Tool) error {
	if s == nil || s.isClosed() {
		return nil
	}
	tools = append([]llm.Tool(nil), tools...)
	s.mu.Lock()
	behavior := s.toolBehavior
	nextToolsConfig := googleRealtimeToolsConfig(tools, behavior)
	var currentToolsConfig []*genai.Tool
	if s.liveConfig != nil {
		currentToolsConfig = s.liveConfig.Tools
	}
	if reflect.DeepEqual(currentToolsConfig, nextToolsConfig) {
		s.tools = tools
		s.mu.Unlock()
		return nil
	}
	connector := s.connector
	modelName := s.modelName
	config := googleRealtimeCloneLiveConfig(s.liveConfig)
	oldSession := s.liveSession
	connectOptions := s.currentConnectOptions()
	s.mu.Unlock()
	if connector == nil || config == nil {
		return errors.New("google realtime session tool update is not implemented")
	}
	config.Tools = nextToolsConfig
	if oldSession != nil {
		_ = oldSession.Close()
	}
	s.finishCurrentGeneration()
	nextSession, err := googleRealtimeConnectWithRetry(s.ctx, connector, modelName, config, connectOptions)
	if err != nil {
		return googleRealtimeReconnectError(err)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = nextSession.Close()
		return nil
	}
	s.liveSession = nextSession
	s.liveConfig = config
	s.tools = tools
	var chatCtx *llm.ChatContext
	if s.chatCtx != nil {
		chatCtx = s.chatCtx.Copy(llm.ChatContextCopyOptions{})
	}
	s.mu.Unlock()
	if err := s.replayChatContext(nextSession, chatCtx); err != nil {
		s.clearLiveSession(nextSession)
		_ = nextSession.Close()
		return err
	}
	go s.receiveLoop(nextSession)
	return nil
}

func (s *googleRealtimeSession) updateToolResponseScheduling(scheduling any) {
	if s == nil || s.isClosed() {
		return
	}
	s.mu.Lock()
	s.toolResponseScheduling = scheduling
	s.mu.Unlock()
}

func googleRealtimeCloneLiveConfig(config *genai.LiveConnectConfig) *genai.LiveConnectConfig {
	if config == nil {
		return nil
	}
	clone := *config
	if config.SpeechConfig != nil {
		speechConfig := *config.SpeechConfig
		clone.SpeechConfig = &speechConfig
		if config.SpeechConfig.VoiceConfig != nil {
			voiceConfig := *config.SpeechConfig.VoiceConfig
			clone.SpeechConfig.VoiceConfig = &voiceConfig
			if config.SpeechConfig.VoiceConfig.PrebuiltVoiceConfig != nil {
				prebuilt := *config.SpeechConfig.VoiceConfig.PrebuiltVoiceConfig
				clone.SpeechConfig.VoiceConfig.PrebuiltVoiceConfig = &prebuilt
			}
		}
	}
	return &clone
}

func googleRealtimeSetConfigVoice(config *genai.LiveConnectConfig, voice string) {
	if config.SpeechConfig == nil {
		config.SpeechConfig = &genai.SpeechConfig{}
	}
	if config.SpeechConfig.VoiceConfig == nil {
		config.SpeechConfig.VoiceConfig = &genai.VoiceConfig{}
	}
	config.SpeechConfig.VoiceConfig.PrebuiltVoiceConfig = &genai.PrebuiltVoiceConfig{VoiceName: voice}
}

func googleRealtimeSetConfigTemperature(config *genai.LiveConnectConfig, temperature float64) {
	value := float32(temperature)
	config.Temperature = &value
}

func googleRealtimeSetConfigInstructions(config *genai.LiveConnectConfig, instructions string) {
	if config == nil {
		return
	}
	config.SystemInstruction = &genai.Content{Parts: []*genai.Part{{Text: instructions}}}
}

func googleRealtimeSetConfigSessionResumption(config *genai.LiveConnectConfig, handle string) {
	if config == nil {
		return
	}
	config.SessionResumption = &genai.SessionResumptionConfig{Handle: handle}
}

func googleRealtimeToolsConfig(tools []llm.Tool, behavior any) []*genai.Tool {
	return googleToolsConfig(tools, behavior)
}

func googleRealtimeToolBehavior(value any) genai.Behavior {
	switch typed := value.(type) {
	case genai.Behavior:
		return typed
	case string:
		return genai.Behavior(typed)
	default:
		return ""
	}
}

func (s *googleRealtimeSession) GenerateReply(options llm.RealtimeGenerateReplyOptions) error {
	if s == nil || s.isClosed() {
		return nil
	}
	liveSession := s.activeLiveSession()
	if liveSession == nil {
		return nil
	}
	if !s.mutableChatContext {
		return fmt.Errorf("generate_reply is not compatible with %q", s.modelName)
	}
	s.setPendingReply(true)
	if err := s.endManualActivity(); err != nil {
		return err
	}
	turns := make([]*genai.Content, 0, 2)
	if options.InstructionsSet || options.Instructions != "" {
		turns = append(turns, &genai.Content{
			Role:  "model",
			Parts: []*genai.Part{{Text: options.Instructions}},
		})
	}
	turns = append(turns, &genai.Content{
		Role:  "user",
		Parts: []*genai.Part{{Text: "."}},
	})
	turnComplete := true
	if err := s.sendClientContentWithReconnect(liveSession, genai.LiveClientContentInput{
		Turns:        turns,
		TurnComplete: &turnComplete,
	}); err != nil {
		return err
	}
	return nil
}
func (s *googleRealtimeSession) Say(text string) error {
	if s == nil || text == "" || s.isClosed() {
		return nil
	}
	liveSession := s.activeLiveSession()
	if liveSession == nil {
		return nil
	}
	return s.sendRealtimeInputWithReconnect(liveSession, genai.LiveRealtimeInput{Text: text}, "text")
}
func (s *googleRealtimeSession) Truncate(llm.RealtimeTruncateOptions) error { return nil }
func (s *googleRealtimeSession) Interrupt() error {
	if s == nil || s.isClosed() {
		return nil
	}
	s.mu.Lock()
	if s.suppressActivityStart || !s.manualActivityDetection || s.inUserActivity {
		s.mu.Unlock()
		return nil
	}
	s.inUserActivity = true
	liveSession := s.liveSession
	s.mu.Unlock()
	if liveSession == nil {
		return nil
	}
	return s.sendRealtimeInputWithReconnect(liveSession, genai.LiveRealtimeInput{
		ActivityStart: &genai.ActivityStart{},
	}, "activity start")
}

func googleRealtimeManualActivityDetection(config *genai.RealtimeInputConfig) bool {
	return config != nil && config.AutomaticActivityDetection != nil && config.AutomaticActivityDetection.Disabled
}

func googleRealtimeNoInterruption(config *genai.RealtimeInputConfig) bool {
	return config != nil && config.ActivityHandling == genai.ActivityHandlingNoInterruption
}

func (s *googleRealtimeSession) endManualActivity() error {
	s.mu.Lock()
	if !s.manualActivityDetection || !s.inUserActivity {
		s.mu.Unlock()
		return nil
	}
	s.inUserActivity = false
	liveSession := s.liveSession
	s.mu.Unlock()
	if liveSession == nil {
		return nil
	}
	return s.sendRealtimeInputWithReconnect(liveSession, genai.LiveRealtimeInput{
		ActivityEnd: &genai.ActivityEnd{},
	}, "activity end")
}
func (s *googleRealtimeSession) EventCh() <-chan llm.RealtimeEvent { return s.eventCh }

func (s *googleRealtimeSession) receiveLoop(liveSession googleRealtimeLiveSession) {
	defer func() {
		if s != nil && s.activeLiveSession() == liveSession {
			s.finishCurrentGeneration()
		}
	}()
	for {
		if s == nil || liveSession == nil || s.isClosed() || s.activeLiveSession() != liveSession {
			return
		}
		message, err := liveSession.Receive()
		if err != nil {
			if !errors.Is(err, context.Canceled) && s.activeLiveSession() == liveSession && !s.isClosed() {
				s.reconnectActiveSession(liveSession,
					fmt.Sprintf("google realtime receive failed: %v", err),
					"failed to reconnect Google realtime after receive error: %v",
				)
			}
			return
		}
		if err := s.handleServerMessage(liveSession, message); err != nil {
			s.reconnectActiveSession(liveSession,
				fmt.Sprintf("google realtime receive failed: %v", err),
				"failed to reconnect Google realtime after receive error: %v",
			)
			return
		}
	}
}

func (s *googleRealtimeSession) reconnectActiveSession(liveSession googleRealtimeLiveSession, unavailableMessage string, reconnectMessage string) {
	if s == nil || s.isClosed() {
		return
	}
	s.mu.Lock()
	if s.liveSession != liveSession {
		s.mu.Unlock()
		return
	}
	connector := s.connector
	modelName := s.modelName
	config := googleRealtimeCloneLiveConfig(s.liveConfig)
	connectOptions := s.currentConnectOptions()
	s.mu.Unlock()
	if connector == nil || config == nil {
		s.emitEvent(llm.RealtimeEvent{
			Type:  llm.RealtimeEventTypeError,
			Error: llm.NewAPIConnectionError(unavailableMessage),
		})
		return
	}
	_ = liveSession.Close()
	s.finishCurrentGeneration()
	nextSession, err := googleRealtimeConnectWithRetry(s.ctx, connector, modelName, config, connectOptions)
	if err != nil {
		s.emitEvent(llm.RealtimeEvent{
			Type:  llm.RealtimeEventTypeError,
			Error: llm.NewAPIConnectionError(fmt.Sprintf(reconnectMessage, err) + googleRealtime1008ErrorHint(err)),
		})
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = nextSession.Close()
		return
	}
	s.liveSession = nextSession
	s.liveConfig = config
	var chatCtx *llm.ChatContext
	if s.chatCtx != nil {
		chatCtx = s.chatCtx.Copy(llm.ChatContextCopyOptions{})
	}
	s.mu.Unlock()
	if err := s.replayChatContext(nextSession, chatCtx); err != nil {
		s.clearLiveSession(nextSession)
		s.emitEvent(llm.RealtimeEvent{
			Type:  llm.RealtimeEventTypeError,
			Error: llm.NewAPIConnectionError(fmt.Sprintf("failed to replay Google realtime chat context after reconnect: %v", err)),
		})
		_ = nextSession.Close()
		return
	}
	s.emitEvent(llm.RealtimeEvent{
		Type:      llm.RealtimeEventTypeSessionReconnected,
		Reconnect: &llm.RealtimeSessionReconnectedEvent{},
	})
	go s.receiveLoop(nextSession)
}

func (s *googleRealtimeSession) currentConnectOptions() llm.APIConnectOptions {
	if s != nil && s.owner != nil {
		return s.owner.connectOptions
	}
	return llm.DefaultAPIConnectOptions()
}

func googleRealtimeReconnectError(err error) error {
	if err == nil {
		return nil
	}
	var connectionErr *llm.APIConnectionError
	if errors.As(err, &connectionErr) {
		return err
	}
	return llm.NewAPIConnectionError(fmt.Sprintf("failed to reconnect Google realtime: %v%s", err, googleRealtime1008ErrorHint(err)))
}

func (s *googleRealtimeSession) replayChatContext(liveSession googleRealtimeLiveSession, chatCtx *llm.ChatContext) error {
	if liveSession == nil || chatCtx == nil || len(chatCtx.Items) == 0 {
		return nil
	}
	turns, err := googleRealtimeChatContextTurns(chatCtx)
	if err != nil {
		return err
	}
	if len(turns) == 0 {
		return nil
	}
	turnComplete := false
	return liveSession.SendClientContent(genai.LiveClientContentInput{
		Turns:        turns,
		TurnComplete: &turnComplete,
	})
}

func (s *googleRealtimeSession) clearLiveSession(liveSession googleRealtimeLiveSession) {
	if s == nil || liveSession == nil {
		return
	}
	s.mu.Lock()
	if s.liveSession == liveSession {
		s.liveSession = nil
	}
	s.mu.Unlock()
}

func (s *googleRealtimeSession) activeLiveSession() googleRealtimeLiveSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveSession
}

func (s *googleRealtimeSession) handleServerMessage(liveSession googleRealtimeLiveSession, message *genai.LiveServerMessage) error {
	if message == nil {
		return nil
	}
	if update := message.SessionResumptionUpdate; update != nil && update.Resumable && update.NewHandle != "" {
		s.sessionResumptionHandle = update.NewHandle
		googleRealtimeSetConfigSessionResumption(s.liveConfig, update.NewHandle)
	}
	if message.ServerContent != nil {
		interruptedHandledBeforeGeneration := false
		if (s.generation == nil || s.generation.closed) && message.ServerContent.Interrupted {
			if !s.hasPendingReply() {
				s.emitEvent(llm.RealtimeEvent{Type: llm.RealtimeEventTypeSpeechStarted})
			}
			interruptedHandledBeforeGeneration = true
		}
		generationUserInitiated := false
		if s.isNewGenerationMessage(message) {
			generationUserInitiated = s.ensureGeneration()
		}
		if message.ServerContent.ModelTurn != nil {
			for _, part := range message.ServerContent.ModelTurn.Parts {
				if part == nil || part.Thought {
					continue
				}
				if part.Text != "" {
					s.sendGenerationText(part.Text)
					s.emitEvent(llm.RealtimeEvent{
						Type: llm.RealtimeEventTypeText,
						Text: part.Text,
					})
				}
				if googleRealtimeValidOutputAudioBlob(part.InlineData) {
					s.sendGenerationAudio(part.InlineData.Data)
					s.emitEvent(llm.RealtimeEvent{
						Type: llm.RealtimeEventTypeAudio,
						Data: bytes.Clone(part.InlineData.Data),
					})
				}
			}
		}
		if message.ServerContent.InputTranscription != nil && message.ServerContent.InputTranscription.Text != "" {
			text := message.ServerContent.InputTranscription.Text
			if s.inputText == "" {
				text = strings.TrimLeft(text, " \t\r\n")
			}
			s.inputText += text
			s.emitInputTranscription(false)
		}
		if message.ServerContent.OutputTranscription != nil && message.ServerContent.OutputTranscription.Text != "" {
			s.sendGenerationText(message.ServerContent.OutputTranscription.Text)
			s.emitEvent(llm.RealtimeEvent{
				Type: llm.RealtimeEventTypeText,
				Text: message.ServerContent.OutputTranscription.Text,
			})
		}
		if message.ServerContent.GenerationComplete || message.ServerContent.TurnComplete {
			s.markGenerationCompleted()
		}
		if message.ServerContent.Interrupted && !interruptedHandledBeforeGeneration && !generationUserInitiated && !s.hasPendingReply() {
			s.emitEvent(llm.RealtimeEvent{Type: llm.RealtimeEventTypeSpeechStarted})
		}
		if message.ServerContent.TurnComplete {
			s.finishCurrentGeneration()
		}
	}
	if message.ToolCall != nil {
		s.ensureGeneration()
		if err := s.handleToolCalls(message.ToolCall); err != nil {
			return err
		}
		s.finishCurrentGeneration()
	}
	if message.UsageMetadata != nil {
		s.emitUsageMetrics(message.UsageMetadata)
	}
	if message.GoAway != nil {
		s.reconnectActiveSession(liveSession,
			"google realtime received go_away",
			"failed to reconnect Google realtime after go_away: %v",
		)
	}
	return nil
}

func (s *googleRealtimeSession) markGenerationCompleted() {
	if s.generation == nil || s.generation.closed || !s.generation.completedAt.IsZero() {
		return
	}
	s.generation.completedAt = time.Now()
}

func (s *googleRealtimeSession) handleToolCalls(toolCall *genai.LiveServerToolCall) error {
	if s.generation == nil || s.generation.closed || toolCall == nil {
		return nil
	}
	defer func() {
		_ = recover()
	}()
	for _, functionCall := range toolCall.FunctionCalls {
		if functionCall == nil {
			continue
		}
		arguments, err := json.Marshal(functionCall.Args)
		if err != nil {
			return fmt.Errorf("google realtime tool call args: %w", err)
		}
		callID := functionCall.ID
		if callID == "" {
			callID = cavosmath.ShortUUID("fnc-call-")
		}
		select {
		case s.generation.functionCh <- &llm.FunctionCall{
			CallID:    callID,
			Name:      functionCall.Name,
			Arguments: string(arguments),
		}:
		case <-s.doneCh():
			return nil
		}
	}
	return nil
}

func (s *googleRealtimeSession) isNewGenerationMessage(message *genai.LiveServerMessage) bool {
	if message.ToolCall != nil {
		return true
	}
	if message.ServerContent == nil {
		return false
	}
	content := message.ServerContent
	if content.ModelTurn != nil {
		return true
	}
	if content.OutputTranscription != nil && content.OutputTranscription.Text != "" {
		return true
	}
	return content.InputTranscription != nil && content.InputTranscription.Text != ""
}

func (s *googleRealtimeSession) ensureGeneration() bool {
	if s.generation != nil && !s.generation.closed {
		return false
	}
	s.responseSeq++
	responseID := fmt.Sprintf("GR_%d", s.responseSeq)
	generation := &googleRealtimeGeneration{
		responseID:   responseID,
		messageCh:    make(chan llm.MessageGeneration, 1),
		functionCh:   make(chan *llm.FunctionCall, 16),
		textCh:       make(chan string, 16),
		audioCh:      make(chan *model.AudioFrame, 16),
		modalitiesCh: make(chan []string, 1),
		createdAt:    time.Now(),
	}
	modalities := []string{"text"}
	if s.audioOutput {
		modalities = []string{"audio", "text"}
	} else {
		close(generation.audioCh)
		generation.audioChClosed = true
	}
	generation.modalitiesCh <- modalities
	generation.messageCh <- llm.MessageGeneration{
		MessageID:    responseID,
		TextCh:       generation.textCh,
		AudioCh:      generation.audioCh,
		ModalitiesCh: generation.modalitiesCh,
	}
	s.generation = generation
	userInitiated := s.consumePendingReply()
	if !userInitiated {
		s.emitEvent(llm.RealtimeEvent{Type: llm.RealtimeEventTypeSpeechStarted})
	}
	s.emitEvent(llm.RealtimeEvent{
		Type: llm.RealtimeEventTypeGenerationCreated,
		Generation: &llm.GenerationCreatedEvent{
			MessageCh:     generation.messageCh,
			FunctionCh:    generation.functionCh,
			ResponseID:    responseID,
			UserInitiated: userInitiated,
		},
	})
	return userInitiated
}

func (s *googleRealtimeSession) setPendingReply(pending bool) {
	s.mu.Lock()
	s.pendingReply = pending
	if pending {
		s.pendingReplyAt = time.Now()
	} else {
		s.pendingReplyAt = time.Time{}
	}
	s.mu.Unlock()
}

func (s *googleRealtimeSession) consumePendingReply() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingReplyExpiredLocked() {
		return false
	}
	pending := s.pendingReply
	s.pendingReply = false
	s.pendingReplyAt = time.Time{}
	return pending
}

func (s *googleRealtimeSession) hasPendingReply() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingReplyExpiredLocked() {
		return false
	}
	return s.pendingReply
}

func (s *googleRealtimeSession) pendingReplyExpiredLocked() bool {
	if !s.pendingReply || s.pendingReplyAt.IsZero() || time.Since(s.pendingReplyAt) < googleRealtimeGenerateReplyTimeout {
		return false
	}
	s.pendingReply = false
	s.pendingReplyAt = time.Time{}
	return true
}

func (s *googleRealtimeSession) sendGenerationText(text string) {
	if s.generation == nil || s.generation.closed || text == "" {
		return
	}
	defer func() {
		_ = recover()
	}()
	s.generation.outputText += text
	select {
	case s.generation.textCh <- text:
	case <-s.doneCh():
	}
}

func (s *googleRealtimeSession) sendGenerationAudio(data []byte) {
	if s.generation == nil || s.generation.closed || s.generation.audioChClosed || !googleRealtimeValidOutputAudioData(data) {
		return
	}
	defer func() {
		_ = recover()
	}()
	if s.generation.firstTokenAt.IsZero() {
		s.generation.firstTokenAt = time.Now()
	}
	frame := &model.AudioFrame{
		Data:              bytes.Clone(data),
		SampleRate:        googleRealtimeOutputSampleRate,
		NumChannels:       googleRealtimeOutputChannels,
		SamplesPerChannel: uint32(len(data) / (2 * googleRealtimeOutputChannels)),
	}
	select {
	case s.generation.audioCh <- frame:
	case <-s.doneCh():
	}
}

func (s *googleRealtimeSession) doneCh() <-chan struct{} {
	if s == nil || s.ctx == nil {
		return nil
	}
	return s.ctx.Done()
}

func googleRealtimeValidOutputAudioData(data []byte) bool {
	return len(data) > 0 && len(data)%(2*googleRealtimeOutputChannels) == 0
}

func googleRealtimeValidOutputAudioBlob(blob *genai.Blob) bool {
	return blob != nil && googleRealtimeValidOutputAudioData(blob.Data)
}

func (s *googleRealtimeSession) commitCompletedTranscripts() {
	if s.chatCtx == nil {
		s.chatCtx = llm.EmptyChatContext()
	}
	if s.inputText != "" {
		s.chatCtx.AddMessage(llm.ChatMessageArgs{
			ID:   s.currentInputID(),
			Role: llm.ChatRoleUser,
			Text: s.inputText,
		})
		s.inputID = ""
		s.inputText = ""
	}
	if s.generation != nil && s.generation.outputText != "" {
		s.chatCtx.AddMessage(llm.ChatMessageArgs{
			ID:   s.generation.responseID,
			Role: llm.ChatRoleAssistant,
			Text: s.generation.outputText,
		})
	}
}

func (s *googleRealtimeSession) finishCurrentGeneration() {
	if s.generation == nil || s.generation.closed {
		return
	}
	s.emitEvent(llm.RealtimeEvent{
		Type:          llm.RealtimeEventTypeSpeechStopped,
		SpeechStopped: &llm.InputSpeechStoppedEvent{UserTranscriptionEnabled: false},
	})
	if s.inputText != "" {
		s.emitInputTranscription(true)
	}
	s.commitCompletedTranscripts()
	s.closeGeneration()
}

func (s *googleRealtimeSession) closeGeneration() {
	if s.generation == nil || s.generation.closed {
		return
	}
	defer func() {
		_ = recover()
	}()
	s.generation.closed = true
	if !s.outputAudioTranscription {
		select {
		case s.generation.textCh <- "":
		default:
		}
	}
	close(s.generation.textCh)
	if !s.generation.audioChClosed {
		close(s.generation.audioCh)
		s.generation.audioChClosed = true
	}
	close(s.generation.modalitiesCh)
	close(s.generation.messageCh)
	close(s.generation.functionCh)
}

func (s *googleRealtimeSession) emitUsageMetrics(usage *genai.UsageMetadata) {
	if s.generation == nil || usage == nil {
		return
	}
	now := time.Now()
	durationEnd := now
	if !s.generation.completedAt.IsZero() {
		durationEnd = s.generation.completedAt
	}
	duration := durationEnd.Sub(s.generation.createdAt).Seconds()
	ttft := -1.0
	if !s.generation.firstTokenAt.IsZero() {
		ttft = s.generation.firstTokenAt.Sub(s.generation.createdAt).Seconds()
	}
	tokensPerSecond := 0.0
	if duration > 0 {
		tokensPerSecond = float64(usage.ResponseTokenCount) / duration
	}
	s.emitEvent(llm.RealtimeEvent{
		Type: llm.RealtimeEventTypeMetricsCollected,
		Metrics: &telemetry.RealtimeModelMetrics{
			RequestID:       s.generation.responseID,
			Timestamp:       s.generation.createdAt,
			Duration:        duration,
			TTFT:            ttft,
			Cancelled:       false,
			InputTokens:     int(usage.PromptTokenCount),
			OutputTokens:    int(usage.ResponseTokenCount),
			TotalTokens:     int(usage.TotalTokenCount),
			TokensPerSecond: tokensPerSecond,
			InputTokenDetails: telemetry.InputTokenDetails{
				AudioTokens:         googleRealtimeModalityTokens(usage.PromptTokensDetails, genai.MediaModalityAudio),
				TextTokens:          googleRealtimeModalityTokens(usage.PromptTokensDetails, genai.MediaModalityText),
				ImageTokens:         googleRealtimeModalityTokens(usage.PromptTokensDetails, genai.MediaModalityImage),
				CachedTokens:        googleRealtimeTokenCountTotal(usage.CacheTokensDetails),
				CachedTokensDetails: googleRealtimeCachedTokenDetails(usage.CacheTokensDetails),
			},
			OutputTokenDetails: telemetry.OutputTokenDetails{
				AudioTokens: googleRealtimeModalityTokens(usage.ResponseTokensDetails, genai.MediaModalityAudio),
				TextTokens:  googleRealtimeModalityTokens(usage.ResponseTokensDetails, genai.MediaModalityText),
				ImageTokens: googleRealtimeModalityTokens(usage.ResponseTokensDetails, genai.MediaModalityImage),
			},
			Metadata: &telemetry.Metadata{ModelName: s.modelName, ModelProvider: s.provider},
		},
	})
}

func googleRealtimeModalityTokens(details []*genai.ModalityTokenCount, modality genai.MediaModality) int {
	total := 0
	for _, detail := range details {
		if detail == nil || detail.Modality != modality {
			continue
		}
		total += int(detail.TokenCount)
	}
	return total
}

func googleRealtimeTokenCountTotal(details []*genai.ModalityTokenCount) int {
	total := 0
	for _, detail := range details {
		if detail == nil {
			continue
		}
		total += int(detail.TokenCount)
	}
	return total
}

func googleRealtimeCachedTokenDetails(details []*genai.ModalityTokenCount) *telemetry.CachedTokenDetails {
	return &telemetry.CachedTokenDetails{
		AudioTokens: googleRealtimeModalityTokens(details, genai.MediaModalityAudio),
		TextTokens:  googleRealtimeModalityTokens(details, genai.MediaModalityText),
		ImageTokens: googleRealtimeModalityTokens(details, genai.MediaModalityImage),
	}
}

func (s *googleRealtimeSession) emitEvent(event llm.RealtimeEvent) {
	if s == nil || s.isClosed() {
		return
	}
	defer func() {
		_ = recover()
	}()
	select {
	case s.eventCh <- event:
	case <-s.ctx.Done():
	}
}

func (s *googleRealtimeSession) emitInputTranscription(final bool) {
	itemID := s.currentInputID()
	s.emitEvent(llm.RealtimeEvent{
		Type: llm.RealtimeEventTypeInputAudioTranscriptionCompleted,
		InputTranscription: &llm.InputTranscriptionCompleted{
			ItemID:     itemID,
			Transcript: s.inputText,
			IsFinal:    final,
		},
	})
}

func (s *googleRealtimeSession) currentInputID() string {
	if s.inputID == "" {
		s.inputSeq++
		s.inputID = fmt.Sprintf("GI_%d", s.inputSeq)
	}
	return s.inputID
}

func (s *googleRealtimeSession) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		if s.owner != nil {
			s.owner.unregisterSession(s)
		}
		s.mu.Lock()
		liveSession := s.liveSession
		s.liveSession = nil
		s.mu.Unlock()
		s.finishCurrentGeneration()
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		if s.cancel != nil {
			s.cancel()
		}
		close(s.eventCh)
		if liveSession != nil {
			_ = liveSession.Close()
		}
	})
	return nil
}

func (s *googleRealtimeSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *googleRealtimeSession) PushAudio(frame *model.AudioFrame) error {
	if s == nil || s.liveSession == nil || frame == nil || len(frame.Data) == 0 || s.isClosed() {
		return nil
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.inputAudio == nil {
		s.inputAudio = &googleRealtimeInputAudioNormalizer{}
	}
	resampled, err := s.inputAudio.Normalize(frame)
	if err != nil {
		return err
	}
	if resampled == nil || len(resampled.Data) == 0 {
		return nil
	}
	s.mu.Lock()
	if s.closed || s.liveSession == nil {
		s.mu.Unlock()
		return nil
	}
	liveSession := s.liveSession
	chunks := s.audioStream.Write(resampled.Data)
	s.mu.Unlock()
	for _, chunk := range chunks {
		if err := s.sendRealtimeInputWithReconnect(liveSession, genai.LiveRealtimeInput{
			Audio: &genai.Blob{
				Data:     chunk.Data,
				MIMEType: "audio/pcm;rate=16000",
			},
		}, "audio"); err != nil {
			return err
		}
	}
	return nil
}

type googleRealtimeInputAudioNormalizer struct {
	inputRate     uint32
	inputChannels uint32
	inputSamples  uint64
	outputSamples uint64
	lastSample    int16
	hasTail       bool
}

func (n *googleRealtimeInputAudioNormalizer) Normalize(frame *model.AudioFrame) (*model.AudioFrame, error) {
	if frame == nil {
		return nil, nil
	}
	if frame.SampleRate == googleRealtimeInputSampleRate && frame.NumChannels == googleRealtimeInputChannels {
		n.reset()
		return frame, nil
	}
	if frame.SampleRate == 0 {
		return nil, fmt.Errorf("cannot resample audio with zero sample rate")
	}
	if frame.NumChannels == 0 {
		return nil, fmt.Errorf("cannot downmix audio with zero channels")
	}
	if len(frame.Data)%2 != 0 {
		return nil, fmt.Errorf("cannot resample non-16-bit PCM audio")
	}
	expectedBytes := int(frame.SamplesPerChannel * frame.NumChannels * 2)
	if len(frame.Data) < expectedBytes {
		return nil, fmt.Errorf("audio frame data is shorter than declared sample count")
	}
	if n.inputRate != frame.SampleRate || n.inputChannels != frame.NumChannels {
		n.inputRate = frame.SampleRate
		n.inputChannels = frame.NumChannels
		n.inputSamples = 0
		n.outputSamples = 0
		n.lastSample = 0
		n.hasTail = false
	}
	if frame.SamplesPerChannel == 0 {
		return nil, nil
	}

	prevInputSamples := n.inputSamples
	nextInputSamples := prevInputSamples + uint64(frame.SamplesPerChannel)
	prevOutputSamples := n.outputSamples
	nextOutputSamples := nextInputSamples * uint64(googleRealtimeInputSampleRate) / uint64(frame.SampleRate)
	outSamples := uint32(nextOutputSamples - prevOutputSamples)
	out := make([]byte, int(outSamples*googleRealtimeInputChannels*2))
	channels := int(frame.NumChannels)
	previousSample := n.lastSample
	hasPrevious := n.hasTail
	for outIdx := uint32(0); outIdx < outSamples; outIdx++ {
		srcPos := (prevOutputSamples + uint64(outIdx)) * uint64(frame.SampleRate)
		srcGlobalIdx := srcPos / uint64(googleRealtimeInputSampleRate)
		frac := srcPos % uint64(googleRealtimeInputSampleRate)
		sample := googleRealtimeInterpolatedInputSample(frame, srcGlobalIdx, frac, uint64(googleRealtimeInputSampleRate), prevInputSamples, frame.SamplesPerChannel, channels, previousSample, hasPrevious)
		binary.LittleEndian.PutUint16(out[int(outIdx)*2:int(outIdx)*2+2], uint16(sample))
	}
	n.inputSamples = nextInputSamples
	n.outputSamples = nextOutputSamples
	n.lastSample = googleRealtimeInputSample(frame, uint64(frame.SamplesPerChannel-1), frame.SamplesPerChannel, channels)
	n.hasTail = nextInputSamples*uint64(googleRealtimeInputSampleRate)%uint64(frame.SampleRate) > 0

	return &model.AudioFrame{
		Data:              out,
		SampleRate:        googleRealtimeInputSampleRate,
		NumChannels:       googleRealtimeInputChannels,
		SamplesPerChannel: uint32(outSamples),
		ParticipantID:     frame.ParticipantID,
	}, nil
}

func googleRealtimeInputSample(frame *model.AudioFrame, sampleIndex uint64, samplesPerChannel uint32, channelCount int) int16 {
	if sampleIndex >= uint64(samplesPerChannel) {
		sampleIndex = uint64(samplesPerChannel - 1)
	}
	var sum int32
	for ch := 0; ch < channelCount; ch++ {
		offset := (int(sampleIndex)*channelCount + ch) * 2
		sum += int32(int16(binary.LittleEndian.Uint16(frame.Data[offset : offset+2])))
	}
	return int16(sum / int32(channelCount))
}

func googleRealtimeInterpolatedInputSample(frame *model.AudioFrame, sampleIndex uint64, frac uint64, denom uint64, frameStart uint64, samplesPerChannel uint32, channelCount int, previousSample int16, hasPrevious bool) int16 {
	current := googleRealtimeInputSampleAt(frame, sampleIndex, frameStart, samplesPerChannel, channelCount, previousSample, hasPrevious)
	if frac == 0 || denom == 0 {
		return current
	}
	next := googleRealtimeInputSampleAt(frame, sampleIndex+1, frameStart, samplesPerChannel, channelCount, current, true)
	return int16(int64(current) + (int64(next)-int64(current))*int64(frac)/int64(denom))
}

func googleRealtimeInputSampleAt(frame *model.AudioFrame, sampleIndex uint64, frameStart uint64, samplesPerChannel uint32, channelCount int, previousSample int16, hasPrevious bool) int16 {
	if sampleIndex < frameStart {
		if hasPrevious {
			return previousSample
		}
		return googleRealtimeInputSample(frame, 0, samplesPerChannel, channelCount)
	}
	return googleRealtimeInputSample(frame, sampleIndex-frameStart, samplesPerChannel, channelCount)
}

func (n *googleRealtimeInputAudioNormalizer) reset() {
	n.inputRate = 0
	n.inputChannels = 0
	n.inputSamples = 0
	n.outputSamples = 0
	n.lastSample = 0
	n.hasTail = false
}

func (s *googleRealtimeSession) PushVideo(frame *images.VideoFrame) error {
	if s == nil || frame == nil || s.isClosed() {
		return nil
	}
	data, err := images.Encode(frame, s.imageEncodeOptions)
	if err != nil {
		return err
	}
	liveSession := s.activeLiveSession()
	if liveSession == nil {
		return nil
	}
	return s.sendRealtimeInputWithReconnect(liveSession, genai.LiveRealtimeInput{
		Video: &genai.Blob{
			Data:     data,
			MIMEType: "image/jpeg",
		},
	}, "video")
}

func (s *googleRealtimeSession) sendRealtimeInputWithReconnect(liveSession googleRealtimeLiveSession, input genai.LiveRealtimeInput, label string) error {
	if liveSession == nil {
		return nil
	}
	if err := liveSession.SendRealtimeInput(input); err != nil {
		s.reconnectActiveSession(liveSession,
			fmt.Sprintf("google realtime %s send failed: %v", label, err),
			fmt.Sprintf("failed to reconnect Google realtime after %s send error: %%v", label),
		)
		return err
	}
	return nil
}

func (s *googleRealtimeSession) sendClientContentWithReconnect(liveSession googleRealtimeLiveSession, input genai.LiveClientContentInput) error {
	if liveSession == nil {
		return nil
	}
	if err := liveSession.SendClientContent(input); err != nil {
		s.reconnectActiveSession(liveSession,
			fmt.Sprintf("google realtime client content send failed: %v", err),
			"failed to reconnect Google realtime after client content send error: %v",
		)
		return err
	}
	return nil
}

func (s *googleRealtimeSession) sendToolResponseWithReconnect(liveSession googleRealtimeLiveSession, input genai.LiveToolResponseInput) error {
	if liveSession == nil {
		return nil
	}
	if err := liveSession.SendToolResponse(input); err != nil {
		s.reconnectActiveSession(liveSession,
			fmt.Sprintf("google realtime tool response send failed: %v", err),
			"failed to reconnect Google realtime after tool response send error: %v",
		)
		return err
	}
	return nil
}

func (s *googleRealtimeSession) CommitAudio() error { return nil }
func (s *googleRealtimeSession) ClearAudio() error  { return nil }

var _ llm.RealtimeModel = (*RealtimeModel)(nil)
var _ llm.RealtimeSession = (*googleRealtimeSession)(nil)
