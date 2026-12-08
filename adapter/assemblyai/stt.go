package assemblyai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio"
	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/inference"
	"github.com/cavos-io/rtp-agent/core/stt"
	"github.com/gorilla/websocket"
)

const (
	defaultAssemblyAIBaseURL        = "wss://streaming.assemblyai.com"
	defaultAssemblyAIEncoding       = "pcm_s16le"
	defaultAssemblyAISpeechModel    = "universal-streaming-english"
	defaultAssemblyAISampleRate     = 16000
	defaultAssemblyAIMinTurnSilence = 100
)

type STT struct {
	manualMode         bool
	mu                 sync.Mutex
	apiKey             string
	baseURL            string
	sampleRate         int
	encoding           string
	speechModel        string
	languageDetection  *bool
	endTurnConfidence  *float64
	minTurnSilence     *int
	maxTurnSilence     *int
	formatTurns        *bool
	continuousPartials *bool
	interruptionDelay  *int
	keytermsPrompt     []string
	prompt             string
	vadThreshold       *float64
	speakerLabels      *bool
	maxSpeakers        *int
	domain             string
	streams            map[*assemblyAISTTStream]struct{}
	closed             bool
}

type STTOption func(*STT)

func WithAssemblyAISTTManualMode(enabled bool) STTOption {
	return func(s *STT) { s.manualMode = enabled }
}
func (s *STT) supportsManualMode() bool {
	return s.manualMode && s.speechModel == "assemblyai-stt-3-7-realtime-agent" && (s.speakerLabels == nil || !*s.speakerLabels)
}

func WithAssemblyAISTTBaseURL(baseURL string) STTOption {
	return func(s *STT) {
		if baseURL != "" {
			s.baseURL = strings.TrimRight(baseURL, "/")
		}
	}
}

func WithAssemblyAISTTSampleRate(sampleRate int) STTOption {
	return func(s *STT) {
		if sampleRate > 0 {
			s.sampleRate = sampleRate
		}
	}
}

func WithAssemblyAISTTModel(model string) STTOption {
	return func(s *STT) {
		if model == "u3-pro" {
			model = "u3-rt-pro"
		}
		if model != "" {
			s.speechModel = model
		}
	}
}

func WithAssemblyAISTTMinTurnSilence(ms int) STTOption {
	return func(s *STT) {
		if ms > 0 {
			s.minTurnSilence = intPtr(ms)
		}
	}
}

func WithAssemblyAISTTMaxTurnSilence(ms int) STTOption {
	return func(s *STT) {
		if ms > 0 {
			s.maxTurnSilence = intPtr(ms)
		}
	}
}

func WithAssemblyAISTTEndOfTurnConfidenceThreshold(threshold float64) STTOption {
	return func(s *STT) {
		s.endTurnConfidence = &threshold
	}
}

func WithAssemblyAISTTFormatTurns(enabled bool) STTOption {
	return func(s *STT) {
		s.formatTurns = boolPtr(enabled)
	}
}

func WithAssemblyAISTTLanguageDetection(enabled bool) STTOption {
	return func(s *STT) {
		s.languageDetection = boolPtr(enabled)
	}
}

func WithAssemblyAISTTContinuousPartials(enabled bool) STTOption {
	return func(s *STT) {
		s.continuousPartials = boolPtr(enabled)
	}
}

func WithAssemblyAISTTInterruptionDelay(ms int) STTOption {
	return func(s *STT) {
		if ms >= 0 {
			s.interruptionDelay = intPtr(ms)
		}
	}
}

func WithAssemblyAISTTKeytermsPrompt(keyterms []string) STTOption {
	return func(s *STT) {
		s.keytermsPrompt = append([]string(nil), keyterms...)
	}
}

func WithAssemblyAISTTPrompt(prompt string) STTOption {
	return func(s *STT) {
		s.prompt = prompt
	}
}

func WithAssemblyAISTTVADThreshold(threshold float64) STTOption {
	return func(s *STT) {
		s.vadThreshold = &threshold
	}
}

func WithAssemblyAISTTSpeakerLabels(enabled bool) STTOption {
	return func(s *STT) {
		s.speakerLabels = boolPtr(enabled)
	}
}

