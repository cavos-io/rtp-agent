package gradium

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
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
	defaultSTTModelEndpoint = "wss://api.gradium.ai/api/speech/asr"
	defaultSTTModelName     = "default"
	defaultSTTSampleRate    = 24000
	defaultSTTEncoding      = "pcm_s16le"
	defaultSTTBufferSeconds = 0.08
	defaultSTTVADThreshold  = 0.9
	defaultSTTVADBucket     = 2
	defaultSTTLanguage      = "en"
)

type STT struct {
	apiKey            string
	modelEndpoint     string
	modelName         string
	sampleRate        int
	encoding          string
	bufferSizeSeconds float64
	vadThreshold      float64
	vadBucket         *int
	vadFlush          bool
	temperature       *float64
	language          string
	dialWebsocket     gradiumSTTWebsocketDialer
	mu                sync.Mutex
	streams           map[*gradiumSTTStream]struct{}
}

type STTOption func(*STT)
type GradiumSTTUpdateOption func(*gradiumSTTUpdateOptions)

type gradiumSTTUpdateOptions struct {
	bufferSizeSeconds *float64
}

type gradiumSTTWebsocketDialer func(context.Context, string, http.Header) (*websocket.Conn, *http.Response, error)

func WithGradiumSTTModelEndpoint(endpoint string) STTOption {
	return func(s *STT) {
		if endpoint != "" {
			s.modelEndpoint = strings.TrimRight(endpoint, "/")
		}
	}
}

func WithGradiumSTTModelName(modelName string) STTOption {
	return func(s *STT) {
		if modelName != "" {
			s.modelName = modelName
		}
	}
}

func WithGradiumSTTLanguage(language string) STTOption {
	return func(s *STT) {
		if language != "" {
			s.language = language
		}
	}
}

func WithGradiumSTTTemperature(temperature float64) STTOption {
	return func(s *STT) {
		s.temperature = &temperature
	}
}

func WithGradiumSTTVADBucket(bucket *int) STTOption {
	return func(s *STT) {
		s.vadBucket = bucket
	}
}

func WithGradiumSTTVADFlush(enabled bool) STTOption {
	return func(s *STT) {
		s.vadFlush = enabled
	}
}

func WithGradiumSTTBufferSizeSeconds(seconds float64) STTOption {
	return func(s *STT) {
		if seconds > 0 {
			s.bufferSizeSeconds = seconds
		}
	}
}

func WithGradiumSTTUpdateBufferSizeSeconds(seconds float64) GradiumSTTUpdateOption {
	return func(opts *gradiumSTTUpdateOptions) {
		opts.bufferSizeSeconds = &seconds
	}
}

func withGradiumSTTWebsocketDialer(dialer gradiumSTTWebsocketDialer) STTOption {
	return func(s *STT) {
		if dialer != nil {
			s.dialWebsocket = dialer
		}
	}
}

func NewSTT(apiKey string, opts ...STTOption) *STT {
	bucket := defaultSTTVADBucket
	provider := &STT{
		apiKey:            resolveGradiumAPIKey(apiKey),
		modelEndpoint:     defaultSTTModelEndpoint,
		modelName:         defaultSTTModelName,
		sampleRate:        defaultSTTSampleRate,
		encoding:          defaultSTTEncoding,
		bufferSizeSeconds: defaultSTTBufferSeconds,
		vadThreshold:      defaultSTTVADThreshold,
		vadBucket:         &bucket,
		vadFlush:          true,
		language:          defaultSTTLanguage,
		dialWebsocket:     defaultGradiumSTTWebsocketDialer,
		streams:           make(map[*gradiumSTTStream]struct{}),
	}
	for _, opt := range opts {
		opt(provider)
	}
	return provider
}

