package ultravox

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	coreaudio "github.com/cavos-io/rtp-agent/core/audio"
	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"github.com/cavos-io/rtp-agent/library/utils/images"
	"github.com/gorilla/websocket"
)

const (
	defaultRealtimeBaseURL          = "https://api.ultravox.ai/api"
	defaultRealtimeModel            = "fixie-ai/ultravox"
	defaultRealtimeVoice            = "Mark"
	defaultRealtimeSystemPrompt     = "You are a helpful assistant."
	defaultRealtimeInputSampleRate  = 16000
	defaultRealtimeOutputSampleRate = 24000
	defaultRealtimeOutputMedium     = "voice"
	defaultRealtimeFirstSpeaker     = "FIRST_SPEAKER_USER"
	ultravoxRealtimeInputChannels   = 1
	ultravoxGenerateReplyTimeout    = 5 * time.Second
	ultravoxClientBufferSizeMs      = 30000
	ultravoxClientEventQueueSize    = 2048
	ultravoxRealtimeEventQueueSize  = 2048
	ultravoxOutboundQueueSize       = 2048
	ultravoxFunctionCallQueueSize   = 2048
	ultravoxTextDeltaQueueSize      = 2048
	ultravoxOutputAudioQueueSize    = 2048
)

var ultravoxRealtimeMonotonicStart = time.Now()
var ultravoxRealtimeAutoStartDefault = true
var ultravoxRealtimeGenerateReplyQueuedForTest func(*realtimeSession)

type RealtimeModel struct {
	apiKey              string
	model               string
	voice               string
	baseURL             string
	systemPrompt        string
	outputMedium        string
	audioOutput         bool
	inputSampleRate     int
	outputSampleRate    int
	temperature         float64
	temperatureSet      bool
	languageHint        string
	languageHintSet     bool
	maxDuration         string
	maxDurationSet      bool
	timeExceededMessage string
	timeExceededSet     bool
	enableGreeting      bool
	enableGreetingSet   bool
	firstSpeaker        string
	firstSpeakerSet     bool
	dialWebsocket       ultravoxRealtimeWebsocketDialer
	autoStart           bool
	sessionsMu          sync.Mutex
	sessions            map[*realtimeSession]struct{}
}

type RealtimeOption func(*RealtimeModel)
type RealtimeUpdateOption func(*realtimeUpdateOptions)

type realtimeUpdateOptions struct {
	outputMedium *string
}

func NewRealtimeModel(apiKey string, opts ...RealtimeOption) (*RealtimeModel, error) {
	if apiKey == "" {
		apiKey = os.Getenv("ULTRAVOX_API_KEY")
	}
	if apiKey == "" {
		return nil, ultravoxRealtimeMissingAPIKeyError{}
	}
	model := &RealtimeModel{
		apiKey:           apiKey,
		model:            defaultRealtimeModel,
		voice:            defaultRealtimeVoice,
		baseURL:          defaultRealtimeBaseURL,
		systemPrompt:     defaultRealtimeSystemPrompt,
		outputMedium:     defaultRealtimeOutputMedium,
		inputSampleRate:  defaultRealtimeInputSampleRate,
		outputSampleRate: defaultRealtimeOutputSampleRate,
		firstSpeaker:     defaultRealtimeFirstSpeaker,
		firstSpeakerSet:  true,
		dialWebsocket:    defaultUltravoxRealtimeWebsocketDialer,
		autoStart:        ultravoxRealtimeAutoStartDefault,
	}
	for _, opt := range opts {
		opt(model)
	}
	model.audioOutput = model.outputMedium == "voice"
	return model, nil
}

type ultravoxRealtimeMissingAPIKeyError struct{}

func (ultravoxRealtimeMissingAPIKeyError) Error() string {
	return "Ultravox API key is required. Provide it via api_key parameter or ULTRAVOX_API_KEY environment variable."
}

func WithRealtimeModel(model string) RealtimeOption {
	return func(m *RealtimeModel) {
		m.model = model
	}
}

func WithRealtimeVoice(voice string) RealtimeOption {
	return func(m *RealtimeModel) {
		m.voice = voice
	}
}

func WithRealtimeBaseURL(baseURL string) RealtimeOption {
	return func(m *RealtimeModel) {
		if baseURL != "" {
			m.baseURL = strings.TrimRight(baseURL, "/")
		}
	}
}

func WithRealtimeSystemPrompt(prompt string) RealtimeOption {
	return func(m *RealtimeModel) {
		m.systemPrompt = prompt
	}
}

func WithRealtimeOutputMedium(outputMedium string) RealtimeOption {
	return func(m *RealtimeModel) {
		m.outputMedium = outputMedium
	}
}

func WithRealtimeInputSampleRate(sampleRate int) RealtimeOption {
	return func(m *RealtimeModel) {
		m.inputSampleRate = sampleRate
	}
}

func WithRealtimeOutputSampleRate(sampleRate int) RealtimeOption {
	return func(m *RealtimeModel) {
		m.outputSampleRate = sampleRate
	}
}

func WithRealtimeTemperature(temperature float64) RealtimeOption {
	return func(m *RealtimeModel) {
		m.temperature = temperature
		m.temperatureSet = true
	}
}

func WithRealtimeLanguageHint(languageHint string) RealtimeOption {
	return func(m *RealtimeModel) {
		m.languageHint = languageHint
		m.languageHintSet = true
	}
}

func WithRealtimeMaxDuration(maxDuration string) RealtimeOption {
	return func(m *RealtimeModel) {
		m.maxDuration = maxDuration
		m.maxDurationSet = true
	}
}

func WithRealtimeTimeExceededMessage(message string) RealtimeOption {
	return func(m *RealtimeModel) {
		m.timeExceededMessage = message
		m.timeExceededSet = true
	}
}

func WithRealtimeEnableGreetingPrompt(enable bool) RealtimeOption {
	return func(m *RealtimeModel) {
		m.enableGreeting = enable
		m.enableGreetingSet = true
	}
}

func WithRealtimeFirstSpeaker(firstSpeaker string) RealtimeOption {
	return func(m *RealtimeModel) {
		m.firstSpeaker = firstSpeaker
		m.firstSpeakerSet = true
	}
}

func WithRealtimeUpdateOutputMedium(outputMedium string) RealtimeUpdateOption {
	return func(opts *realtimeUpdateOptions) {
		opts.outputMedium = &outputMedium
	}
}

func (m *RealtimeModel) Label() string { return "ultravox-" + m.model }
func (m *RealtimeModel) Model() string { return m.model }
func (m *RealtimeModel) Provider() string {
	return "Ultravox"
}
func (m *RealtimeModel) APIKey() string               { return m.apiKey }
func (m *RealtimeModel) Voice() string                { return m.voice }
func (m *RealtimeModel) BaseURL() string              { return m.baseURL }
func (m *RealtimeModel) SystemPrompt() string         { return m.systemPrompt }
func (m *RealtimeModel) OutputMedium() string         { return m.outputMedium }
func (m *RealtimeModel) InputSampleRate() int         { return m.inputSampleRate }
func (m *RealtimeModel) OutputSampleRate() int        { return m.outputSampleRate }
func (m *RealtimeModel) Temperature() (float64, bool) { return m.temperature, m.temperatureSet }
func (m *RealtimeModel) LanguageHint() (string, bool) { return m.languageHint, m.languageHintSet }
func (m *RealtimeModel) MaxDuration() (string, bool)  { return m.maxDuration, m.maxDurationSet }
func (m *RealtimeModel) TimeExceededMessage() (string, bool) {
	return m.timeExceededMessage, m.timeExceededSet
}
func (m *RealtimeModel) EnableGreetingPrompt() (bool, bool) {
	return m.enableGreeting, m.enableGreetingSet
}
func (m *RealtimeModel) FirstSpeaker() (string, bool) { return m.firstSpeaker, m.firstSpeakerSet }

func (m *RealtimeModel) Capabilities() llm.RealtimeCapabilities {
	return llm.RealtimeCapabilities{
		MessageTruncation:       true,
		TurnDetection:           true,
		UserTranscription:       true,
		AutoToolReplyGeneration: true,
		AudioOutput:             m.audioOutput,
		ManualFunctionCalls:     false,
		PerResponseToolChoice:   false,
	}
}

func (m *RealtimeModel) UpdateOptions(opts ...RealtimeUpdateOption) {
	var update realtimeUpdateOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&update)
		}
	}
	if update.outputMedium != nil {
		m.outputMedium = *update.outputMedium
		sessions := m.realtimeSessions()
		for _, session := range sessions {
			if err := session.updateOptions(llm.RealtimeSessionOptions{
				OutputMedium:    *update.outputMedium,
				OutputMediumSet: true,
			}, true); err != nil {
				return
			}
		}
		m.audioOutput = m.outputMedium == "voice"
	}
}

func (m *RealtimeModel) Session() (llm.RealtimeSession, error) {
	runtimeInputSampleRate := ultravoxRealtimeRuntimeSampleRate(m.inputSampleRate)
	audioChunkSamples := runtimeInputSampleRate / 10
	if audioChunkSamples == 0 {
		audioChunkSamples = 1
	}
	eventStream := newUltravoxRealtimeEventStream(ultravoxRealtimeEventQueueSize)
	session := &realtimeSession{
		eventCh:               eventStream.Chan(),
		eventStream:           eventStream,
		audioCh:               make(chan []byte, 256),
		clientEventCh:         make(chan map[string]any, ultravoxClientEventQueueSize),
		outboundCh:            make(chan ultravoxRealtimeOutboundMessage, ultravoxOutboundQueueSize),
		model:                 m,
		inputSampleRate:       m.inputSampleRate,
		outputSampleRate:      m.outputSampleRate,
		outputMedium:          m.outputMedium,
		audioOutput:           m.outputMedium == "voice",
		systemPrompt:          m.systemPrompt,
		generateReplyTimeout:  ultravoxGenerateReplyTimeout,
		recoverableErrorDelay: time.Second,
		audioStream:           coreaudio.NewAudioByteStream(runtimeInputSampleRate, ultravoxRealtimeInputChannels, audioChunkSamples),
		toolNames:             make(map[string]struct{}),
		toolResults:           make(map[string]struct{}),
		contextItems:          make(map[string]struct{}),
		chatCtx:               llm.NewChatContext(),
	}
	m.registerRealtimeSession(session)
	if m.autoStart {
		session.startRealtimeMainTask(http.DefaultClient)
	}
	return session, nil
}