func WithAssemblyAISTTMaxSpeakers(maxSpeakers int) STTOption {
	return func(s *STT) {
		if maxSpeakers > 0 {
			s.maxSpeakers = intPtr(maxSpeakers)
		}
	}
}

func WithAssemblyAISTTDomain(domain string) STTOption {
	return func(s *STT) {
		s.domain = domain
	}
}

func NewSTT(apiKey string, opts ...STTOption) *STT {
	if apiKey == "" {
		apiKey = os.Getenv("ASSEMBLYAI_API_KEY")
	}
	provider := &STT{
		apiKey:      apiKey,
		baseURL:     defaultAssemblyAIBaseURL,
		sampleRate:  defaultAssemblyAISampleRate,
		encoding:    defaultAssemblyAIEncoding,
		speechModel: defaultAssemblyAISpeechModel,
	}
	for _, opt := range opts {
		opt(provider)
	}
	if !provider.manualMode && provider.minTurnSilence == nil {
		provider.minTurnSilence = intPtr(defaultAssemblyAIMinTurnSilence)
	}
	if provider.speechModel == "u3-rt-pro" && provider.continuousPartials == nil {
		provider.continuousPartials = boolPtr(true)
	}
	return provider
}

func (s *STT) Label() string { return "assemblyai.STT" }
func (s *STT) Model() string { return s.speechModel }
func (s *STT) Provider() string {
	return "AssemblyAI"
}

func (s *STT) InputSampleRate() uint32 {
	if s == nil || s.sampleRate <= 0 {
		return defaultAssemblyAISampleRate
	}
	return uint32(s.sampleRate)
}

func (s *STT) Capabilities() stt.STTCapabilities {
	return stt.STTCapabilities{Streaming: true,
		ManualFlush: s.supportsManualMode(), InterimResults: true, Diarization: s.speakerLabels != nil && *s.speakerLabels, AlignedTranscript: "word", OfflineRecognize: false}
}

func (s *STT) UpdateOptions(opts ...STTOption) {
	if s == nil {
		return
	}
	s.mu.Lock()
	before := assemblyAIConfigSnapshotFromSTT(s)
	for _, opt := range opts {
		opt(s)
	}
	after := assemblyAIConfigSnapshotFromSTT(s)
	update := assemblyAIUpdateConfigurationMessage(before, after)
	streams := make([]*assemblyAISTTStream, 0, len(s.streams))
	if len(update) > 1 {
		for stream := range s.streams {
			streams = append(streams, stream)
		}
	}
	s.mu.Unlock()

	for _, stream := range streams {
		_ = stream.updateConfiguration(update)
	}
}

func (s *STT) registerStream(stream *assemblyAISTTStream) bool {
	if s == nil || stream == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if s.streams == nil {
		s.streams = map[*assemblyAISTTStream]struct{}{}
	}
	stream.owner = s
	s.streams[stream] = struct{}{}
	return true
}

func (s *STT) unregisterStream(stream *assemblyAISTTStream) {
	if s == nil || stream == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.streams, stream)
	if stream.owner == s {
		stream.owner = nil
	}
}

func (s *STT) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	streams := make([]*assemblyAISTTStream, 0, len(s.streams))
	for stream := range s.streams {
		streams = append(streams, stream)
	}
	s.streams = map[*assemblyAISTTStream]struct{}{}
	s.mu.Unlock()

	var closeErr error
	for _, stream := range streams {
		if err := stream.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	return closeErr
}