func (s *STT) Label() string { return "gradium.STT" }
func (s *STT) Model() string { return "unknown" }
func (s *STT) Provider() string {
	return "Gradium"
}
func (s *STT) InputSampleRate() uint32 {
	return defaultSTTSampleRate
}
func (s *STT) Capabilities() stt.STTCapabilities {
	return stt.STTCapabilities{Streaming: true,
		ManualFlush: true, InterimResults: true, Diarization: false, OfflineRecognize: false}
}

func (s *STT) UpdateOptions(opts ...GradiumSTTUpdateOption) {
	var update gradiumSTTUpdateOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&update)
		}
	}

	var streams []*gradiumSTTStream
	s.mu.Lock()
	if update.bufferSizeSeconds != nil {
		s.bufferSizeSeconds = *update.bufferSizeSeconds
	}
	for stream := range s.streams {
		streams = append(streams, stream)
	}
	s.mu.Unlock()

	for _, stream := range streams {
		stream.updateOptions(update)
	}
}

func (s *STT) Stream(ctx context.Context, language string) (stt.RecognizeStream, error) {
	if err := validateGradiumAPIKey(s.apiKey); err != nil {
		return nil, err
	}

	streamLanguage := s.language
	if language != "" {
		streamLanguage = language
	}
	conn, _, err := s.dialWebsocket(ctx, s.modelEndpoint, buildGradiumSTTHeaders(s))
	if err != nil {
		return nil, fmt.Errorf("failed to dial gradium stt websocket: %w", err)
	}
	if err := writeGradiumSTTMessage(conn, buildGradiumSTTSetupForLanguage(s, streamLanguage)); err != nil {
		conn.Close()
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	stream := &gradiumSTTStream{
		provider:          s,
		conn:              conn,
		events:            make(chan *stt.SpeechEvent, 100),
		errCh:             make(chan error, 1),
		ctx:               streamCtx,
		cancel:            cancel,
		audioBStream:      gradiumSTTAudioByteStream(s.sampleRate),
		bufferSizeSeconds: s.bufferSizeSeconds,
		state: &gradiumSTTMessageState{
			language:       streamLanguage,
			vadBucket:      s.vadBucket,
			vadThreshold:   s.vadThreshold,
			vadFlush:       s.vadFlush,
			delayInTokens:  6,
			frameSize:      1920,
			bufferedText:   nil,
			remainingSteps: nil,
		},
	}
	s.registerStream(stream)
	go stream.readLoop(conn)
	return stream, nil
}

func (s *STT) registerStream(stream *gradiumSTTStream) {
	if s == nil || stream == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.streams == nil {
		s.streams = make(map[*gradiumSTTStream]struct{})
	}
	s.streams[stream] = struct{}{}
}

func (s *STT) unregisterStream(stream *gradiumSTTStream) {
	if s == nil || stream == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.streams, stream)
}

func defaultGradiumSTTWebsocketDialer(ctx context.Context, endpoint string, headers http.Header) (*websocket.Conn, *http.Response, error) {
	return websocket.DefaultDialer.DialContext(ctx, endpoint, headers)
}

func (s *STT) Recognize(ctx context.Context, frames []*model.AudioFrame, language string) (*stt.SpeechEvent, error) {
	return nil, fmt.Errorf("not implemented")
}

func buildGradiumSTTHeaders(s *STT) http.Header {
	headers := make(http.Header)
	headers.Set("x-api-key", s.apiKey)
	headers.Set("x-api-source", "livekit")
	return headers
}

func buildGradiumSTTSetup(s *STT) map[string]any {
	return buildGradiumSTTSetupForLanguage(s, s.language)
}

func buildGradiumSTTSetupForLanguage(s *STT, language string) map[string]any {
	jsonConfig := map[string]any{"language": language}
	if s.temperature != nil {
		jsonConfig["temp"] = *s.temperature
	}
	return map[string]any{
		"type":         "setup",
		"model_name":   s.modelName,
		"input_format": "pcm",
		"json_config":  jsonConfig,
	}
}

func buildGradiumSTTAudioMessage(audio []byte) map[string]any {
	return map[string]any{
		"type":  "audio",
		"audio": base64.StdEncoding.EncodeToString(audio),
	}
}