func (m *RealtimeModel) Close() error { return nil }

func ultravoxRealtimeRuntimeSampleRate(sampleRate int) uint32 {
	if sampleRate <= 0 {
		return 1
	}
	return uint32(sampleRate)
}

func (s *realtimeSession) startRealtimeMainTask(client ultravoxRealtimeHTTPDoer) {
	if client == nil {
		client = http.DefaultClient
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		cancel()
		return
	}
	s.runCancel = cancel
	s.runDone = make(chan struct{})
	runDone := s.runDone
	s.mu.Unlock()

	go func() {
		defer close(runDone)
		_ = s.runRealtimeRestartLoop(ctx, client)
	}()
}

func (m *RealtimeModel) registerRealtimeSession(session *realtimeSession) {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	if m.sessions == nil {
		m.sessions = make(map[*realtimeSession]struct{})
	}
	m.sessions[session] = struct{}{}
}

func (m *RealtimeModel) unregisterRealtimeSession(session *realtimeSession) {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	delete(m.sessions, session)
}

func (m *RealtimeModel) realtimeSessions() []*realtimeSession {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	sessions := make([]*realtimeSession, 0, len(m.sessions))
	for session := range m.sessions {
		sessions = append(sessions, session)
	}
	return sessions
}

type ultravoxRealtimeGeneration struct {
	messageCh   chan llm.MessageGeneration
	functionCh  chan *llm.FunctionCall
	functionSt  *ultravoxRealtimeFunctionStream
	textCh      chan string
	textStream  *ultravoxRealtimeTextStream
	audioCh     chan *model.AudioFrame
	audioStream *ultravoxRealtimeAudioFrameStream
	outputText  strings.Builder
	responseID  string
	createdAt   time.Time
	firstToken  time.Time
	done        bool
}

type ultravoxRealtimeFunctionStream struct {
	out     chan *llm.FunctionCall
	wake    chan struct{}
	closeCh chan struct{}
	mu      sync.Mutex
	queue   []*llm.FunctionCall
	closed  bool
}

func newUltravoxRealtimeFunctionStream(size int) *ultravoxRealtimeFunctionStream {
	stream := &ultravoxRealtimeFunctionStream{
		out:     make(chan *llm.FunctionCall, size),
		wake:    make(chan struct{}, 1),
		closeCh: make(chan struct{}),
	}
	go stream.run()
	return stream
}

func (s *ultravoxRealtimeFunctionStream) Chan() chan *llm.FunctionCall {
	if s == nil {
		return nil
	}
	return s.out
}

func (s *ultravoxRealtimeFunctionStream) Send(call *llm.FunctionCall) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	select {
	case s.out <- call:
		return true
	default:
	}
	s.queue = append(s.queue, call)
	s.notifyLocked()
	return true
}

func (s *ultravoxRealtimeFunctionStream) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.closeCh)
	s.notifyLocked()
	s.mu.Unlock()
}

func (s *ultravoxRealtimeFunctionStream) notifyLocked() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *ultravoxRealtimeFunctionStream) run() {
	defer close(s.out)
	for {
		s.mu.Lock()
		for len(s.queue) == 0 && !s.closed {
			s.mu.Unlock()
			select {
			case <-s.wake:
			case <-s.closeCh:
			}
			s.mu.Lock()
		}
		if s.closed && len(s.queue) == 0 {
			s.mu.Unlock()
			return
		}
		call := s.queue[0]
		s.queue[0] = nil
		s.queue = s.queue[1:]
		s.mu.Unlock()

		s.out <- call
	}
}

type ultravoxRealtimeTextStream struct {
	out     chan string
	wake    chan struct{}
	closeCh chan struct{}
	mu      sync.Mutex
	queue   []string
	closed  bool
}

func newUltravoxRealtimeTextStream(size int) *ultravoxRealtimeTextStream {
	stream := &ultravoxRealtimeTextStream{
		out:     make(chan string, size),
		wake:    make(chan struct{}, 1),
		closeCh: make(chan struct{}),
	}
	go stream.run()
	return stream
}

func (s *ultravoxRealtimeTextStream) Chan() chan string {
	if s == nil {
		return nil
	}
	return s.out
}

func (s *ultravoxRealtimeTextStream) Send(text string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	select {
	case s.out <- text:
		return true
	default:
	}
	s.queue = append(s.queue, text)
	s.notifyLocked()
	return true
}

func (s *ultravoxRealtimeTextStream) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.closeCh)
	s.notifyLocked()
	s.mu.Unlock()
}

func (s *ultravoxRealtimeTextStream) notifyLocked() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *ultravoxRealtimeTextStream) run() {
	defer close(s.out)
	for {
		s.mu.Lock()
		for len(s.queue) == 0 && !s.closed {
			s.mu.Unlock()
			select {
			case <-s.wake:
			case <-s.closeCh:
			}
			s.mu.Lock()
		}
		if s.closed && len(s.queue) == 0 {
			s.mu.Unlock()
			return
		}
		text := s.queue[0]
		s.queue[0] = ""
		s.queue = s.queue[1:]
		s.mu.Unlock()

		s.out <- text
	}
}

type ultravoxRealtimeAudioFrameStream struct {
	out     chan *model.AudioFrame
	wake    chan struct{}
	closeCh chan struct{}
	mu      sync.Mutex
	queue   []*model.AudioFrame
	closed  bool
}

func newUltravoxRealtimeAudioFrameStream(size int) *ultravoxRealtimeAudioFrameStream {
	stream := &ultravoxRealtimeAudioFrameStream{
		out:     make(chan *model.AudioFrame, size),
		wake:    make(chan struct{}, 1),
		closeCh: make(chan struct{}),
	}
	go stream.run()
	return stream
}

func (s *ultravoxRealtimeAudioFrameStream) Chan() chan *model.AudioFrame {
	if s == nil {
		return nil
	}
	return s.out
}

func (s *ultravoxRealtimeAudioFrameStream) Send(frame *model.AudioFrame) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	select {
	case s.out <- frame:
		return true
	default:
	}
	s.queue = append(s.queue, frame)
	s.notifyLocked()
	return true
}

func (s *ultravoxRealtimeAudioFrameStream) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.closeCh)
	s.notifyLocked()
	s.mu.Unlock()
}

func (s *ultravoxRealtimeAudioFrameStream) notifyLocked() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *ultravoxRealtimeAudioFrameStream) run() {
	defer close(s.out)
	for {
		s.mu.Lock()
		for len(s.queue) == 0 && !s.closed {
			s.mu.Unlock()
			select {
			case <-s.wake:
			case <-s.closeCh:
			}
			s.mu.Lock()
		}
		if s.closed && len(s.queue) == 0 {
			s.mu.Unlock()
			return
		}
		frame := s.queue[0]
		s.queue[0] = nil
		s.queue = s.queue[1:]
		s.mu.Unlock()

		s.out <- frame
	}
}

type ultravoxRealtimeTranscriptEvent struct {
	Role    string
	Text    string
	Delta   string
	Final   bool
	Ordinal int
}

type ultravoxRealtimeStateEvent struct {
	State string
}

type ultravoxRealtimeToolInvocationEvent struct {
	ToolName      string
	InvocationID  string
	Parameters    map[string]any
	RawParameters json.RawMessage
}

type ultravoxRealtimeServerEventEnvelope struct {
	Type string `json:"type"`
}

type ultravoxRealtimeOutboundMessage struct {
	Audio []byte
	Event map[string]any
}

const (
	ultravoxRealtimeWebsocketTextFrame   = websocket.TextMessage
	ultravoxRealtimeWebsocketBinaryFrame = websocket.BinaryMessage
)

type ultravoxRealtimeWebsocketWriter interface {
	WriteMessage(messageType int, data []byte) error
}

type ultravoxRealtimeWebsocketConn interface {
	ultravoxRealtimeWebsocketWriter
	ReadMessage() (messageType int, p []byte, err error)
	Close() error
}

type ultravoxRealtimeWebsocketDialer func(context.Context, string, http.Header) (ultravoxRealtimeWebsocketConn, error)

type ultravoxRealtimeHTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

type realtimeSession struct {
	mu                    sync.Mutex
	eventCh               chan llm.RealtimeEvent
	eventStream           *ultravoxRealtimeEventStream
	audioCh               chan []byte
	clientEventCh         chan map[string]any
	outboundCh            chan ultravoxRealtimeOutboundMessage
	model                 *RealtimeModel
	inputSampleRate       int
	outputSampleRate      int
	outputMedium          string
	audioOutput           bool
	systemPrompt          string
	audioStream           *coreaudio.AudioByteStream
	inputNormalizer       ultravoxRealtimeInputNormalizer
	generation            *ultravoxRealtimeGeneration
	generationSeq         uint64
	tools                 []llm.Tool
	toolNames             map[string]struct{}
	toolResults           map[string]struct{}
	contextItems          map[string]struct{}
	chatCtx               *llm.ChatContext
	pendingReply          bool
	pendingReplyAt        time.Time
	pendingReplySeq       uint64
	pendingReplyTimer     *time.Timer
	generateReplyTimeout  time.Duration
	recoverableErrorDelay time.Duration
	restartCount          uint64
	restartPending        bool
	lastUserFinalAt       time.Time
	closed                bool
	closeOnce             sync.Once
	runCancel             context.CancelFunc
	runDone               chan struct{}
}

type ultravoxRealtimeEventStream struct {
	out     chan llm.RealtimeEvent
	wake    chan struct{}
	closeCh chan struct{}
	done    chan struct{}
	mu      sync.Mutex
	queue   []llm.RealtimeEvent
	closed  bool
}

func newUltravoxRealtimeEventStream(size int) *ultravoxRealtimeEventStream {
	stream := &ultravoxRealtimeEventStream{
		out:     make(chan llm.RealtimeEvent, size),
		wake:    make(chan struct{}, 1),
		closeCh: make(chan struct{}),
		done:    make(chan struct{}),
	}
	go stream.run()
	return stream
}

func (s *ultravoxRealtimeEventStream) Chan() chan llm.RealtimeEvent {
	if s == nil {
		return nil
	}
	return s.out
}

func (s *ultravoxRealtimeEventStream) Send(event llm.RealtimeEvent) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	select {
	case s.out <- event:
		return true
	default:
	}
	s.queue = append(s.queue, event)
	s.notifyLocked()
	return true
}