func (s *STT) Stream(ctx context.Context, language string) (stt.RecognizeStream, error) {
	if s.isClosed() {
		return nil, io.ErrClosedPipe
	}
	if err := s.validateStreamConfig(); err != nil {
		return nil, err
	}

	header := make(http.Header)
	header.Set("Authorization", s.apiKey)
	header.Set("Content-Type", "application/json")
	header.Set("User-Agent", "AssemblyAI/1.0 (integration=Livekit)")

	conn, _, err := websocket.DefaultDialer.DialContext(ctx, buildAssemblyAIStreamURL(s), header)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, context.Canceled
		}
		return nil, inference.NewAPIConnectionError(fmt.Sprintf("failed to dial AssemblyAI websocket: %v", err))
	}
	if s.isClosed() {
		conn.Close()
		return nil, io.ErrClosedPipe
	}

	stream := &assemblyAISTTStream{
		manualMode: s.manualMode,
		conn:       conn,
		events:     make(chan *stt.SpeechEvent, 10),
		errCh:      make(chan error, 1),
		state:      &assemblyAIStreamState{requireFormattedFinal: s.formatTurns != nil && *s.formatTurns},
		sampleRate: s.sampleRate,
		clock:      time.Now,
	}
	stream.writeBinary = stream.writeBinaryMessage
	stream.writeJSON = stream.writeJSONMessage
	stream.closeConn = stream.closeWebsocketConn
	stream.readMessage = stream.readWebsocketMessage
	if !s.registerStream(stream) {
		conn.Close()
		return nil, io.ErrClosedPipe
	}

	go stream.readLoop()

	return stream, nil
}

func (s *STT) isClosed() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *STT) Recognize(ctx context.Context, frames []*model.AudioFrame, language string) (*stt.SpeechEvent, error) {
	return nil, fmt.Errorf("assemblyai offline recognize is not implemented")
}

func (s *STT) validateStreamConfig() error {
	if s.apiKey == "" {
		return fmt.Errorf("AssemblyAI API key is required. Pass one in via the apiKey parameter, or set it as the ASSEMBLYAI_API_KEY environment variable")
	}
	if s.manualMode && !s.supportsManualMode() {
		return fmt.Errorf("AssemblyAI manual mode requires assemblyai-stt-3-7-realtime-agent with speaker labels disabled")
	}
	if s.speechModel != "u3-rt-pro" && s.speechModel != "assemblyai-stt-3-7-realtime-agent" {
		if s.prompt != "" {
			return fmt.Errorf("the prompt parameter is only supported with the u3-rt-pro model")
		}
		if s.continuousPartials != nil {
			return fmt.Errorf("the continuous_partials parameter is only supported with the u3-rt-pro model")
		}
		if s.interruptionDelay != nil {
			return fmt.Errorf("the interruption_delay parameter is only supported with the u3-rt-pro model")
		}
	}
	return nil
}