func buildGradiumSTTCloseMessage() map[string]any {
	return map[string]any{"terminate_session": true}
}

func writeGradiumSTTMessage(conn *websocket.Conn, message map[string]any) error {
	payload, err := json.Marshal(message)
	if err != nil {
		return err
	}
	return conn.WriteMessage(websocket.TextMessage, payload)
}

type gradiumSTTStream struct {
	provider        *STT
	conn            *websocket.Conn
	events          chan *stt.SpeechEvent
	errCh           chan error
	mu              sync.Mutex
	closed          bool
	startTimeOffset float64
	startTime       float64

	ctx    context.Context
	cancel context.CancelFunc
	state  *gradiumSTTMessageState

	audioBStream      *audio.AudioByteStream
	readMessage       func() (int, []byte, error)
	bufferSizeSeconds float64
	reconnectNext     bool
}

func (s *gradiumSTTStream) readLoop(conn *websocket.Conn) {
	closeEvents := true
	defer func() {
		if closeEvents {
			close(s.events)
		}
	}()
	for {
		msgType, message, err := s.readMessageData(conn)
		if err != nil {
			s.mu.Lock()
			stale := conn != nil && s.conn != conn
			s.mu.Unlock()
			if stale {
				closeEvents = false
				return
			}
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() && !s.isClosed() {
				continue
			}
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) || err == io.EOF {
				if !s.isClosed() {
					s.errCh <- inference.NewAPIStatusError("Gradium connection closed unexpectedly", gradiumSTTCloseStatusCode(err), "", err.Error())
				}
			} else {
				s.errCh <- err
			}
			return
		}
		if msgType != websocket.TextMessage {
			continue
		}
		s.mu.Lock()
		if conn != nil && s.conn != conn {
			s.mu.Unlock()
			closeEvents = false
			return
		}
		events, err := processGradiumSTTMessage(s.state, message, s.startTimeOffset)
		flushSilence := s.state.takeFlushSilenceRequest()
		s.mu.Unlock()
		if err != nil {
			s.errCh <- err
			return
		}
		if flushSilence {
			if err := s.writeVADFlushSilence(); err != nil {
				s.errCh <- err
				return
			}
		}
		for _, event := range events {
			s.events <- event
		}
	}
}

func (s *gradiumSTTStream) readMessageData(conn *websocket.Conn) (int, []byte, error) {
	if s.readMessage != nil {
		return s.readMessage()
	}
	return conn.ReadMessage()
}

func gradiumSTTCloseStatusCode(err error) int {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		return closeErr.Code
	}
	return -1
}

func (s *gradiumSTTStream) PushFrame(frame *model.AudioFrame) error {
	if frame == nil || len(frame.Data) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return io.ErrClosedPipe
	}
	if err := s.reconnectIfNeededLocked(); err != nil {
		return err
	}
	return s.writeAudioFramesLocked(s.audioBStream.Write(frame.Data))
}

func (s *gradiumSTTStream) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return io.ErrClosedPipe
	}
	if err := s.reconnectIfNeededLocked(); err != nil {
		return err
	}
	if err := s.writeAudioFramesLocked(s.audioBStream.Flush()); err != nil {
		return err
	}
	s.state.flushID++
	if err := writeGradiumSTTMessage(s.conn, map[string]any{"type": "flush", "flush_id": s.state.flushID}); err != nil {
		return err
	}
	if s.state.pendingFlushes == nil {
		s.state.pendingFlushes = make(map[int]bool)
	}
	s.state.pendingFlushes[s.state.flushID] = true
	return nil
}

func (s *gradiumSTTStream) updateOptions(update gradiumSTTUpdateOptions) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if update.bufferSizeSeconds != nil {
		s.bufferSizeSeconds = *update.bufferSizeSeconds
		s.reconnectNext = true
	}
}