func (s *ultravoxRealtimeEventStream) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		wait := len(s.queue) == 0 && len(s.out) == 0
		s.mu.Unlock()
		if wait {
			<-s.done
		}
		return
	}
	wait := len(s.queue) == 0 && len(s.out) == 0
	s.closed = true
	close(s.closeCh)
	s.notifyLocked()
	s.mu.Unlock()
	if wait {
		<-s.done
	}
}

func (s *ultravoxRealtimeEventStream) notifyLocked() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *ultravoxRealtimeEventStream) run() {
	defer close(s.done)
	defer close(s.out)
	for {
		s.mu.Lock()
		for len(s.queue) == 0 && !s.closed {
			s.mu.Unlock()
			select {
			case <-s.wake:
			case <-s.closeCh:
			}
			s.mu.Lock()
		}
		if s.closed && len(s.queue) == 0 {
			s.mu.Unlock()
			return
		}
		event := s.queue[0]
		var zero llm.RealtimeEvent
		s.queue[0] = zero
		s.queue = s.queue[1:]
		s.mu.Unlock()

		s.out <- event
	}
}

func (s *realtimeSession) UpdateInstructions(instructions string) error {
	s.mu.Lock()
	if s.closed || s.systemPrompt == instructions {
		s.mu.Unlock()
		return nil
	}
	s.systemPrompt = instructions
	if s.model != nil {
		s.model.systemPrompt = instructions
	}
	s.markRestartNeededLocked()
	s.mu.Unlock()
	return nil
}
func (s *realtimeSession) UpdateChatContext(chatCtx *llm.ChatContext) error {
	if chatCtx == nil {
		return nil
	}
	nextContextItems := make(map[string]struct{})
	nextToolResults := make(map[string]struct{})
	for _, item := range chatCtx.Items {
		switch item := item.(type) {
		case *llm.ChatMessage:
			if key := ultravoxRealtimeChatMessageKey(item); key != "" {
				nextContextItems[key] = struct{}{}
			}
		case *llm.FunctionCallOutput:
			if key := ultravoxRealtimeToolResultKey(item); key != "" {
				nextToolResults[key] = struct{}{}
			}
		}
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	oldChatCtx := s.chatCtx
	if oldChatCtx == nil {
		oldChatCtx = llm.NewChatContext()
	}
	diff := llm.ComputeChatCtxDiff(oldChatCtx, chatCtx)
	s.mu.Unlock()
	if diff == nil || len(diff.ToCreate) == 0 {
		return nil
	}
	createIDs := make(map[string]struct{}, len(diff.ToCreate))
	for _, create := range diff.ToCreate {
		if create[1] != nil {
			createIDs[*create[1]] = struct{}{}
		}
	}
	for _, item := range chatCtx.Items {
		if _, ok := createIDs[item.GetID()]; !ok {
			continue
		}
		switch item := item.(type) {
		case *llm.ChatMessage:
			if err := s.sendChatContextMessage(item, true); err != nil {
				return err
			}
		case *llm.FunctionCallOutput:
			if err := s.sendToolResult(item, true); err != nil {
				return err
			}
		}
	}
	s.mu.Lock()
	if !s.closed {
		s.contextItems = nextContextItems
		s.toolResults = nextToolResults
		s.chatCtx = chatCtx.Copy()
	}
	s.mu.Unlock()
	return nil
}

func (s *realtimeSession) sendChatContextMessage(message *llm.ChatMessage, force bool) error {
	if message == nil {
		return nil
	}
	text := message.TextContent()
	if text == "" {
		return nil
	}

	eventText := ""
	switch message.Role {
	case llm.ChatRoleSystem, llm.ChatRoleDeveloper:
		eventText = "<instruction>" + text + "</instruction>"
	case llm.ChatRoleUser:
		eventText = text
	default:
		return nil
	}

	key := ultravoxRealtimeChatMessageKey(message)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	if _, ok := s.contextItems[key]; ok && !force {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	if err := s.sendClientEvent(map[string]any{
		"type":          "user_text_message",
		"text":          eventText,
		"deferResponse": true,
	}); err != nil {
		return err
	}
	s.mu.Lock()
	if !s.closed {
		s.contextItems[key] = struct{}{}
	}
	s.mu.Unlock()
	return nil
}

func (s *realtimeSession) sendToolResult(output *llm.FunctionCallOutput, force bool) error {
	if output == nil {
		return nil
	}
	key := ultravoxRealtimeToolResultKey(output)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	if _, ok := s.toolResults[key]; ok && !force {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	event := map[string]any{
		"type":          "client_tool_result",
		"invocationId":  output.CallID,
		"agentReaction": "speaks",
		"responseType":  "tool-response",
	}
	if output.SuppressReply {
		event["agentReaction"] = "listens"
	}
	if output.IsError {
		event["errorType"] = "implementation-error"
		event["errorMessage"] = output.Output
	} else {
		event["result"] = output.Output
	}
	if err := s.sendClientEvent(event); err != nil {
		return err
	}
	s.mu.Lock()
	if !s.closed {
		s.toolResults[key] = struct{}{}
	}
	s.mu.Unlock()
	return nil
}

func ultravoxRealtimeChatMessageKey(message *llm.ChatMessage) string {
	if message == nil {
		return ""
	}
	if message.ID != "" {
		return message.ID
	}
	return string(message.Role) + ":" + message.TextContent()
}

func ultravoxRealtimeToolResultKey(output *llm.FunctionCallOutput) string {
	if output == nil {
		return ""
	}
	if output.ID != "" {
		return output.ID
	}
	return output.CallID
}

func (s *realtimeSession) UpdateTools(tools []llm.Tool) error {
	nextToolNames := make(map[string]struct{}, len(tools))
	nextToolByName := make(map[string]llm.Tool, len(tools))
	nextTools := make([]llm.Tool, 0, len(tools))
	for _, tool := range tools {
		if tool == nil {
			return errors.New("ultravox realtime update tools received nil tool")
		}
		if _, providerOnly := tool.(llm.ProviderTool); providerOnly {
			continue
		}
		if existing, exists := nextToolByName[tool.Name()]; exists {
			if ultravoxRealtimeSameToolInstance(existing, tool) {
				continue
			}
			return fmt.Errorf("duplicate function name: %s", tool.Name())
		}
		nextTools = append(nextTools, tool)
		nextToolNames[tool.Name()] = struct{}{}
		nextToolByName[tool.Name()] = tool
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	if ultravoxRealtimeToolNameSetsEqual(s.toolNames, nextToolNames) {
		s.tools = nextTools
		s.mu.Unlock()
		return nil
	}
	s.tools = nextTools
	s.toolNames = nextToolNames
	s.markRestartNeededLocked()
	s.mu.Unlock()
	return nil
}
func (s *realtimeSession) UpdateOptions(options llm.RealtimeSessionOptions) error {
	return s.updateOptions(options, false)
}
func (s *realtimeSession) updateOptions(options llm.RealtimeSessionOptions, updateLocalModalities bool) error {
	if !options.OutputMediumSet {
		return nil
	}
	if !ultravoxRealtimeValidOutputMedium(options.OutputMedium) {
		return fmt.Errorf("ultravox realtime output medium must be voice or text")
	}
	if err := s.sendClientEvent(map[string]any{
		"type":   "set_output_medium",
		"medium": options.OutputMedium,
	}); err != nil {
		return err
	}
	if !updateLocalModalities {
		return nil
	}
	s.mu.Lock()
	s.outputMedium = options.OutputMedium
	s.audioOutput = options.OutputMedium == "voice"
	s.mu.Unlock()
	return nil
}

func ultravoxRealtimeValidOutputMedium(outputMedium string) bool {
	return outputMedium == "voice" || outputMedium == "text"
}

func (s *realtimeSession) GenerateReply(options llm.RealtimeGenerateReplyOptions) error {
	text := ""
	if options.InstructionsSet {
		text = "<instruction>" + options.Instructions + "</instruction>"
	}
	event := map[string]any{
		"type":          "user_text_message",
		"text":          text,
		"deferResponse": false,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.pendingReply = true
	s.pendingReplyAt = time.Now()
	s.pendingReplySeq++
	s.startGenerateReplyTimerLocked(s.pendingReplySeq)
	if err := s.enqueueClientEventLocked(event); err != nil {
		s.pendingReply = false
		s.pendingReplyAt = time.Time{}
		s.pendingReplySeq++
		s.stopGenerateReplyTimerLocked()
		return err
	}
	if ultravoxRealtimeGenerateReplyQueuedForTest != nil {
		ultravoxRealtimeGenerateReplyQueuedForTest(s)
	}
	return nil
}
func (s *realtimeSession) Say(string) error {
	return errors.New("*ultravox.realtimeSession does not implement say(). use a TTS model instead")
}
func (s *realtimeSession) Truncate(llm.RealtimeTruncateOptions) error { return nil }
func (s *realtimeSession) Interrupt() error {
	s.mu.Lock()
	generation := s.generation
	if s.closed || generation == nil || generation.done {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	err := s.sendClientEvent(map[string]any{
		"type":          "user_text_message",
		"text":          "",
		"urgency":       "immediate",
		"deferResponse": true,
	})
	s.finishGeneration(generation, true)
	return err
}
func (s *realtimeSession) Close() error {
	var generation *ultravoxRealtimeGeneration
	s.closeOnce.Do(func() {
		s.mu.Lock()
		runCancel := s.runCancel
		runDone := s.runDone
		s.runCancel = nil
		s.runDone = nil
		s.mu.Unlock()
		if runCancel != nil {
			runCancel()
		}
		if runDone != nil {
			<-runDone
		}

		s.mu.Lock()
		generation = s.generation
		s.closed = true
		s.generation = nil
		s.pendingReply = false
		s.pendingReplyAt = time.Time{}
		s.pendingReplySeq++
		s.stopGenerateReplyTimerLocked()
		close(s.audioCh)
		close(s.clientEventCh)
		close(s.outboundCh)
		s.mu.Unlock()
		s.finishGeneration(generation, true)
		s.eventStream.Close()
	})
	if s.model != nil {
		s.model.unregisterRealtimeSession(s)
	}
	return nil
}
func (s *realtimeSession) EventCh() <-chan llm.RealtimeEvent { return s.eventCh }

func (s *realtimeSession) emitEvent(event llm.RealtimeEvent) {
	if s == nil || s.eventStream == nil {
		return
	}
	s.eventStream.Send(event)
}
func (s *realtimeSession) PushAudio(frame *model.AudioFrame) error {
	if frame == nil || len(frame.Data) == 0 {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if s.inputSampleRate <= 0 {
		return nil
	}

	audioFrame, err := s.inputNormalizer.Normalize(frame, uint32(s.inputSampleRate))
	if err != nil {
		return nil
	}
	if audioFrame == nil || len(audioFrame.Data) == 0 {
		return nil
	}
	for _, chunk := range s.audioStream.Push(audioFrame.Data) {
		audioData := append([]byte(nil), chunk.Data...)
		s.enqueueAudioDataLocked(audioData)
	}
	return nil
}

func (s *realtimeSession) enqueueAudioDataLocked(audioData []byte) {
	select {
	case s.audioCh <- audioData:
		s.enqueueOutboundAudioLocked(audioData)
		return
	default:
	}
	nextCap := cap(s.audioCh) * 2
	if nextCap == 0 {
		nextCap = 1
	}
	next := make(chan []byte, nextCap)
	for {
		select {
		case queued := <-s.audioCh:
			next <- queued
		default:
			next <- audioData
			s.audioCh = next
			s.enqueueOutboundAudioLocked(audioData)
			return
		}
	}
}

func (s *realtimeSession) PushVideo(*images.VideoFrame) error {
	return nil
}
func (s *realtimeSession) CommitAudio() error {
	return nil
}
func (s *realtimeSession) ClearAudio() error {
	return nil
}

var _ llm.RealtimeSession = (*realtimeSession)(nil)

func (s *realtimeSession) createCallRequest() (string, map[string]string, map[string]any) {
	createCallURL, headers, payload, _ := s.createCallRequestE()
	return createCallURL, headers, payload
}

func (s *realtimeSession) createCallRequestE() (string, map[string]string, map[string]any, error) {
	s.mu.Lock()
	tools := append([]llm.Tool(nil), s.tools...)
	systemPrompt := s.systemPrompt
	inputSampleRate := s.inputSampleRate
	outputSampleRate := s.outputSampleRate
	s.mu.Unlock()

	m := s.model
	createCallURL := strings.TrimRight(m.baseURL, "/") + "/calls"
	if enableGreeting, ok := m.EnableGreetingPrompt(); !ok || !enableGreeting {
		createCallURL += "?enableGreetingPrompt=false"
	}
	headers := map[string]string{
		"User-Agent":   "LiveKit Agents",
		"X-API-Key":    m.apiKey,
		"Content-Type": "application/json",
	}
	toolPayloads, err := ultravoxRealtimeToolPayloadsE(tools)
	if err != nil {
		return "", nil, nil, err
	}
	payload := map[string]any{
		"systemPrompt": systemPrompt,
		"model":        m.model,
		"voice":        m.voice,
		"medium": map[string]any{
			"serverWebSocket": map[string]any{
				"inputSampleRate":    inputSampleRate,
				"outputSampleRate":   outputSampleRate,
				"clientBufferSizeMs": ultravoxClientBufferSizeMs,
			},
		},
		"selectedTools": toolPayloads,
	}
	if temperature, ok := m.Temperature(); ok {
		payload["temperature"] = temperature
	}
	if languageHint, ok := m.LanguageHint(); ok {
		payload["languageHint"] = languageHint
	}
	if maxDuration, ok := m.MaxDuration(); ok {
		payload["maxDuration"] = maxDuration
	}
	if timeExceededMessage, ok := m.TimeExceededMessage(); ok {
		payload["timeExceededMessage"] = timeExceededMessage
	}
	if firstSpeaker, ok := m.FirstSpeaker(); ok {
		payload["firstSpeaker"] = firstSpeaker
	}
	return createCallURL, headers, payload, nil
}

func ultravoxRealtimeCreateCallJoinURL(data []byte) (string, error) {
	var response struct {
		JoinURL string `json:"joinUrl"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return "", err
	}
	if response.JoinURL == "" {
		return "", ultravoxRealtimeMissingJoinURLError
	}
	return response.JoinURL, nil
}

type ultravoxRealtimeConnectionError string

func (e ultravoxRealtimeConnectionError) Error() string { return string(e) }

const (
	ultravoxRealtimeMissingJoinURLError      ultravoxRealtimeConnectionError = "Ultravox call created, but no joinUrl received."
	ultravoxRealtimeUnexpectedWebsocketClose ultravoxRealtimeConnectionError = "Ultravox S2S connection closed unexpectedly"
)

var (
	errUltravoxRealtimeReconnectAfterSend    = errors.New("ultravox realtime reconnect after send error")
	errUltravoxRealtimeReconnectAfterReceive = errors.New("ultravox realtime reconnect after receive error")
)

type ultravoxRealtimeRawToolSchemaParser interface {
	ParseFunctionTools(format string) (map[string]interface{}, error)
}

func (s *realtimeSession) createCall(ctx context.Context, client ultravoxRealtimeHTTPDoer) (string, error) {
	createCallURL, headers, payload, err := s.createCallRequestE()
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, createCallURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		reason := ultravoxRealtimeHTTPReason(resp)
		return "", llm.NewAPIError(fmt.Sprintf("HTTP %d: %s", resp.StatusCode, reason), nil, false)
	}
	return ultravoxRealtimeCreateCallJoinURL(data)
}

func ultravoxRealtimeHTTPReason(resp *http.Response) string {
	if resp == nil {
		return ""
	}
	prefix := fmt.Sprintf("%d ", resp.StatusCode)
	if strings.HasPrefix(resp.Status, prefix) {
		reason := strings.TrimSpace(strings.TrimPrefix(resp.Status, prefix))
		if reason != "" {
			return reason
		}
	}
	if reason := http.StatusText(resp.StatusCode); reason != "" {
		return reason
	}
	return fmt.Sprintf("HTTP %d", resp.StatusCode)
}

func (s *realtimeSession) connectRealtimeWebsocket(ctx context.Context, client ultravoxRealtimeHTTPDoer) (ultravoxRealtimeWebsocketConn, error) {
	joinURL, err := s.createCall(ctx, client)
	if err != nil {
		return nil, err
	}
	s.queueStartupOutputMedium()
	start := time.Now()
	conn, err := s.model.dialRealtimeWebsocket(ctx, joinURL)
	if err != nil {
		return nil, err
	}
	s.emitConnectionAcquiredMetrics(time.Since(start))
	return conn, nil
}

func (s *realtimeSession) runRealtimeOnce(ctx context.Context, client ultravoxRealtimeHTTPDoer) error {
	conn, err := s.connectRealtimeWebsocket(ctx, client)
	if err != nil {
		return err
	}
	return s.runRealtimeConnectionWithContext(ctx, conn)
}

func (s *realtimeSession) emitConnectionAcquiredMetrics(acquireTime time.Duration) {
	if acquireTime < 0 {
		acquireTime = 0
	}
	modelName := ""
	modelProvider := ""
	if s.model != nil {
		modelName = s.model.model
		modelProvider = s.model.Provider()
	}
	s.emitEvent(llm.RealtimeEvent{
		Type: llm.RealtimeEventTypeMetricsCollected,
		Metrics: &telemetry.RealtimeModelMetrics{
			Timestamp:        time.Now(),
			AcquireTime:      acquireTime.Seconds(),
			ConnectionReused: false,
			Metadata: &telemetry.Metadata{
				ModelName:     modelName,
				ModelProvider: modelProvider,
			},
		},
	})
}

func (s *realtimeSession) runRealtimeRestartLoop(ctx context.Context, client ultravoxRealtimeHTTPDoer) error {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil
		}
		restartCount := s.restartCount
		s.restartPending = false
		s.mu.Unlock()

		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.runRealtimeOnce(ctx, client); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if errors.Is(err, errUltravoxRealtimeReconnectAfterSend) || errors.Is(err, errUltravoxRealtimeReconnectAfterReceive) {
				continue
			}
			recoverable := ultravoxRealtimeRecoverableError(err)
			s.emitRealtimeModelError(err, recoverable)
			if !recoverable {
				return nil
			}
			if err := s.waitRecoverableErrorDelay(ctx); err != nil {
				return err
			}
			continue
		}

		s.mu.Lock()
		closed := s.closed
		restarted := s.restartCount != restartCount
		if restarted {
			s.restartPending = false
		}
		s.mu.Unlock()
		if closed || !restarted {
			return nil
		}
	}
}

func (s *realtimeSession) waitRecoverableErrorDelay(ctx context.Context) error {
	delay := s.recoverableErrorDelay
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *realtimeSession) emitRealtimeModelError(err error, recoverable bool) {
	label := ""
	if s.model != nil {
		label = s.model.Label()
	}
	event := llm.RealtimeEvent{
		Type:  llm.RealtimeEventTypeError,
		Error: llm.NewRealtimeModelError(label, ultravoxRealtimeAPIError(err), recoverable),
	}
	s.emitEvent(event)
}

func ultravoxRealtimeRecoverableError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr)
}

func ultravoxRealtimeAPIError(err error) error {
	if err == nil {
		return nil
	}
	var apiError *llm.APIError
	if errors.As(err, &apiError) {
		return err
	}
	var connectionErr ultravoxRealtimeConnectionError
	if errors.As(err, &connectionErr) {
		return llm.NewAPIConnectionError(string(connectionErr))
	}
	return llm.NewAPIConnectionError("Connection failed: " + err.Error())
}

func (m *RealtimeModel) dialRealtimeWebsocket(ctx context.Context, joinURL string) (ultravoxRealtimeWebsocketConn, error) {
	return m.dialWebsocket(ctx, joinURL, http.Header{})
}

func defaultUltravoxRealtimeWebsocketDialer(ctx context.Context, endpoint string, headers http.Header) (ultravoxRealtimeWebsocketConn, error) {
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, endpoint, headers)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

func writeUltravoxRealtimeOutboundMessage(writer ultravoxRealtimeWebsocketWriter, message ultravoxRealtimeOutboundMessage) error {
	if message.Audio != nil {
		return writer.WriteMessage(ultravoxRealtimeWebsocketBinaryFrame, message.Audio)
	}
	if message.Event == nil {
		return nil
	}
	data, err := json.Marshal(message.Event)
	if err != nil {
		return err
	}
	return writer.WriteMessage(ultravoxRealtimeWebsocketTextFrame, data)
}

func (s *realtimeSession) sendOutboundMessages(writer ultravoxRealtimeWebsocketWriter) error {
	return s.sendOutboundMessagesWithContext(context.Background(), writer)
}

func (s *realtimeSession) sendOutboundMessagesWithContext(ctx context.Context, writer ultravoxRealtimeWebsocketWriter) error {
	s.mu.Lock()
	outboundCh := s.outboundCh
	restartCount := s.restartCount
	s.mu.Unlock()
	return s.sendOutboundMessagesFromContext(ctx, writer, outboundCh, restartCount)
}

func (s *realtimeSession) sendOutboundMessagesFrom(writer ultravoxRealtimeWebsocketWriter, outboundCh <-chan ultravoxRealtimeOutboundMessage, restartCount uint64) error {
	return s.sendOutboundMessagesFromContext(context.Background(), writer, outboundCh, restartCount)
}

func (s *realtimeSession) sendOutboundMessagesFromContext(ctx context.Context, writer ultravoxRealtimeWebsocketWriter, outboundCh <-chan ultravoxRealtimeOutboundMessage, restartCount uint64) error {
	for {
		var message ultravoxRealtimeOutboundMessage
		select {
		case <-ctx.Done():
			return nil
		case next, ok := <-outboundCh:
			if !ok {
				return nil
			}
			message = next
		}
		s.mu.Lock()
		restarted := s.restartCount != restartCount
		s.mu.Unlock()
		if restarted {
			return nil
		}
		if err := writeUltravoxRealtimeOutboundMessage(writer, message); err != nil {
			return errUltravoxRealtimeReconnectAfterSend
		}
	}
	return nil
}

func (s *realtimeSession) receiveRealtimeMessages(conn ultravoxRealtimeWebsocketConn) error {
	s.mu.Lock()
	restartCount := s.restartCount
	s.mu.Unlock()
	return s.receiveRealtimeMessagesFrom(conn, restartCount)
}

func (s *realtimeSession) receiveRealtimeMessagesFrom(conn ultravoxRealtimeWebsocketConn, restartCount uint64) error {
	for {
		s.mu.Lock()
		restarted := s.restartCount != restartCount
		s.mu.Unlock()
		if restarted {
			return nil
		}
		messageType, data, err := conn.ReadMessage()
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			if errors.Is(err, io.EOF) {
				return ultravoxRealtimeUnexpectedWebsocketClose
			}
			var closeErr *websocket.CloseError
			if errors.As(err, &closeErr) {
				return ultravoxRealtimeUnexpectedWebsocketClose
			}
			return errUltravoxRealtimeReconnectAfterReceive
		}
		s.mu.Lock()
		restarted = s.restartCount != restartCount
		s.mu.Unlock()
		if restarted {
			return nil
		}
		switch messageType {
		case ultravoxRealtimeWebsocketTextFrame:
			if err := s.handleServerTextMessage(data); err != nil {
				return err
			}
		case ultravoxRealtimeWebsocketBinaryFrame:
			s.handleOutputAudio(data)
		}
	}
}

func (s *realtimeSession) runRealtimeConnection(conn ultravoxRealtimeWebsocketConn) error {
	return s.runRealtimeConnectionWithContext(context.Background(), conn)
}

func (s *realtimeSession) runRealtimeConnectionWithContext(parent context.Context, conn ultravoxRealtimeWebsocketConn) error {
	var closeOnce sync.Once
	closeConn := func() {
		closeOnce.Do(func() {
			_ = conn.Close()
		})
	}
	defer closeConn()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	connCloseDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			closeConn()
		case <-connCloseDone:
		}
	}()
	defer close(connCloseDone)
	sendErrCh := make(chan error, 1)
	receiveErrCh := make(chan error, 1)
	go func() {
		sendErrCh <- s.sendOutboundMessagesWithContext(ctx, conn)
	}()
	go func() {
		receiveErrCh <- s.receiveRealtimeMessages(conn)
	}()
	select {
	case err := <-sendErrCh:
		if errors.Is(err, errUltravoxRealtimeReconnectAfterSend) || errors.Is(err, errUltravoxRealtimeReconnectAfterReceive) {
			s.mu.Lock()
			s.restartCount++
			s.mu.Unlock()
		}
		cancel()
		return err
	case err := <-receiveErrCh:
		if errors.Is(err, errUltravoxRealtimeReconnectAfterSend) || errors.Is(err, errUltravoxRealtimeReconnectAfterReceive) {
			s.mu.Lock()
			s.restartCount++
			s.mu.Unlock()
		}
		cancel()
		return err
	}
}

func ultravoxRealtimeToolPayloads(tools []llm.Tool) []map[string]any {
	payloads, _ := ultravoxRealtimeToolPayloadsE(tools)
	return payloads
}

func ultravoxRealtimeToolPayloadsE(tools []llm.Tool) ([]map[string]any, error) {
	payloads := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		if tool == nil {
			continue
		}
		if _, providerOnly := tool.(llm.ProviderTool); providerOnly {
			continue
		}
		name, description, parameters, rawSchema, err := ultravoxRealtimeToolSchemaE(tool)
		if err != nil {
			return nil, err
		}
		dynamicParameters, err := ultravoxRealtimeToolDynamicParametersFromSchemaWithRequiredModeE(parameters, !rawSchema, rawSchema)
		if err != nil {
			return nil, err
		}
		payloads = append(payloads, map[string]any{
			"temporaryTool": map[string]any{
				"modelToolName":     name,
				"description":       description,
				"dynamicParameters": dynamicParameters,
				"client":            map[string]any{},
			},
		})
	}
	return payloads, nil
}

func ultravoxRealtimeToolSchema(tool llm.Tool) (string, any, map[string]any, bool) {
	name, description, parameters, rawSchema, _ := ultravoxRealtimeToolSchemaE(tool)
	return name, description, parameters, rawSchema
}

func ultravoxRealtimeToolSchemaE(tool llm.Tool) (string, any, map[string]any, bool, error) {
	name := tool.Name()
	var description any = tool.Description()
	parameters := llm.ToolParameters(tool)
	rawSchema := false
	if rawTool, ok := tool.(ultravoxRealtimeRawToolSchemaParser); ok {
		schema, err := rawTool.ParseFunctionTools("ultravox")
		if err != nil {
			return name, description, nil, true, err
		}
		rawSchema = true
		if rawName, ok := schema["name"].(string); ok {
			name = rawName
		}
		description = schema["description"]
		if rawParameters, ok := schema["parameters"]; ok {
			parameterMap, ok := rawParameters.(map[string]any)
			if !ok {
				return name, description, nil, rawSchema, errors.New("'properties'")
			}
			parameters = parameterMap
		} else {
			parameters = map[string]any{}
		}
	}
	return name, description, parameters, rawSchema, nil
}

func ultravoxRealtimeToolDynamicParameters(tool llm.Tool) []map[string]any {
	_, _, parameters, rawSchema := ultravoxRealtimeToolSchema(tool)
	return ultravoxRealtimeToolDynamicParametersFromSchemaWithRequiredMode(parameters, !rawSchema, rawSchema)
}

func ultravoxRealtimeToolDynamicParametersFromSchemaWithRequiredMode(parameters map[string]any, relaxNullableRequired bool, preserveTypeSchema bool) []map[string]any {
	dynamicParameters, _ := ultravoxRealtimeToolDynamicParametersFromSchemaWithRequiredModeE(parameters, relaxNullableRequired, preserveTypeSchema)
	return dynamicParameters
}

func ultravoxRealtimeToolDynamicParametersFromSchemaWithRequiredModeE(parameters map[string]any, relaxNullableRequired bool, preserveTypeSchema bool) ([]map[string]any, error) {
	properties, _ := parameters["properties"].(map[string]any)
	if properties == nil {
		return nil, errors.New("'properties'")
	}
	required := ultravoxRealtimeRequiredParameterSet(parameters["required"])

	names := ultravoxRealtimeToolParameterNames(parameters, properties)

	dynamicParameters := make([]map[string]any, 0, len(names))
	for _, name := range names {
		prop, _ := properties[name].(map[string]any)
		if prop == nil {
			return nil, errors.New("'properties'")
		}
		if err := ultravoxRealtimeReferenceParameterSchemaError(prop); err != nil {
			return nil, err
		}
		schema := ultravoxRealtimeToolParameterSchema(prop, preserveTypeSchema)
		_, isRequired := required[name]
		if relaxNullableRequired && isRequired && name != llm.ConfirmDuplicateParam && ultravoxRealtimeSchemaAllowsNull(prop) {
			isRequired = false
		}
		dynamicParameters = append(dynamicParameters, map[string]any{
			"name":     name,
			"location": "PARAMETER_LOCATION_BODY",
			"schema":   schema,
			"required": isRequired,
		})
	}
	return dynamicParameters, nil
}

func ultravoxRealtimeReferenceParameterSchemaError(prop map[string]any) error {
	if _, ok := prop["type"]; ok {
		return nil
	}
	if _, ok := prop["enum"]; ok {
		return nil
	}
	if _, ok := prop["items"]; ok {
		return nil
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		variants, _ := prop[key].([]any)
		for _, variant := range variants {
			schema, ok := variant.(map[string]any)
			if !ok {
				continue
			}
			value, ok := schema["type"]
			if !ok {
				continue
			}
			if _, ok := value.(string); !ok {
				return errors.New("")
			}
			return nil
		}
	}
	return nil
}

func ultravoxRealtimeToolParameterSchema(prop map[string]any, preserveTypeSchema bool) any {
	if preserveTypeSchema {
		if _, ok := prop["type"]; ok {
			return prop
		}
	}
	if typ := ultravoxRealtimeNonNullType(prop["type"]); typ != "" {
		if _, nullable := prop["type"].([]string); nullable {
			return ultravoxRealtimeMinimalParameterSchema(prop, typ)
		}
		if _, nullable := prop["type"].([]any); nullable {
			return ultravoxRealtimeMinimalParameterSchema(prop, typ)
		}
		return prop
	}
	if _, ok := prop["type"]; ok {
		return prop
	}
	return ultravoxRealtimeMinimalParameterSchema(prop, ultravoxRealtimeParameterType(prop))
}

func ultravoxRealtimeMinimalParameterSchema(prop map[string]any, typ string) map[string]any {
	schema := map[string]any{"type": typ}
	if description, ok := prop["description"]; ok && description != "" {
		schema["description"] = description
	}
	return schema
}

func ultravoxRealtimeToolParameterNames(parameters map[string]any, properties map[string]any) []string {
	if len(properties) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(properties))
	names := make([]string, 0, len(properties))
	add := func(name string) {
		if _, ok := properties[name]; !ok {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	switch required := parameters["required"].(type) {
	case []string:
		for _, name := range required {
			add(name)
		}
	case []any:
		for _, value := range required {
			if name, ok := value.(string); ok {
				add(name)
			}
		}
	}
	remaining := make([]string, 0, len(properties)-len(names))
	for name := range properties {
		if _, ok := seen[name]; !ok {
			remaining = append(remaining, name)
		}
	}
	sort.Strings(remaining)
	for _, name := range remaining {
		add(name)
	}
	return names
}

func ultravoxRealtimeRequiredParameterSet(required any) map[string]struct{} {
	set := make(map[string]struct{})
	switch values := required.(type) {
	case string:
		set[values] = struct{}{}
	case []string:
		for _, value := range values {
			set[value] = struct{}{}
		}
	case []any:
		for _, value := range values {
			if name, ok := value.(string); ok {
				set[name] = struct{}{}
			}
		}
	case map[string]any:
		for name := range values {
			set[name] = struct{}{}
		}
	}
	return set
}

func ultravoxRealtimeSchemaAllowsNull(prop map[string]any) bool {
	switch typ := prop["type"].(type) {
	case string:
		return typ == "null"
	case []string:
		for _, value := range typ {
			if value == "null" {
				return true
			}
		}
	case []any:
		for _, value := range typ {
			if value == "null" {
				return true
			}
		}
	}
	return false
}

func ultravoxRealtimeNonNullType(value any) string {
	switch typ := value.(type) {
	case string:
		if typ != "null" {
			return typ
		}
	case []string:
		for _, value := range typ {
			if value != "null" {
				return value
			}
		}
	case []any:
		for _, value := range typ {
			if typ, ok := value.(string); ok && typ != "null" {
				return typ
			}
		}
	}
	return ""
}

func ultravoxRealtimeParameterType(prop map[string]any) string {
	if typ, ok := prop["type"].(string); ok {
		return typ
	}
	if _, ok := prop["enum"]; ok {
		return "string"
	}
	if _, ok := prop["items"]; ok {
		return "array"
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if typ := ultravoxRealtimeVariantType(prop[key]); typ != "" {
			return typ
		}
	}
	return "string"
}

func ultravoxRealtimeVariantType(value any) string {
	switch variants := value.(type) {
	case []any:
		for _, variant := range variants {
			if schema, ok := variant.(map[string]any); ok {
				if typ, ok := schema["type"].(string); ok {
					return typ
				}
			}
		}
	case []map[string]any:
		for _, schema := range variants {
			if typ, ok := schema["type"].(string); ok {
				return typ
			}
		}
	}
	return ""
}

func (s *realtimeSession) sendClientEvent(event map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return s.enqueueClientEventLocked(event)
}

func (s *realtimeSession) enqueueClientEventLocked(event map[string]any) error {
	select {
	case s.clientEventCh <- event:
		s.enqueueOutboundEventLocked(event)
		return nil
	default:
	}
	nextCap := cap(s.clientEventCh) * 2
	if nextCap == 0 {
		nextCap = 1
	}
	next := make(chan map[string]any, nextCap)
	for {
		select {
		case queued := <-s.clientEventCh:
			next <- queued
		default:
			next <- event
			s.clientEventCh = next
			s.enqueueOutboundEventLocked(event)
			return nil
		}
	}
}

func (s *realtimeSession) markRestartNeededLocked() {
	if s.restartPending {
		return
	}
	s.restartPending = true
	s.restartCount++
	s.pendingReply = false
	s.pendingReplyAt = time.Time{}
	s.pendingReplySeq++
	s.stopGenerateReplyTimerLocked()
	close(s.clientEventCh)
	s.clientEventCh = make(chan map[string]any, cap(s.clientEventCh))
	close(s.outboundCh)
	s.outboundCh = make(chan ultravoxRealtimeOutboundMessage, cap(s.outboundCh))
	close(s.audioCh)
	s.audioCh = make(chan []byte, cap(s.audioCh))
}

func (s *realtimeSession) queueStartupOutputMedium() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.outputMedium != "text" {
		return
	}
	_ = s.enqueueClientEventLocked(map[string]any{
		"type":   "set_output_medium",
		"medium": "text",
	})
}

func (s *realtimeSession) enqueueOutboundAudioLocked(audioData []byte) {
	s.enqueueOutboundMessageLocked(ultravoxRealtimeOutboundMessage{Audio: append([]byte(nil), audioData...)})
}

func (s *realtimeSession) enqueueOutboundEventLocked(event map[string]any) {
	s.enqueueOutboundMessageLocked(ultravoxRealtimeOutboundMessage{Event: cloneUltravoxRealtimeMap(event)})
}

func (s *realtimeSession) enqueueOutboundMessageLocked(message ultravoxRealtimeOutboundMessage) {
	select {
	case s.outboundCh <- message:
		return
	default:
	}
	nextCap := cap(s.outboundCh) * 2
	if nextCap == 0 {
		nextCap = 1
	}
	next := make(chan ultravoxRealtimeOutboundMessage, nextCap)
	for {
		select {
		case queued := <-s.outboundCh:
			next <- queued
		default:
			next <- message
			s.outboundCh = next
			return
		}
	}
}

func cloneUltravoxRealtimeMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func ultravoxRealtimeToolNameSetsEqual(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for name := range a {
		if _, ok := b[name]; !ok {
			return false
		}
	}
	return true
}

func ultravoxRealtimeSameToolInstance(a, b llm.Tool) bool {
	if a == nil || b == nil {
		return a == b
	}
	av := reflect.ValueOf(a)
	bv := reflect.ValueOf(b)
	if av.Type() != bv.Type() {
		return false
	}
	switch av.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return av.Pointer() == bv.Pointer()
	default:
		if av.Type().Comparable() {
			return a == b
		}
		return false
	}
}

func (s *realtimeSession) handleOutputAudio(audioData []byte) {
	hasSignal := ultravoxRealtimeAudioHasSignal(audioData)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	generation := s.ensureGenerationLockedWithPending(false)
	if hasSignal && generation.firstToken.IsZero() {
		generation.firstToken = time.Now()
	}
	frame := &model.AudioFrame{
		Data:              append([]byte(nil), audioData...),
		SampleRate:        ultravoxRealtimeOutputAudioSampleRate(s.outputSampleRate),
		NumChannels:       ultravoxRealtimeInputChannels,
		SamplesPerChannel: uint32(len(audioData)) / (2 * ultravoxRealtimeInputChannels),
	}
	s.mu.Unlock()

	generation.audioStream.Send(frame)
}

func ultravoxRealtimeOutputAudioSampleRate(sampleRate int) uint32 {
	if sampleRate <= 0 {
		return 0
	}
	return uint32(sampleRate)
}

func (s *realtimeSession) handleServerTextMessage(data []byte) error {
	var envelope ultravoxRealtimeServerEventEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil
	}

	switch envelope.Type {
	case "transcript":
		var event struct {
			Role    string `json:"role"`
			Medium  string `json:"medium"`
			Text    string `json:"text"`
			Delta   string `json:"delta"`
			Final   *bool  `json:"final"`
			Ordinal *int   `json:"ordinal"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return nil
		}
		if !ultravoxRealtimeValidTranscriptEnvelope(event.Role, event.Medium, event.Final, event.Ordinal) {
			return nil
		}
		s.handleTranscriptEvent(ultravoxRealtimeTranscriptEvent{
			Role:    event.Role,
			Text:    event.Text,
			Delta:   event.Delta,
			Final:   *event.Final,
			Ordinal: *event.Ordinal,
		})
	case "state":
		var event struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return nil
		}
		s.handleStateEvent(ultravoxRealtimeStateEvent{State: event.State})
	case "client_tool_invocation":
		var event struct {
			ToolName      *string         `json:"toolName"`
			InvocationID  *string         `json:"invocationId"`
			RawParameters json.RawMessage `json:"parameters"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return nil
		}
		if event.ToolName == nil || event.InvocationID == nil || len(event.RawParameters) == 0 {
			return nil
		}
		parameters := map[string]any{}
		if err := json.Unmarshal(event.RawParameters, &parameters); err != nil {
			return nil
		}
		if parameters == nil {
			return nil
		}
		s.handleToolInvocationEvent(ultravoxRealtimeToolInvocationEvent{
			ToolName:      *event.ToolName,
			InvocationID:  *event.InvocationID,
			Parameters:    parameters,
			RawParameters: event.RawParameters,
		})
	case "playback_clear_buffer":
		s.handlePlaybackClearBufferEvent()
	case "pong":
		var event struct {
			Timestamp *float64 `json:"timestamp"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return nil
		}
		if event.Timestamp == nil {
			return nil
		}
		s.handlePongEvent(*event.Timestamp)
	case "call_started", "debug":
		return nil
	default:
		return nil
	}
	return nil
}

func ultravoxRealtimeValidTranscriptEnvelope(role string, medium string, final *bool, ordinal *int) bool {
	if final == nil || ordinal == nil {
		return false
	}
	if role != "user" && role != "agent" {
		return false
	}
	return medium == "text" || medium == "voice"
}

func (s *realtimeSession) ensureGenerationLocked() *ultravoxRealtimeGeneration {
	return s.ensureGenerationLockedWithPending(true)
}

func (s *realtimeSession) ensureGenerationLockedWithPending(consumePendingReply bool) *ultravoxRealtimeGeneration {
	if s.generation != nil && !s.generation.done {
		return s.generation
	}
	functionStream := newUltravoxRealtimeFunctionStream(ultravoxFunctionCallQueueSize)
	textStream := newUltravoxRealtimeTextStream(ultravoxTextDeltaQueueSize)
	audioStream := newUltravoxRealtimeAudioFrameStream(ultravoxOutputAudioQueueSize)
	generation := &ultravoxRealtimeGeneration{
		messageCh:   make(chan llm.MessageGeneration, 1),
		functionCh:  functionStream.Chan(),
		functionSt:  functionStream,
		textCh:      textStream.Chan(),
		textStream:  textStream,
		audioCh:     audioStream.Chan(),
		audioStream: audioStream,
		createdAt:   s.pickGenerationCreatedAtLocked(),
	}
	modalitiesCh := make(chan []string, 1)
	if s.audioOutput {
		modalitiesCh <- []string{"audio", "text"}
	} else {
		modalitiesCh <- []string{"text"}
	}
	close(modalitiesCh)
	s.generationSeq++
	messageID := fmt.Sprintf("ultravox-turn-%d", s.generationSeq)
	generation.responseID = messageID
	userInitiated := false
	if consumePendingReply {
		userInitiated = s.pendingReply && !s.pendingReplyAt.IsZero() && time.Since(s.pendingReplyAt) <= ultravoxGenerateReplyTimeout
		s.consumePendingReplyLocked()
	}
	generation.messageCh <- llm.MessageGeneration{
		MessageID:    messageID,
		TextCh:       generation.textCh,
		AudioCh:      generation.audioCh,
		ModalitiesCh: modalitiesCh,
	}
	s.generation = generation
	event := llm.RealtimeEvent{
		Type: llm.RealtimeEventTypeGenerationCreated,
		Generation: &llm.GenerationCreatedEvent{
			MessageCh:     generation.messageCh,
			FunctionCh:    generation.functionCh,
			ResponseID:    messageID,
			UserInitiated: userInitiated,
		},
	}
	s.emitEvent(event)
	return generation
}

func (s *realtimeSession) consumePendingReplyLocked() {
	if !s.pendingReply {
		return
	}
	s.pendingReply = false
	s.pendingReplyAt = time.Time{}
	s.pendingReplySeq++
	s.stopGenerateReplyTimerLocked()
}

func (s *realtimeSession) startGenerateReplyTimerLocked(seq uint64) {
	s.stopGenerateReplyTimerLocked()
	timeout := s.generateReplyTimeout
	if timeout <= 0 {
		timeout = ultravoxGenerateReplyTimeout
	}
	s.pendingReplyTimer = time.AfterFunc(timeout, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || s.pendingReplySeq != seq {
			return
		}
		s.pendingReply = false
		s.pendingReplyAt = time.Time{}
	})
}

func (s *realtimeSession) stopGenerateReplyTimerLocked() {
	if s.pendingReplyTimer == nil {
		return
	}
	s.pendingReplyTimer.Stop()
	s.pendingReplyTimer = nil
}

func (s *realtimeSession) handleTranscriptEvent(event ultravoxRealtimeTranscriptEvent) {
	switch event.Role {
	case "user":
		s.handleUserTranscriptEvent(event)
	case "agent":
		s.handleAgentTranscriptEvent(event)
	}
}

func (s *realtimeSession) handleUserTranscriptEvent(event ultravoxRealtimeTranscriptEvent) {
	if event.Text == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if event.Final {
		s.lastUserFinalAt = time.Now()
		if strings.TrimSpace(event.Text) != "" {
			itemID := fmt.Sprintf("msg_user_%d", event.Ordinal)
			s.contextItems[itemID] = struct{}{}
			if s.chatCtx == nil {
				s.chatCtx = llm.NewChatContext()
			}
			s.chatCtx.AddMessage(llm.ChatMessageArgs{ID: itemID, Role: llm.ChatRoleUser, Text: event.Text})
		}
	}
	realtimeEvent := llm.RealtimeEvent{
		Type: llm.RealtimeEventTypeInputAudioTranscriptionCompleted,
		InputTranscription: &llm.InputTranscriptionCompleted{
			ItemID:     fmt.Sprintf("msg_user_%d", event.Ordinal),
			Transcript: event.Text,
			IsFinal:    event.Final,
		},
	}
	s.emitEvent(realtimeEvent)
}

func (s *realtimeSession) pickGenerationCreatedAtLocked() time.Time {
	now := time.Now()
	if !s.lastUserFinalAt.IsZero() {
		since := now.Sub(s.lastUserFinalAt)
		if since >= 0 && since <= 10*time.Second {
			return s.lastUserFinalAt
		}
	}
	return now
}

func (s *realtimeSession) handleAgentTranscriptEvent(event ultravoxRealtimeTranscriptEvent) {
	incrementalText := event.Delta
	if incrementalText == "" && !event.Final {
		incrementalText = event.Text
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	generation := s.ensureGenerationLockedWithPending(incrementalText != "")
	if incrementalText != "" {
		generation.outputText.WriteString(incrementalText)
		if generation.firstToken.IsZero() {
			generation.firstToken = time.Now()
		}
		s.consumePendingReplyLocked()
	}
	final := event.Final
	s.mu.Unlock()

	if incrementalText != "" {
		generation.textStream.Send(incrementalText)
	}
	if final {
		s.finishGeneration(generation, false)
	}
}

func (s *realtimeSession) finishGeneration(generation *ultravoxRealtimeGeneration, cancelled bool) {
	var metrics *telemetry.RealtimeModelMetrics
	s.mu.Lock()
	if generation == nil || generation.done {
		s.mu.Unlock()
		return
	}
	generation.done = true
	generation.textStream.Close()
	generation.audioStream.Close()
	generation.functionSt.Close()
	close(generation.messageCh)
	if s.generation == generation {
		s.generation = nil
	}
	if cancelled && generation.outputText.Len() > 0 {
		if s.chatCtx == nil {
			s.chatCtx = llm.NewChatContext()
		}
		if s.chatCtx.GetByID(generation.responseID) == nil {
			s.chatCtx.AddMessage(llm.ChatMessageArgs{ID: generation.responseID, Role: llm.ChatRoleAssistant, Text: generation.outputText.String()})
		}
	}
	metrics = s.generationMetricsLocked(generation, cancelled)
	s.mu.Unlock()
	if metrics == nil {
		return
	}
	s.emitEvent(llm.RealtimeEvent{Type: llm.RealtimeEventTypeMetricsCollected, Metrics: metrics})
}

func (s *realtimeSession) generationMetricsLocked(generation *ultravoxRealtimeGeneration, cancelled bool) *telemetry.RealtimeModelMetrics {
	if generation == nil || (generation.firstToken.IsZero() && generation.outputText.Len() == 0) {
		return nil
	}
	now := time.Now()
	createdAt := generation.createdAt
	if createdAt.IsZero() {
		createdAt = now
	}
	ttft := -1.0
	if !generation.firstToken.IsZero() {
		ttft = generation.firstToken.Sub(createdAt).Seconds()
	}
	modelName := ""
	modelProvider := ""
	label := ""
	if s.model != nil {
		modelName = s.model.model
		modelProvider = s.model.Provider()
		label = s.model.Label()
	}
	return &telemetry.RealtimeModelMetrics{
		Timestamp: createdAt,
		RequestID: generation.responseID,
		Label:     label,
		TTFT:      ttft,
		Duration:  now.Sub(createdAt).Seconds(),
		Cancelled: cancelled,
		Metadata: &telemetry.Metadata{
			ModelName:     modelName,
			ModelProvider: modelProvider,
		},
	}
}

func ultravoxRealtimeAudioHasSignal(audioData []byte) bool {
	for _, b := range audioData {
		if b != 0 {
			return true
		}
	}
	return false
}

func (s *realtimeSession) handleStateEvent(event ultravoxRealtimeStateEvent) {
	switch event.State {
	case "listening":
		s.mu.Lock()
		generation := s.generation
		s.mu.Unlock()
		s.finishGeneration(generation, true)
	case "thinking":
		s.mu.Lock()
		if !s.closed && (s.generation == nil || s.generation.done) {
			s.ensureGenerationLockedWithPending(false)
		}
		s.mu.Unlock()
	case "speaking":
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		if s.generation == nil || s.generation.done {
			s.ensureGenerationLocked()
		} else if s.pendingReply {
			s.pendingReply = false
			s.pendingReplyAt = time.Time{}
			s.pendingReplySeq++
			s.stopGenerateReplyTimerLocked()
		}
		event := llm.RealtimeEvent{
			Type: llm.RealtimeEventTypeSpeechStopped,
			SpeechStopped: &llm.InputSpeechStoppedEvent{
				UserTranscriptionEnabled: false,
			},
		}
		s.mu.Unlock()
		s.emitEvent(event)
	}
}

func (s *realtimeSession) handleToolInvocationEvent(event ultravoxRealtimeToolInvocationEvent) {
	arguments, err := ultravoxRealtimeToolArguments(event.Parameters, event.RawParameters)
	if err != nil {
		arguments = "{}"
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	generation := s.ensureGenerationLockedWithPending(false)
	functionCall := &llm.FunctionCall{
		CallID:    event.InvocationID,
		Name:      event.ToolName,
		Arguments: arguments,
	}
	s.mu.Unlock()

	generation.functionSt.Send(functionCall)
	s.finishGeneration(generation, true)
}

func ultravoxRealtimeToolArguments(parameters map[string]any, rawParameters json.RawMessage) (string, error) {
	if len(rawParameters) > 0 {
		return ultravoxRealtimePythonJSONSpacingFromRaw(rawParameters)
	}
	var b strings.Builder
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(parameters); err != nil {
		return "", err
	}
	return ultravoxRealtimePythonJSONSpacing(strings.TrimSpace(b.String())), nil
}

func ultravoxRealtimePythonJSONSpacingFromRaw(raw json.RawMessage) (string, error) {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	value, err := ultravoxRealtimeParsePythonJSONValue(decoder)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	out.Grow(len(raw) + 8)
	ultravoxRealtimeWritePythonJSONValue(&out, value)
	if _, err := decoder.Token(); err != io.EOF {
		if err == nil {
			return "", errors.New("trailing JSON token")
		}
		return "", err
	}
	return out.String(), nil
}

type ultravoxRealtimePythonJSONValue struct {
	kind   string
	object []ultravoxRealtimePythonJSONPair
	array  []ultravoxRealtimePythonJSONValue
	str    string
	number string
	bool   bool
}

type ultravoxRealtimePythonJSONPair struct {
	key   string
	value ultravoxRealtimePythonJSONValue
}

func ultravoxRealtimeParsePythonJSONValue(decoder *json.Decoder) (ultravoxRealtimePythonJSONValue, error) {
	token, err := decoder.Token()
	if err != nil {
		return ultravoxRealtimePythonJSONValue{}, err
	}
	switch value := token.(type) {
	case json.Delim:
		switch value {
		case '{':
			return ultravoxRealtimeParsePythonJSONObject(decoder)
		case '[':
			return ultravoxRealtimeParsePythonJSONArray(decoder)
		default:
			return ultravoxRealtimePythonJSONValue{}, fmt.Errorf("unexpected JSON delimiter %q", value)
		}
	case string:
		return ultravoxRealtimePythonJSONValue{kind: "string", str: value}, nil
	case json.Number:
		return ultravoxRealtimePythonJSONValue{kind: "number", number: value.String()}, nil
	case bool:
		return ultravoxRealtimePythonJSONValue{kind: "bool", bool: value}, nil
	case nil:
		return ultravoxRealtimePythonJSONValue{kind: "null"}, nil
	default:
		return ultravoxRealtimePythonJSONValue{}, fmt.Errorf("unexpected JSON token %T", token)
	}
}

func ultravoxRealtimeParsePythonJSONObject(decoder *json.Decoder) (ultravoxRealtimePythonJSONValue, error) {
	object := ultravoxRealtimePythonJSONValue{kind: "object"}
	indexByKey := map[string]int{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return ultravoxRealtimePythonJSONValue{}, err
		}
		key, ok := keyToken.(string)
		if !ok {
			return ultravoxRealtimePythonJSONValue{}, fmt.Errorf("unexpected JSON object key %T", keyToken)
		}
		value, err := ultravoxRealtimeParsePythonJSONValue(decoder)
		if err != nil {
			return ultravoxRealtimePythonJSONValue{}, err
		}
		if index, ok := indexByKey[key]; ok {
			object.object[index].value = value
			continue
		}
		indexByKey[key] = len(object.object)
		object.object = append(object.object, ultravoxRealtimePythonJSONPair{key: key, value: value})
	}
	if token, err := decoder.Token(); err != nil {
		return ultravoxRealtimePythonJSONValue{}, err
	} else if delimiter, ok := token.(json.Delim); !ok || delimiter != '}' {
		return ultravoxRealtimePythonJSONValue{}, fmt.Errorf("unexpected JSON object close %v", token)
	}
	return object, nil
}

func ultravoxRealtimeParsePythonJSONArray(decoder *json.Decoder) (ultravoxRealtimePythonJSONValue, error) {
	array := ultravoxRealtimePythonJSONValue{kind: "array"}
	for decoder.More() {
		value, err := ultravoxRealtimeParsePythonJSONValue(decoder)
		if err != nil {
			return ultravoxRealtimePythonJSONValue{}, err
		}
		array.array = append(array.array, value)
	}
	if token, err := decoder.Token(); err != nil {
		return ultravoxRealtimePythonJSONValue{}, err
	} else if delimiter, ok := token.(json.Delim); !ok || delimiter != ']' {
		return ultravoxRealtimePythonJSONValue{}, fmt.Errorf("unexpected JSON array close %v", token)
	}
	return array, nil
}

func ultravoxRealtimeWritePythonJSONValue(out *strings.Builder, value ultravoxRealtimePythonJSONValue) {
	switch value.kind {
	case "object":
		out.WriteByte('{')
		for i, pair := range value.object {
			if i > 0 {
				out.WriteString(", ")
			}
			ultravoxRealtimeWritePythonJSONString(out, pair.key)
			out.WriteString(": ")
			ultravoxRealtimeWritePythonJSONValue(out, pair.value)
		}
		out.WriteByte('}')
	case "array":
		out.WriteByte('[')
		for i, item := range value.array {
			if i > 0 {
				out.WriteString(", ")
			}
			ultravoxRealtimeWritePythonJSONValue(out, item)
		}
		out.WriteByte(']')
	case "string":
		ultravoxRealtimeWritePythonJSONString(out, value.str)
	case "number":
		out.WriteString(ultravoxRealtimeNormalizePythonJSONNumber(value.number))
	case "bool":
		if value.bool {
			out.WriteString("true")
		} else {
			out.WriteString("false")
		}
	case "null":
		out.WriteString("null")
	}
}

func ultravoxRealtimeWritePythonJSONString(out *strings.Builder, value string) {
	out.WriteByte('"')
	for _, r := range value {
		switch r {
		case '\\', '"':
			out.WriteByte('\\')
			out.WriteRune(r)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(out, "\\u%04x", r)
			} else if r > 0x7f {
				writeUltravoxRealtimePythonJSONUnicodeEscape(out, r)
			} else {
				out.WriteRune(r)
			}
		}
	}
	out.WriteByte('"')
}

func ultravoxRealtimeNormalizePythonJSONNumber(token string) string {
	if token == "-0" {
		return "0"
	}
	if !strings.ContainsAny(token, ".eE") {
		return token
	}
	value, err := strconv.ParseFloat(token, 64)
	if err != nil {
		return token
	}
	if value == 0 {
		if math.Signbit(value) {
			return "-0.0"
		}
		return "0.0"
	}
	abs := math.Abs(value)
	if abs < 1e-4 || abs >= 1e16 {
		return strconv.FormatFloat(value, 'e', -1, 64)
	}
	normalized := strconv.FormatFloat(value, 'f', -1, 64)
	if !strings.Contains(normalized, ".") {
		normalized += ".0"
	}
	return normalized
}

func writeUltravoxRealtimePythonJSONUnicodeEscape(out *strings.Builder, r rune) {
	if r <= 0xffff {
		fmt.Fprintf(out, "\\u%04x", r)
		return
	}
	high, low := utf16.EncodeRune(r)
	fmt.Fprintf(out, "\\u%04x\\u%04x", high, low)
}

func ultravoxRealtimePythonJSONSpacing(value string) string {
	var out strings.Builder
	out.Grow(len(value) + 8)
	inString := false
	escaped := false
	for _, r := range value {
		out.WriteRune(r)
		if escaped {
			escaped = false
			continue
		}
		if r == '\\' && inString {
			escaped = true
			continue
		}
		if r == '"' {
			inString = !inString
			continue
		}
		if !inString && (r == ':' || r == ',') {
			out.WriteByte(' ')
		}
	}
	return out.String()
}

func (s *realtimeSession) handlePlaybackClearBufferEvent() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.emitEvent(llm.RealtimeEvent{Type: llm.RealtimeEventTypeSpeechStarted})
}

func (s *realtimeSession) handlePongEvent(float64) {
	_ = s.sendClientEvent(map[string]any{
		"type":      "ping",
		"timestamp": time.Since(ultravoxRealtimeMonotonicStart).Seconds(),
	})
}

type ultravoxRealtimeInputNormalizer struct {
	inputRate       uint32
	outputRate      uint32
	bufferStart     uint64
	totalInput      uint64
	nextOutputNumer uint64
	mono            []byte
	lastParticipant string
}

func (n *ultravoxRealtimeInputNormalizer) Normalize(frame *model.AudioFrame, sampleRate uint32) (*model.AudioFrame, error) {
	if frame == nil || sampleRate == 0 || len(frame.Data) == 0 {
		return nil, nil
	}
	if frame.SampleRate == 0 {
		return nil, errors.New("ultravox realtime audio input has zero sample rate")
	}
	mono, samplesPerChannel, err := ultravoxRealtimeDownmixInput(frame)
	if err != nil {
		return nil, err
	}
	if samplesPerChannel == 0 {
		return nil, nil
	}
	if frame.SampleRate == sampleRate {
		n.Reset()
		return &model.AudioFrame{
			Data:              mono,
			SampleRate:        sampleRate,
			NumChannels:       ultravoxRealtimeInputChannels,
			SamplesPerChannel: samplesPerChannel,
			ParticipantID:     frame.ParticipantID,
		}, nil
	}
	if n.inputRate != frame.SampleRate || n.outputRate != sampleRate {
		n.Reset()
		n.inputRate = frame.SampleRate
		n.outputRate = sampleRate
	}
	n.lastParticipant = frame.ParticipantID
	n.mono = append(n.mono, mono...)
	n.totalInput += uint64(samplesPerChannel)

	output := make([]byte, 0, int(uint64(samplesPerChannel)*uint64(sampleRate)/uint64(frame.SampleRate)+1)*2)
	for {
		sourceIndex := n.nextOutputNumer / uint64(n.outputRate)
		if sourceIndex >= n.totalInput {
			break
		}
		relative := sourceIndex - n.bufferStart
		offset := int(relative) * 2
		if offset+2 > len(n.mono) {
			break
		}
		output = append(output, n.mono[offset:offset+2]...)
		n.nextOutputNumer += uint64(n.inputRate)
	}
	n.dropConsumed()
	if len(output) == 0 {
		return nil, nil
	}
	return &model.AudioFrame{
		Data:              output,
		SampleRate:        sampleRate,
		NumChannels:       ultravoxRealtimeInputChannels,
		SamplesPerChannel: uint32(len(output) / 2),
		ParticipantID:     n.lastParticipant,
	}, nil
}

func (n *ultravoxRealtimeInputNormalizer) Reset() {
	n.inputRate = 0
	n.outputRate = 0
	n.bufferStart = 0
	n.totalInput = 0
	n.nextOutputNumer = 0
	n.mono = nil
	n.lastParticipant = ""
}

func (n *ultravoxRealtimeInputNormalizer) dropConsumed() {
	if n.outputRate == 0 {
		return
	}
	nextSource := n.nextOutputNumer / uint64(n.outputRate)
	if nextSource <= n.bufferStart {
		return
	}
	dropSamples := nextSource - n.bufferStart
	dropBytes := int(dropSamples) * 2
	if dropBytes > len(n.mono) {
		dropBytes = len(n.mono)
		dropSamples = uint64(dropBytes / 2)
	}
	n.mono = append([]byte(nil), n.mono[dropBytes:]...)
	n.bufferStart += dropSamples
}

func ultravoxRealtimeDownmixInput(frame *model.AudioFrame) ([]byte, uint32, error) {
	if len(frame.Data)%2 != 0 {
		return nil, 0, errors.New("ultravox realtime audio input must be 16-bit PCM")
	}
	if frame.NumChannels == 0 {
		return nil, 0, errors.New("ultravox realtime audio input has zero channels")
	}
	channels := int(frame.NumChannels)
	samplesPerChannel := int(frame.SamplesPerChannel)
	if samplesPerChannel == 0 {
		samplesPerChannel = (len(frame.Data) / 2) / channels
	}
	expectedBytes := samplesPerChannel * channels * 2
	if len(frame.Data) < expectedBytes {
		return nil, 0, errors.New("ultravox realtime audio input is shorter than declared sample count")
	}

	mono := make([]byte, samplesPerChannel*2)
	if channels == ultravoxRealtimeInputChannels {
		copy(mono, frame.Data[:expectedBytes])
		return mono, uint32(samplesPerChannel), nil
	}
	for sample := 0; sample < samplesPerChannel; sample++ {
		var sum int32
		for channel := 0; channel < channels; channel++ {
			offset := (sample*channels + channel) * 2
			sum += int32(int16(binary.LittleEndian.Uint16(frame.Data[offset:])))
		}
		binary.LittleEndian.PutUint16(mono[sample*2:], uint16(int16(sum/int32(channels))))
	}
	return mono, uint32(samplesPerChannel), nil
}