func buildAssemblyAIStreamURL(s *STT) string {
	u, err := url.Parse(strings.TrimRight(s.baseURL, "/") + "/v3/ws")
	if err != nil {
		return ""
	}
	q := u.Query()
	if s.manualMode {
		q.Set("mode", "manual")
	}
	q.Set("sample_rate", strconv.Itoa(s.sampleRate))
	q.Set("encoding", s.encoding)
	q.Set("speech_model", s.speechModel)
	if s.formatTurns != nil {
		q.Set("format_turns", strconv.FormatBool(*s.formatTurns))
	}
	if s.continuousPartials != nil {
		q.Set("continuous_partials", strconv.FormatBool(*s.continuousPartials))
	}
	if s.interruptionDelay != nil {
		q.Set("interruption_delay", strconv.Itoa(*s.interruptionDelay))
	}
	if s.endTurnConfidence != nil {
		q.Set("end_of_turn_confidence_threshold", strconv.FormatFloat(*s.endTurnConfidence, 'f', -1, 64))
	}
	if s.minTurnSilence != nil {
		q.Set("min_turn_silence", strconv.Itoa(*s.minTurnSilence))
	}
	if s.maxTurnSilence != nil {
		q.Set("max_turn_silence", strconv.Itoa(*s.maxTurnSilence))
	} else if s.speechModel == "u3-rt-pro" && s.minTurnSilence != nil {
		q.Set("max_turn_silence", strconv.Itoa(*s.minTurnSilence))
	}
	if len(s.keytermsPrompt) > 0 {
		if encoded, err := json.Marshal(s.keytermsPrompt); err == nil {
			q.Set("keyterms_prompt", string(encoded))
		}
	}
	if s.languageDetection != nil {
		q.Set("language_detection", strconv.FormatBool(*s.languageDetection))
	} else {
		q.Set("language_detection", strconv.FormatBool(strings.Contains(s.speechModel, "multilingual") || s.speechModel == "u3-rt-pro" || s.speechModel == "assemblyai-stt-3-7-realtime-agent"))
	}
	if s.prompt != "" {
		q.Set("prompt", s.prompt)
	}
	if s.vadThreshold != nil {
		q.Set("vad_threshold", strconv.FormatFloat(*s.vadThreshold, 'f', -1, 64))
	}
	if s.speakerLabels != nil {
		q.Set("speaker_labels", strconv.FormatBool(*s.speakerLabels))
	}
	if s.maxSpeakers != nil {
		q.Set("max_speakers", strconv.Itoa(*s.maxSpeakers))
	}
	if s.domain != "" {
		q.Set("domain", s.domain)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

type assemblyAIConfigSnapshot struct {
	endTurnConfidence  *float64
	minTurnSilence     *int
	maxTurnSilence     *int
	continuousPartials *bool
	interruptionDelay  *int
	keytermsPrompt     []string
	prompt             string
	vadThreshold       *float64
}

func assemblyAIConfigSnapshotFromSTT(s *STT) assemblyAIConfigSnapshot {
	return assemblyAIConfigSnapshot{
		endTurnConfidence:  cloneFloat64Ptr(s.endTurnConfidence),
		minTurnSilence:     cloneIntPtr(s.minTurnSilence),
		maxTurnSilence:     cloneIntPtr(s.maxTurnSilence),
		continuousPartials: cloneBoolPtr(s.continuousPartials),
		interruptionDelay:  cloneIntPtr(s.interruptionDelay),
		keytermsPrompt:     append([]string(nil), s.keytermsPrompt...),
		prompt:             s.prompt,
		vadThreshold:       cloneFloat64Ptr(s.vadThreshold),
	}
}

func assemblyAIUpdateConfigurationMessage(before, after assemblyAIConfigSnapshot) map[string]any {
	msg := map[string]any{"type": "UpdateConfiguration"}
	if !intPtrEqual(before.minTurnSilence, after.minTurnSilence) && after.minTurnSilence != nil {
		msg["min_turn_silence"] = *after.minTurnSilence
	}
	if !intPtrEqual(before.maxTurnSilence, after.maxTurnSilence) && after.maxTurnSilence != nil {
		msg["max_turn_silence"] = *after.maxTurnSilence
	}
	if !float64PtrEqual(before.endTurnConfidence, after.endTurnConfidence) && after.endTurnConfidence != nil {
		msg["end_of_turn_confidence_threshold"] = *after.endTurnConfidence
	}
	if before.prompt != after.prompt {
		msg["prompt"] = after.prompt
	}
	if !slices.Equal(before.keytermsPrompt, after.keytermsPrompt) {
		msg["keyterms_prompt"] = append([]string(nil), after.keytermsPrompt...)
	}
	if !float64PtrEqual(before.vadThreshold, after.vadThreshold) && after.vadThreshold != nil {
		msg["vad_threshold"] = *after.vadThreshold
	}
	if !boolPtrEqual(before.continuousPartials, after.continuousPartials) && after.continuousPartials != nil {
		msg["continuous_partials"] = *after.continuousPartials
	}
	if !intPtrEqual(before.interruptionDelay, after.interruptionDelay) && after.interruptionDelay != nil {
		msg["interruption_delay"] = *after.interruptionDelay
	}
	return msg
}

type assemblyAIWord struct {
	Text       string  `json:"text"`
	Start      int     `json:"start"`
	End        int     `json:"end"`
	Confidence float64 `json:"confidence"`
}

func assemblyAITimedStrings(words []assemblyAIWord, startTimeOffset float64) []stt.TimedString {
	if len(words) == 0 {
		return nil
	}
	timed := make([]stt.TimedString, 0, len(words))
	for _, word := range words {
		timed = append(timed, stt.TimedString{
			Text:            word.Text,
			StartTime:       float64(word.Start)/1000 + startTimeOffset,
			EndTime:         float64(word.End)/1000 + startTimeOffset,
			Confidence:      word.Confidence,
			StartTimeOffset: startTimeOffset,
		})
	}
	return timed
}

func (s *assemblyAISTTStream) ManualFlush() bool { return s.manualMode }

type assemblyAISTTStream struct {
	manualMode bool
	conn       *websocket.Conn
	events     chan *stt.SpeechEvent
	errCh      chan error
	mu         sync.Mutex
	closed     bool
	owner      *STT

	writeBinary func([]byte) error
	writeJSON   func(any) error
	closeConn   func() error
	readMessage func() (int, []byte, error)
	state       *assemblyAIStreamState
	sampleRate  int
	audioBuf    *audio.AudioByteStream
	clock       func() time.Time
}

type assemblyAIStreamState struct {
	mu                     sync.Mutex
	lastPreflightStartTime float64
	requireFormattedFinal  bool
	streamStartTime        *float64
	startTimeOffset        float64
	startTime              float64
	speechDuration         float64
}

type aaiResponse struct {
	Type            string           `json:"type"`
	MessageType     string           `json:"message_type"`
	Text            string           `json:"text"`
	Transcript      string           `json:"transcript"`
	Utterance       string           `json:"utterance"`
	Confidence      float64          `json:"confidence"`
	EndOfTurn       bool             `json:"end_of_turn"`
	TurnIsFormatted bool             `json:"turn_is_formatted"`
	Timestamp       *float64         `json:"timestamp"`
	Language        string           `json:"language_code"`
	SpeakerID       string           `json:"speaker_label"`
	Words           []assemblyAIWord `json:"words"`
	Error           string           `json:"error"`
}

func (s *assemblyAISTTStream) readLoop() {
	defer func() {
		if s.owner != nil {
			s.owner.unregisterStream(s)
		}
		close(s.events)
	}()
	for {
		_, message, err := s.readMessageData()
		if err != nil {
			if !s.isClosed() {
				var netErr net.Error
				if errors.As(err, &netErr) && netErr.Timeout() {
					continue
				}
				if closeErr, ok := err.(*websocket.CloseError); ok {
					s.errCh <- inference.NewAPIStatusError("AssemblyAI connection closed unexpectedly", closeErr.Code, "", err.Error())
				} else if err == io.EOF {
					s.errCh <- inference.NewAPIStatusError("AssemblyAI connection closed unexpectedly", -1, "", err.Error())
				} else {
					s.errCh <- err
				}
			}
			return
		}

		var resp aaiResponse
		if err := json.Unmarshal(message, &resp); err != nil {
			continue
		}

		if resp.Type == "Begin" || resp.MessageType == "SessionBegins" {
			continue
		}

		if resp.Type == "Termination" || resp.MessageType == "SessionTerminated" {
			return
		}

		for _, event := range assemblyAIRealtimeEvents(resp, s.state) {
			s.events <- event
		}
	}
}

func (s *assemblyAISTTStream) readMessageData() (int, []byte, error) {
	if s.readMessage != nil {
		return s.readMessage()
	}
	return s.readWebsocketMessage()
}

func (s *assemblyAISTTStream) readWebsocketMessage() (int, []byte, error) {
	if s.conn == nil {
		return 0, nil, io.ErrClosedPipe
	}
	return s.conn.ReadMessage()
}

func (s *assemblyAISTTStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *assemblyAISTTStream) StartTimeOffset() float64 {
	if s == nil || s.state == nil {
		return 0
	}
	return s.state.StartTimeOffset()
}

func (s *assemblyAISTTStream) SetStartTimeOffset(offset float64) {
	if s == nil {
		return
	}
	if s.state == nil {
		s.state = &assemblyAIStreamState{}
	}
	s.state.SetStartTimeOffset(offset)
}

func (s *assemblyAISTTStream) StartTime() float64 {
	if s == nil || s.state == nil {
		return 0
	}
	return s.state.StartTime()
}

func (s *assemblyAISTTStream) SetStartTime(startTime float64) {
	if s == nil {
		return
	}
	if s.state == nil {
		s.state = &assemblyAIStreamState{}
	}
	s.state.SetStartTime(startTime)
}

func assemblyAIRealtimeEvents(resp aaiResponse, state *assemblyAIStreamState) []*stt.SpeechEvent {
	if resp.Type == "SpeechStarted" {
		return []*stt.SpeechEvent{{
			Type:            stt.SpeechEventStartOfSpeech,
			SpeechStartTime: state.speechStartTime(resp.Timestamp),
		}}
	}
	if resp.Type == "Turn" || resp.MessageType == "PartialTranscript" || resp.MessageType == "FinalTranscript" {
		return assemblyAIRealtimeTranscriptEvents(resp, state)
	}
	return nil
}

func (state *assemblyAIStreamState) anchorStreamStart(startTime float64) {
	if state == nil {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.streamStartTime != nil {
		return
	}
	state.streamStartTime = &startTime
}

func (state *assemblyAIStreamState) speechStartTime(timestampMS *float64) *float64 {
	if state == nil || timestampMS == nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.streamStartTime == nil {
		return nil
	}
	startTime := *state.streamStartTime + *timestampMS/1000
	return &startTime
}

func (state *assemblyAIStreamState) StartTimeOffset() float64 {
	if state == nil {
		return 0
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.startTimeOffset
}

func (state *assemblyAIStreamState) SetStartTimeOffset(offset float64) {
	if state == nil {
		return
	}
	if offset < 0 {
		panic("start_time_offset must be non-negative")
	}
	state.mu.Lock()
	state.startTimeOffset = offset
	state.mu.Unlock()
}

func (state *assemblyAIStreamState) StartTime() float64 {
	if state == nil {
		return 0
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.startTime
}

func (state *assemblyAIStreamState) SetStartTime(startTime float64) {
	if state == nil {
		return
	}
	if startTime < 0 {
		panic("start_time must be non-negative")
	}
	state.mu.Lock()
	state.startTime = startTime
	state.mu.Unlock()
}

func (state *assemblyAIStreamState) addSpeechDuration(duration float64) {
	if state == nil || duration <= 0 {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	state.speechDuration += duration
}

func (state *assemblyAIStreamState) recognitionUsageEvent() *stt.SpeechEvent {
	if state == nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.speechDuration <= 0 {
		return nil
	}
	duration := state.speechDuration
	state.speechDuration = 0
	return &stt.SpeechEvent{
		Type:             stt.SpeechEventRecognitionUsage,
		RecognitionUsage: &stt.RecognitionUsage{AudioDuration: duration},
	}
}

func assemblyAIRealtimeTranscriptEvent(resp aaiResponse) *stt.SpeechEvent {
	events := assemblyAIRealtimeTranscriptEvents(resp, &assemblyAIStreamState{})
	for _, event := range events {
		if event.Type == stt.SpeechEventFinalTranscript {
			return event
		}
	}
	if len(events) > 0 {
		return events[0]
	}
	return nil
}

func assemblyAIRealtimeTranscriptEvents(resp aaiResponse, state *assemblyAIStreamState) []*stt.SpeechEvent {
	if state == nil {
		state = &assemblyAIStreamState{}
	}
	startTimeOffset := state.StartTimeOffset()
	if resp.MessageType == "PartialTranscript" {
		if text := assemblyAIResponseText(resp); text != "" {
			return []*stt.SpeechEvent{assemblyAITranscriptEvent(stt.SpeechEventInterimTranscript, resp, text, assemblyAITimedStrings(resp.Words, startTimeOffset), 0, 0)}
		}
		return nil
	}
	if resp.MessageType == "FinalTranscript" {
		if text := assemblyAIResponseText(resp); text != "" {
			return []*stt.SpeechEvent{assemblyAITranscriptEvent(stt.SpeechEventFinalTranscript, resp, text, assemblyAITimedStrings(resp.Words, startTimeOffset), 0, 0)}
		}
		return nil
	}

	words := assemblyAITimedStrings(resp.Words, startTimeOffset)
	startTime, endTime := assemblyAIWordTimeRange(words)
	events := make([]*stt.SpeechEvent, 0, 4)
	if len(words) > 0 {
		events = append(events, assemblyAITranscriptEvent(stt.SpeechEventInterimTranscript, resp, assemblyAITextFromTimedWords(words), words, startTime, endTime))
	}
	if resp.Utterance != "" {
		if state.lastPreflightStartTime == 0 {
			state.lastPreflightStartTime = startTime
		}
		utteranceWords := assemblyAIWordsFromStart(words, state.lastPreflightStartTime)
		events = append(events, assemblyAITranscriptEvent(stt.SpeechEventPreflightTranscript, resp, resp.Utterance, utteranceWords, state.lastPreflightStartTime, endTime))
		state.lastPreflightStartTime = endTime
	}
	if resp.EndOfTurn && (!state.requireFormattedFinal || resp.TurnIsFormatted) {
		text := resp.Transcript
		if text == "" {
			text = resp.Text
		}
		if text != "" {
			events = append(events, assemblyAITranscriptEvent(stt.SpeechEventFinalTranscript, resp, text, words, startTime, endTime))
		}
		events = append(events, &stt.SpeechEvent{Type: stt.SpeechEventEndOfSpeech})
		if usage := state.recognitionUsageEvent(); usage != nil {
			events = append(events, usage)
		}
		state.lastPreflightStartTime = 0
	}
	return events
}

func assemblyAIResponseText(resp aaiResponse) string {
	text := resp.Text
	if text == "" {
		text = resp.Transcript
	}
	return text
}

func assemblyAITranscriptEvent(eventType stt.SpeechEventType, resp aaiResponse, text string, words []stt.TimedString, startTime float64, endTime float64) *stt.SpeechEvent {
	confidence := assemblyAIConfidence(resp.Confidence, words)

	return &stt.SpeechEvent{
		Type: eventType,
		Alternatives: []stt.SpeechData{
			{
				Language:   assemblyAILanguage(resp.Language),
				Text:       text,
				StartTime:  startTime,
				EndTime:    endTime,
				Confidence: confidence,
				Words:      words,
				SpeakerID:  assemblyAISpeakerID(resp.SpeakerID),
			},
		},
	}
}

func assemblyAIConfidence(respConfidence float64, words []stt.TimedString) float64 {
	if respConfidence != 0 || len(words) == 0 {
		return respConfidence
	}
	var confidence float64
	for _, word := range words {
		confidence += word.Confidence
	}
	return confidence / float64(len(words))
}

func assemblyAIWordTimeRange(words []stt.TimedString) (float64, float64) {
	if len(words) == 0 {
		return 0, 0
	}
	return words[0].StartTime, words[len(words)-1].EndTime
}

func assemblyAITextFromTimedWords(words []stt.TimedString) string {
	parts := make([]string, 0, len(words))
	for _, word := range words {
		parts = append(parts, word.Text)
	}
	return strings.Join(parts, " ")
}

func assemblyAIWordsFromStart(words []stt.TimedString, startTime float64) []stt.TimedString {
	if len(words) == 0 {
		return nil
	}
	filtered := make([]stt.TimedString, 0, len(words))
	for _, word := range words {
		if word.StartTime >= startTime {
			filtered = append(filtered, word)
		}
	}
	return filtered
}

func assemblyAILanguage(language string) string {
	if language == "" {
		return "en"
	}
	return language
}

func assemblyAISpeakerID(speakerID string) string {
	if speakerID == "" || speakerID == "UNKNOWN" {
		return ""
	}
	return speakerID
}

func intPtr(value int) *int {
	return &value
}

func boolPtr(value bool) *bool {
	return &value
}

func cloneIntPtr(value *int) *int {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneBoolPtr(value *bool) *bool {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneFloat64Ptr(value *float64) *float64 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func intPtrEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func boolPtrEqual(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func float64PtrEqual(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (s *assemblyAISTTStream) PushFrame(frame *model.AudioFrame) error {
	if frame == nil || len(frame.Data) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return io.ErrClosedPipe
	}

	if s.audioBuf == nil {
		s.audioBuf = newAssemblyAISTTAudioByteStream(s, frame)
	}
	for _, chunk := range s.audioBuf.Push(frame.Data) {
		s.anchorStreamStart()
		if err := s.writeBinaryData(chunk.Data); err != nil {
			s.closed = true
			_ = s.closeConnection()
			return err
		}
		s.state.addSpeechDuration(audio.CalculateFrameDuration(chunk))
	}
	return nil
}

func (s *assemblyAISTTStream) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return io.ErrClosedPipe
	}
	// Full 50ms frames have already been sent. Keep a subminimum tail for
	// the next write, as AssemblyAI rejects short standalone packets.
	if s.manualMode {
		return s.writeJSONData(map[string]string{"type": "ForceEndpoint"})
	}
	if s.audioBuf == nil {
		return nil
	}
	for _, chunk := range s.audioBuf.Flush() {
		s.anchorStreamStart()
		if err := s.writeBinaryData(chunk.Data); err != nil {
			s.closed = true
			_ = s.closeConnection()
			return err
		}
		s.state.addSpeechDuration(audio.CalculateFrameDuration(chunk))
	}
	return nil
}

func (s *assemblyAISTTStream) anchorStreamStart() {
	if s.state == nil {
		return
	}
	clock := s.clock
	if clock == nil {
		clock = time.Now
	}
	now := float64(clock().UnixNano()) / float64(time.Second)
	s.state.anchorStreamStart(now)
}

func newAssemblyAISTTAudioByteStream(s *assemblyAISTTStream, frame *model.AudioFrame) *audio.AudioByteStream {
	sampleRate := uint32(s.sampleRate)
	if frame.SampleRate > 0 {
		sampleRate = frame.SampleRate
	}
	if sampleRate == 0 {
		sampleRate = defaultAssemblyAISampleRate
	}
	numChannels := frame.NumChannels
	if numChannels == 0 {
		numChannels = 1
	}
	return audio.NewAudioByteStream(sampleRate, numChannels, sampleRate/20)
}

func (s *assemblyAISTTStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	_ = s.writeJSONData(map[string]string{"type": "Terminate"})
	return s.closeConnection()
}

func (s *assemblyAISTTStream) ForceEndpoint() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return io.ErrClosedPipe
	}
	return s.writeJSONData(map[string]string{"type": "ForceEndpoint"})
}

func (s *assemblyAISTTStream) updateConfiguration(message map[string]any) error {
	if len(message) <= 1 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return io.ErrClosedPipe
	}
	return s.writeJSONData(message)
}

func (s *assemblyAISTTStream) writeBinaryData(data []byte) error {
	if s.writeBinary != nil {
		return s.writeBinary(data)
	}
	return s.writeBinaryMessage(data)
}

func (s *assemblyAISTTStream) writeBinaryMessage(data []byte) error {
	if s.conn == nil {
		return io.ErrClosedPipe
	}
	return s.conn.WriteMessage(websocket.BinaryMessage, data)
}

func (s *assemblyAISTTStream) writeJSONData(message any) error {
	if s.writeJSON != nil {
		return s.writeJSON(message)
	}
	return s.writeJSONMessage(message)
}

func (s *assemblyAISTTStream) writeJSONMessage(message any) error {
	if s.conn == nil {
		return io.ErrClosedPipe
	}
	return s.conn.WriteJSON(message)
}

func (s *assemblyAISTTStream) closeConnection() error {
	if s.closeConn != nil {
		return s.closeConn()
	}
	return s.closeWebsocketConn()
}

func (s *assemblyAISTTStream) closeWebsocketConn() error {
	if s.conn == nil {
		return nil
	}
	return s.conn.Close()
}

func (s *assemblyAISTTStream) Next() (*stt.SpeechEvent, error) {
	if s.isClosed() {
		return nil, io.EOF
	}

	select {
	case event, ok := <-s.events:
		if !ok {
			select {
			case err := <-s.errCh:
				return nil, err
			default:
				return nil, io.EOF
			}
		}
		return event, nil
	case err := <-s.errCh:
		select {
		case event, ok := <-s.events:
			if ok {
				return event, nil
			}
		default:
		}
		return nil, err
	}
}

// Deprecated: use STT.
type AssemblyAISTT = STT

// Deprecated: use STTOption.
type AssemblyAISTTOption = STTOption

// Deprecated: use NewSTT.
func NewAssemblyAISTT(apiKey string, opts ...STTOption) *STT {
	return NewSTT(apiKey, opts...)
}