func (s *gradiumSTTStream) reconnectIfNeededLocked() error {
	if !s.reconnectNext {
		return nil
	}
	if s.provider == nil {
		return io.ErrClosedPipe
	}
	language := defaultSTTLanguage
	if s.state != nil && s.state.language != "" {
		language = s.state.language
	}
	conn, _, err := s.provider.dialWebsocket(s.ctx, s.provider.modelEndpoint, buildGradiumSTTHeaders(s.provider))
	if err != nil {
		return inference.NewAPIConnectionError(fmt.Sprintf("failed to reconnect gradium stt websocket: %v", err))
	}
	if err := writeGradiumSTTMessage(conn, buildGradiumSTTSetupForLanguage(s.provider, language)); err != nil {
		conn.Close()
		return err
	}
	s.state.pendingFlushes = nil
	oldConn := s.conn
	s.conn = conn
	s.audioBStream = gradiumSTTAudioByteStream(s.provider.sampleRate)
	s.reconnectNext = false
	if oldConn != nil {
		_ = oldConn.Close()
	}
	go s.readLoop(conn)
	return nil
}

func (s *gradiumSTTStream) writeAudioFramesLocked(frames []*model.AudioFrame) error {
	for _, frame := range frames {
		if frame == nil || len(frame.Data) == 0 {
			continue
		}
		if err := writeGradiumSTTMessage(s.conn, buildGradiumSTTAudioMessage(frame.Data)); err != nil {
			_ = s.closeLocked()
			return err
		}
	}
	return nil
}

func (s *gradiumSTTStream) writeVADFlushSilence() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	delay := s.state.delayInTokens
	if delay == 0 {
		delay = 6
	}
	frameSize := s.state.frameSize
	if frameSize == 0 {
		frameSize = 1920
	}
	silence := make([]byte, frameSize*delay*2)
	return s.writeAudioFramesLocked(s.audioBStream.Write(silence))
}

func (s *gradiumSTTStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeLocked()
}

func (s *gradiumSTTStream) closeLocked() error {
	if s.closed {
		return nil
	}
	s.closed = true
	s.cancel()
	if s.conn != nil {
		_ = writeGradiumSTTMessage(s.conn, buildGradiumSTTCloseMessage())
		_ = s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	}
	if s.provider != nil {
		s.provider.unregisterStream(s)
	}
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}

func (s *gradiumSTTStream) isClosed() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *gradiumSTTStream) StartTimeOffset() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startTimeOffset
}

func (s *gradiumSTTStream) SetStartTimeOffset(offset float64) {
	if offset < 0 {
		panic("start_time_offset must be non-negative")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startTimeOffset = offset
}

func (s *gradiumSTTStream) StartTime() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startTime
}

func (s *gradiumSTTStream) SetStartTime(startTime float64) {
	if startTime < 0 {
		panic("start_time must be non-negative")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startTime = startTime
}

func gradiumSTTAudioByteStream(sampleRate int) *audio.AudioByteStream {
	if sampleRate <= 0 {
		sampleRate = defaultSTTSampleRate
	}
	return audio.NewAudioByteStream(uint32(sampleRate), 1, 1920)
}

func (s *gradiumSTTStream) Next() (*stt.SpeechEvent, error) {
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
	case <-s.ctx.Done():
		if s.isClosed() {
			return nil, io.EOF
		}
		return nil, s.ctx.Err()
	}
}

type gradiumSTTMessageState struct {
	flushID        int
	pendingFlushes map[int]bool
	language       string
	speaking       bool
	bufferedText   []string
	vadBucket      *int
	vadThreshold   float64
	vadFlush       bool
	delayInTokens  int
	frameSize      int
	remainingSteps *int
	flushSilence   bool
}

func processGradiumSTTMessage(state *gradiumSTTMessageState, payload []byte, startTimeOffset float64) ([]*stt.SpeechEvent, error) {
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, nil
	}
	msgType, _ := raw["type"].(string)
	switch msgType {
	case "text":
		text, _ := raw["text"].(string)
		if text == "" {
			return nil, nil
		}
		startS := float64Value(raw["start_s"])
		events := make([]*stt.SpeechEvent, 0, 2)
		if !state.speaking {
			state.speaking = true
			events = append(events, &stt.SpeechEvent{Type: stt.SpeechEventStartOfSpeech})
		}
		state.bufferedText = append(state.bufferedText, text)
		events = append(events, &stt.SpeechEvent{
			Type: stt.SpeechEventInterimTranscript,
			Alternatives: []stt.SpeechData{
				{
					Text:       text,
					Language:   state.language,
					Confidence: stt.DefaultTranscriptConfidence(text),
					StartTime:  startS + startTimeOffset,
				},
			},
		})
		return events, nil
	case "flushed":
		id, ok := intValue(raw["flush_id"])
		if !ok || !state.pendingFlushes[id] {
			return nil, nil
		}
		delete(state.pendingFlushes, id)
		return finalizeGradiumTranscript(state), nil
	case "step":
		return processGradiumSTTStep(state, raw), nil
	case "ready":
		if delay, ok := intValue(raw["delay_in_tokens"]); ok {
			state.delayInTokens = delay
		}
		if frameSize, ok := intValue(raw["frame_size"]); ok {
			state.frameSize = frameSize
		}
		return nil, nil
	case "end_text":
		return nil, nil
	default:
		return nil, nil
	}
}

func processGradiumSTTStep(state *gradiumSTTMessageState, raw map[string]any) []*stt.SpeechEvent {
	if !state.speaking || state.vadBucket == nil || *state.vadBucket == 0 {
		return nil
	}
	vad, ok := raw["vad"].([]any)
	if !ok || *state.vadBucket < 0 || *state.vadBucket >= len(vad) {
		return nil
	}
	bucket, ok := vad[*state.vadBucket].(map[string]any)
	if !ok {
		return nil
	}
	if float64Value(bucket["inactivity_prob"]) <= state.vadThreshold {
		state.remainingSteps = nil
		return nil
	}
	if state.remainingSteps == nil {
		delay := state.delayInTokens
		if delay == 0 {
			delay = 6
		}
		state.remainingSteps = &delay
		if state.vadFlush {
			state.flushSilence = true
		}
		return nil
	}
	*state.remainingSteps--
	if *state.remainingSteps > 0 {
		return nil
	}
	return finalizeGradiumTranscript(state)
}
func finalizeGradiumTranscript(state *gradiumSTTMessageState) []*stt.SpeechEvent {
	speaking := state.speaking
	state.speaking = false
	state.remainingSteps = nil
	text := strings.Join(state.bufferedText, " ")
	state.bufferedText = nil
	events := []*stt.SpeechEvent{
		{
			Type: stt.SpeechEventFinalTranscript,
			Alternatives: []stt.SpeechData{
				{Text: text, Language: state.language, Confidence: stt.DefaultTranscriptConfidence(text)},
			},
		},
	}
	if speaking {
		events = append(events, &stt.SpeechEvent{Type: stt.SpeechEventEndOfSpeech})
	}
	return events
}

func (state *gradiumSTTMessageState) takeFlushSilenceRequest() bool {
	if state == nil || !state.flushSilence {
		return false
	}
	state.flushSilence = false
	return true
}

func float64Value(value any) float64 {
	switch v := value.(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case json.Number:
		f, _ := v.Float64()
		return f
	default:
		return 0
	}
}

func intValue(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case json.Number:
		i, err := v.Int64()
		return int(i), err == nil
	default:
		return 0, false
	}
}

// Deprecated: use STT.
type GradiumSTT = STT

// Deprecated: use STTOption.
type GradiumSTTOption = STTOption

// Deprecated: use NewSTT.
func NewGradiumSTT(apiKey string, opts ...STTOption) *STT {
	return NewSTT(apiKey, opts...)
}
