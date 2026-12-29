package elevenlabs

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	coreaudio "github.com/cavos-io/rtp-agent/core/audio"
	"github.com/cavos-io/rtp-agent/core/audio/codecs"
	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/inference"
	"github.com/cavos-io/rtp-agent/core/tts"
	"github.com/cavos-io/rtp-agent/library/logger"
	"github.com/cavos-io/rtp-agent/library/tokenize"
	langutil "github.com/cavos-io/rtp-agent/library/utils/language"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const (
	defaultElevenLabsBaseURL           = "https://api.elevenlabs.io/v1"
	defaultElevenLabsInactivityTimeout = 180
	defaultElevenLabsStreamTimeout     = 0
	defaultElevenLabsSynthesizeTimeout = 30 * time.Second
)

var (
	elevenLabsDialogueKeepAliveInterval = 10 * time.Second
	elevenLabsPrewarmRetryDelay         = time.Second
	elevenLabsPrewarmMaxRetryDelay      = 30 * time.Second
)

func isElevenLabsDialogueModel(model string) bool {
	return strings.HasPrefix(model, "eleven_v3") || strings.HasPrefix(model, "eleven_v4")
}

func elevenLabsDialogueIgnoredOptions(t *TTS) []string {
	if !isElevenLabsDialogueModel(t.modelID) {
		return nil
	}
	var ignored []string
	if len(t.chunkLengthSchedule) > 0 {
		ignored = append(ignored, "chunk_length_schedule")
	}
	if t.streamingLatency != nil {
		ignored = append(ignored, "streaming_latency")
	}
	if t.enableSSMLParsing {
		ignored = append(ignored, "enable_ssml_parsing")
	}
	if t.applyLanguageTextNormalization != nil {
		ignored = append(ignored, "apply_language_text_normalization")
	}
	if settings := t.voiceSettings; settings != nil {
		ignored = append(ignored, "voice_settings.similarity_boost")
		if settings.Style != nil {
			ignored = append(ignored, "voice_settings.style")
		}
		if settings.Speed != nil {
			ignored = append(ignored, "voice_settings.speed")
		}
		if settings.UseSpeakerBoost != nil {
			ignored = append(ignored, "voice_settings.use_speaker_boost")
		}
	}
	return ignored
}

func warnIfElevenLabsDialogueModelIgnoresOptions(t *TTS) {
	if ignored := elevenLabsDialogueIgnoredOptions(t); len(ignored) > 0 {
		logger.Logger.Warnw("ElevenLabs text-to-dialogue model ignores unsupported options", nil,
			"model", t.modelID, "ignored", strings.Join(ignored, ", "))
	}
}

type elevenLabsDialogueClock struct {
	offsetMs float64
	oggTail  []byte
}

func (c *elevenLabsDialogueClock) advance(encoding string, sampleRate int, audio []byte, alignment *elevenLabsAlignment) {
	if len(audio) == 0 {
		return
	}
	format := strings.Split(encoding, "_")
	if format[0] == "pcm" && sampleRate > 0 {
		c.offsetMs += float64(len(audio)) / float64(2*sampleRate) * 1000
		return
	}
	if format[0] == "mp3" && len(format) == 3 {
		if kbps, err := strconv.Atoi(format[2]); err == nil && kbps > 0 {
			c.offsetMs += float64(len(audio)) * 8 / float64(kbps)
			return
		}
	}
	if starts, durations := alignment.starts(), alignment.durations(); len(starts) > 0 && len(durations) > 0 {
		c.offsetMs += float64(starts[len(starts)-1] + durations[len(durations)-1])
	}
	if format[0] == "opus" {
		endMs, found, tail := elevenLabsOggEndMs(append(c.oggTail, audio...))
		c.oggTail = tail
		if found && endMs > c.offsetMs {
			c.offsetMs = endMs
		}
	}
}

func elevenLabsOggEndMs(data []byte) (float64, bool, []byte) {
	endMs, found := 0.0, false
	pos := 0
	for len(data)-pos >= 27 {
		headerLen := 27 + int(data[pos+26])
		if len(data)-pos < headerLen {
			break
		}
		pageLen := headerLen
		for _, segment := range data[pos+27 : pos+headerLen] {
			pageLen += int(segment)
		}
		if len(data)-pos < pageLen {
			break
		}
		// opus granule positions count 48 kHz samples
		if granule := int64(binary.LittleEndian.Uint64(data[pos+6 : pos+14])); granule > 0 {
			endMs, found = float64(granule)/48, true
		}
		pos += pageLen
	}
	return endMs, found, append([]byte(nil), data[pos:]...)
}

func (t *TTS) Prewarm() {
	if t == nil || validateElevenLabsAPIKey(t.apiKey) != nil {
		return
	}
	t.mu.Lock()
	ctx := t.streamConnCtx
	if t.closed || t.prewarming || ctx == nil {
		t.mu.Unlock()
		return
	}
	t.prewarming = true
	t.mu.Unlock()
	go t.runPrewarm(ctx)
}

func (t *TTS) runPrewarm(ctx context.Context) {
	defer func() {
		t.mu.Lock()
		t.prewarming = false
		t.mu.Unlock()
	}()
	delay := elevenLabsPrewarmRetryDelay
	for ctx.Err() == nil {
		conn := t.currentConnection(ctx, buildElevenLabsStreamURL(t), t.streamHeader())
		if _, err := conn.wait(ctx); err != nil {
			var statusErr *inference.APIStatusError
			if errors.As(err, &statusErr) && !statusErr.Retryable {
				logger.Logger.Warnw("ElevenLabs prewarm stopped after non-retryable API error", err, "status_code", statusErr.StatusCode)
				return
			}
		} else {
			if !isElevenLabsDialogueModel(t.modelID) {
				return
			}
			openedAt := time.Now()
			<-conn.ctx.Done()
			if time.Since(openedAt) >= delay {
				delay = elevenLabsPrewarmRetryDelay
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, elevenLabsPrewarmMaxRetryDelay)
	}
}

type TTS struct {
	tts.MetricsEmitter

	mu                             sync.Mutex
	apiKey                         string
	baseURL                        string
	voiceID                        string
	modelID                        string
	encoding                       string
	sampleRate                     int
	language                       string
	enableSSMLParsing              bool
	chunkLengthSchedule            []int
	voiceSettings                  *ElevenLabsVoiceSettings
	voiceParameters                map[string]any
	streamingLatency               *int
	inactivityTimeout              int
	enableLogging                  bool
	pronunciationDictionaries      []ElevenLabsPronunciationDictionaryLocator
	autoMode                       *bool
	autoModeExplicit               bool
	syncAlignment                  bool
	applyTextNormalization         string
	applyLanguageTextNormalization *bool
	preferredAlignment             string
	streamResponseTimeout          time.Duration
	streamConnectionRefresh        bool
	streams                        map[*elevenLabsStream]struct{}
	chunkedStreams                 map[*elevenLabsChunkedStream]struct{}
	currentStreamConn              *elevenLabsTTSConnection
	streamConnCtx                  context.Context
	streamConnCancel               context.CancelFunc
	prewarming                     bool
	closed                         bool
}

type TTSOption func(*TTS)

type ElevenLabsVoiceSettings struct {
	Stability       float64
	SimilarityBoost float64
	Style           *float64
	Speed           *float64
	UseSpeakerBoost *bool
}

type ElevenLabsPronunciationDictionaryLocator struct {
	PronunciationDictionaryID string
	VersionID                 string
}

type ElevenLabsVoice struct {
	ID       string
	Name     string
	Category string
}

func WithElevenLabsVoiceID(voiceID string) TTSOption {
	return func(t *TTS) {
		if voiceID != "" {
			t.voiceID = voiceID
		}
	}
}

func WithElevenLabsModel(modelID string) TTSOption {
	return func(t *TTS) {
		if modelID != "" {
			t.modelID = modelID
		}
	}
}

func WithElevenLabsBaseURL(baseURL string) TTSOption {
	return func(t *TTS) {
		if baseURL != "" {
			t.baseURL = strings.TrimRight(baseURL, "/")
		}
	}
}

func WithElevenLabsLanguage(language string) TTSOption {
	return func(t *TTS) {
		t.language = langutil.NormalizeLanguage(language)
	}
}

func WithElevenLabsEnableSSMLParsing(enable bool) TTSOption {
	return func(t *TTS) {
		t.enableSSMLParsing = enable
	}
}

func WithElevenLabsEncoding(encoding string) TTSOption {
	return func(t *TTS) {
		if encoding != "" {
			t.encoding = encoding
			t.sampleRate = elevenLabsSampleRate(encoding)
		}
	}
}

func WithElevenLabsChunkLengthSchedule(schedule []int) TTSOption {
	return func(t *TTS) {
		t.chunkLengthSchedule = append([]int(nil), schedule...)
	}
}

func WithElevenLabsVoiceSettings(settings ElevenLabsVoiceSettings) TTSOption {
	return func(t *TTS) {
		copied := settings
		t.voiceSettings = &copied
		t.streamConnectionRefresh = true
	}
}

func WithElevenLabsVoiceParameters(parameters map[string]any) TTSOption {
	return func(t *TTS) {
		t.voiceParameters = maps.Clone(parameters)
		t.streamConnectionRefresh = true
	}
}

func WithElevenLabsStreamingLatency(latency int) TTSOption {
	return func(t *TTS) {
		t.streamingLatency = &latency
	}
}

func WithElevenLabsInactivityTimeout(timeoutSeconds int) TTSOption {
	return func(t *TTS) {
		if timeoutSeconds > 0 {
			t.inactivityTimeout = timeoutSeconds
		}
	}
}

func WithElevenLabsStreamResponseTimeout(timeout time.Duration) TTSOption {
	return func(t *TTS) {
		if timeout >= 0 {
			t.streamResponseTimeout = timeout
		}
	}
}

func WithElevenLabsEnableLogging(enabled bool) TTSOption {
	return func(t *TTS) {
		t.enableLogging = enabled
	}
}

func WithElevenLabsPronunciationDictionaries(locators []ElevenLabsPronunciationDictionaryLocator) TTSOption {
	return func(t *TTS) {
		t.pronunciationDictionaries = append([]ElevenLabsPronunciationDictionaryLocator(nil), locators...)
		t.streamConnectionRefresh = true
	}
}

func WithElevenLabsAutoMode(enabled bool) TTSOption {
	return func(t *TTS) {
		t.autoMode = &enabled
		t.autoModeExplicit = true
	}
}

func WithElevenLabsSyncAlignment(enabled bool) TTSOption {
	return func(t *TTS) {
		t.syncAlignment = enabled
	}
}

func WithElevenLabsApplyTextNormalization(mode string) TTSOption {
	return func(t *TTS) {
		if mode == "auto" || mode == "on" || mode == "off" {
			t.applyTextNormalization = mode
		}
	}
}

func WithElevenLabsApplyLanguageTextNormalization(enabled bool) TTSOption {
	return func(t *TTS) {
		t.applyLanguageTextNormalization = &enabled
	}
}

func WithElevenLabsPreferredAlignment(alignment string) TTSOption {
	return func(t *TTS) {
		if alignment == "normalized" || alignment == "original" {
			t.preferredAlignment = alignment
		}
	}
}

func NewTTS(apiKey string, voiceID string, modelID string, opts ...TTSOption) (*TTS, error) {
	if voiceID == "" {
		voiceID = "hpp4J3VqNfWAUOO0d1Us"
	}
	if modelID == "" {
		modelID = "eleven_turbo_v2_5"
	}
	streamConnCtx, streamConnCancel := context.WithCancel(context.Background())
	provider := &TTS{
		apiKey:                 resolveElevenLabsAPIKey(apiKey),
		baseURL:                defaultElevenLabsBaseURL,
		voiceID:                voiceID,
		modelID:                modelID,
		encoding:               "mp3_22050_32",
		sampleRate:             22050,
		inactivityTimeout:      defaultElevenLabsInactivityTimeout,
		streamResponseTimeout:  defaultElevenLabsStreamTimeout,
		enableLogging:          true,
		syncAlignment:          true,
		applyTextNormalization: "auto",
		streamConnCtx:          streamConnCtx,
		streamConnCancel:       streamConnCancel,
		chunkedStreams:         make(map[*elevenLabsChunkedStream]struct{}),
	}
	for _, opt := range opts {
		opt(provider)
	}
	sampleRate, err := parseElevenLabsSampleRate(provider.encoding)
	if err != nil {
		streamConnCancel()
		return nil, err
	}
	provider.sampleRate = sampleRate
	provider.streamConnectionRefresh = false
	if !provider.autoModeExplicit {
		autoMode := len(provider.chunkLengthSchedule) == 0
		provider.autoMode = &autoMode
	}
	warnIfElevenLabsDialogueModelIgnoresOptions(provider)
	return provider, nil
}

func (t *TTS) Label() string { return "elevenlabs.TTS" }
func (t *TTS) Capabilities() tts.TTSCapabilities {
	return tts.TTSCapabilities{Streaming: true, AlignedTranscript: t.syncAlignment}
}
func (t *TTS) SampleRate() int  { return t.sampleRate }
func (t *TTS) NumChannels() int { return 1 }
func (t *TTS) Model() string    { return t.modelID }
func (t *TTS) Provider() string { return "ElevenLabs" }

func (t *TTS) Close() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	t.closed = true
	streams := make([]*elevenLabsStream, 0, len(t.streams))
	for stream := range t.streams {
		streams = append(streams, stream)
	}
	chunkedStreams := make([]*elevenLabsChunkedStream, 0, len(t.chunkedStreams))
	for stream := range t.chunkedStreams {
		chunkedStreams = append(chunkedStreams, stream)
	}
	t.streams = nil
	t.chunkedStreams = nil
	currentConn := t.currentStreamConn
	t.currentStreamConn = nil
	streamConnCancel := t.streamConnCancel
	t.streamConnCtx = nil
	t.streamConnCancel = nil
	t.mu.Unlock()

	if streamConnCancel != nil {
		streamConnCancel()
	}
	var closeErr error
	for _, stream := range streams {
		if err := stream.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	for _, stream := range chunkedStreams {
		if err := stream.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if currentConn != nil {
		if err := currentConn.close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	return closeErr
}

func (t *TTS) isClosed() bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

func (t *TTS) registerStream(stream *elevenLabsStream) bool {
	if t == nil || stream == nil {
		return false
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		_ = stream.Close()
		return false
	}
	if t.streams == nil {
		t.streams = make(map[*elevenLabsStream]struct{})
	}
	t.streams[stream] = struct{}{}
	t.mu.Unlock()
	return true
}

func (t *TTS) unregisterStream(stream *elevenLabsStream) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.streams, stream)
}

func (t *TTS) registerChunkedStream(stream *elevenLabsChunkedStream) bool {
	if t == nil || stream == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	if t.chunkedStreams == nil {
		t.chunkedStreams = make(map[*elevenLabsChunkedStream]struct{})
	}
	t.chunkedStreams[stream] = struct{}{}
	return true
}

func (t *TTS) unregisterChunkedStream(stream *elevenLabsChunkedStream) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.chunkedStreams, stream)
}

func (t *TTS) UpdateOptions(opts ...TTSOption) {
	before := t.connectionKey()
	t.streamConnectionRefresh = false
	for _, opt := range opts {
		opt(t)
	}
	after := t.connectionKey()
	if before.modelID != after.modelID {
		warnIfElevenLabsDialogueModelIgnoresOptions(t)
	}
	refresh := t.streamConnectionRefresh
	t.streamConnectionRefresh = false
	if refresh || before != after {
		t.mu.Lock()
		currentConn := t.currentStreamConn
		t.currentStreamConn = nil
		t.mu.Unlock()
		if currentConn != nil {
			currentConn.markNonCurrent()
		}
	}
}

type elevenLabsTTSConnectionKey struct {
	baseURL                   string
	voiceID                   string
	modelID                   string
	language                  string
	enableSSMLParsing         bool
	inactivityTimeout         int
	enableLogging             bool
	autoMode                  string
	syncAlignment             bool
	textNormalization         string
	languageTextNormalization string
	preferredAlignment        string
	voiceSettings             string
	voiceParameters           string
	dictionaries              string
	chunkSchedule             string
}

func (t *TTS) connectionKey() elevenLabsTTSConnectionKey {
	if t == nil {
		return elevenLabsTTSConnectionKey{}
	}
	autoMode := "<nil>"
	if t.autoMode != nil {
		autoMode = strconv.FormatBool(*t.autoMode)
	}
	languageTextNormalization := "<nil>"
	if t.applyLanguageTextNormalization != nil {
		languageTextNormalization = strconv.FormatBool(*t.applyLanguageTextNormalization)
	}
	return elevenLabsTTSConnectionKey{
		baseURL:                   t.baseURL,
		voiceID:                   t.voiceID,
		modelID:                   t.modelID,
		language:                  t.language,
		enableSSMLParsing:         t.enableSSMLParsing,
		inactivityTimeout:         t.inactivityTimeout,
		enableLogging:             t.enableLogging,
		autoMode:                  autoMode,
		syncAlignment:             t.syncAlignment,
		textNormalization:         t.applyTextNormalization,
		languageTextNormalization: languageTextNormalization,
		preferredAlignment:        t.preferredAlignment,
		voiceSettings:             fmt.Sprintf("%#v", t.voiceSettings),
		voiceParameters:           fmt.Sprint(t.voiceParameters),
		dictionaries:              fmt.Sprintf("%#v", t.pronunciationDictionaries),
		chunkSchedule:             fmt.Sprint(t.chunkLengthSchedule),
	}
}

func (t *TTS) ListVoices(ctx context.Context) ([]ElevenLabsVoice, error) {
	if err := validateElevenLabsAPIKey(t.apiKey); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(t.baseURL, "/")+"/voices", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("xi-api-key", t.apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, inference.NewAPITimeoutError(err.Error())
		}
		return nil, inference.NewAPIConnectionError(err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, inference.NewAPIStatusError("ElevenLabs voices request failed", resp.StatusCode, "", string(respBody))
	}
	var payload struct {
		Voices []struct {
			ID       string `json:"voice_id"`
			Name     string `json:"name"`
			Category string `json:"category"`
		} `json:"voices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, inference.NewAPIConnectionError(err.Error())
	}
	voices := make([]ElevenLabsVoice, 0, len(payload.Voices))
	for _, voice := range payload.Voices {
		voices = append(voices, ElevenLabsVoice{
			ID:       voice.ID,
			Name:     voice.Name,
			Category: voice.Category,
		})
	}
	return voices, nil
}

// Synthesize creates a chunked stream for non-streaming scenarios.
func (t *TTS) Synthesize(ctx context.Context, text string) (tts.ChunkedStream, error) {
	if t.isClosed() {
		return nil, io.ErrClosedPipe
	}
	if err := validateElevenLabsAPIKey(t.apiKey); err != nil {
		return nil, err
	}
	apiURL, jsonBody := buildElevenLabsSynthesizeRequest(t, text)
	streamCtx, cancel := context.WithCancel(ctx)
	stream := &elevenLabsChunkedStream{
		ctx:        streamCtx,
		cancel:     cancel,
		apiURL:     apiURL,
		jsonBody:   append([]byte(nil), jsonBody...),
		apiKey:     t.apiKey,
		encoding:   t.encoding,
		sampleRate: t.sampleRate,
		provider:   t,
		text:       text,
	}
	if !t.registerChunkedStream(stream) {
		cancel()
		return nil, io.ErrClosedPipe
	}
	return stream, nil
}

func buildElevenLabsSynthesizeRequest(t *TTS, text string) (string, []byte) {
	if isElevenLabsDialogueModel(t.modelID) {
		return buildElevenLabsDialogueSynthesizeRequest(t, text)
	}
	apiURL := fmt.Sprintf("%s/text-to-speech/%s/stream?output_format=%s&enable_logging=%s", strings.TrimRight(t.baseURL, "/"), t.voiceID, url.QueryEscape(t.encoding), strconv.FormatBool(t.enableLogging))
	if t.streamingLatency != nil {
		apiURL += "&optimize_streaming_latency=" + strconv.Itoa(*t.streamingLatency)
	}
	body := map[string]interface{}{
		"text":                     text,
		"model_id":                 t.modelID,
		"voice_settings":           nil,
		"apply_text_normalization": t.applyTextNormalization,
	}
	if settings := mergeElevenLabsVoiceParameters(elevenLabsVoiceSettingsPayload(t.voiceSettings), t.voiceParameters); settings != nil {
		body["voice_settings"] = settings
	}
	if t.language != "" {
		body["language_code"] = t.language
	}
	if t.applyLanguageTextNormalization != nil {
		body["apply_language_text_normalization"] = *t.applyLanguageTextNormalization
	}
	jsonBody, _ := json.Marshal(body)
	return apiURL, jsonBody
}

func buildElevenLabsDialogueSynthesizeRequest(t *TTS, text string) (string, []byte) {
	apiURL := fmt.Sprintf("%s/text-to-dialogue/stream?output_format=%s&enable_logging=%s", strings.TrimRight(t.baseURL, "/"), url.QueryEscape(t.encoding), strconv.FormatBool(t.enableLogging))
	body := map[string]interface{}{
		"inputs":                   []map[string]interface{}{{"text": text, "voice_id": t.voiceID}},
		"model_id":                 t.modelID,
		"apply_text_normalization": t.applyTextNormalization,
	}
	if settings := mergeElevenLabsVoiceParameters(elevenLabsDialogueVoiceSettingsPayload(t.voiceSettings), t.voiceParameters); settings != nil {
		body["settings"] = settings
	}
	if language := elevenLabsBaseLanguage(t.language); language != "" {
		body["language_code"] = language
	}
	if len(t.pronunciationDictionaries) > 0 {
		body["pronunciation_dictionary_locators"] = elevenLabsPronunciationDictionaryLocatorsPayload(t.pronunciationDictionaries)
	}
	jsonBody, _ := json.Marshal(body)
	return apiURL, jsonBody
}

type elevenLabsChunkedStream struct {
	ctx           context.Context
	cancel        context.CancelFunc
	requestCancel context.CancelFunc
	apiURL        string
	jsonBody      []byte
	apiKey        string
	resp          *http.Response
	encoding      string
	sampleRate    int
	provider      *TTS
	text          string
	decoder       codecs.AudioStreamDecoder
	requested     bool
	started       bool
	emitted       bool
	finalSent     bool
	mp3ReadErr    error
	mp3ReadLen    int
	pcmCarry      []byte
	pcmPendingErr error
	pcmPendingEOF bool
	closed        bool
	nextMu        sync.Mutex
	mu            sync.Mutex
}

func (s *elevenLabsChunkedStream) Next() (*tts.SynthesizedAudio, error) {
	s.nextMu.Lock()
	defer s.nextMu.Unlock()

	s.mu.Lock()
	if s.closed || s.finalSent {
		s.mu.Unlock()
		return nil, io.EOF
	}
	s.mu.Unlock()

	if err := s.ensureResponse(); err != nil {
		return nil, err
	}

	s.mu.Lock()
	if s.resp == nil || s.resp.Body == nil {
		s.mu.Unlock()
		return nil, io.EOF
	}
	if strings.HasPrefix(s.encoding, "mp3") || strings.HasPrefix(s.encoding, "opus") {
		s.mu.Unlock()
		return s.nextDecodedCompressed()
	}
	if !strings.HasPrefix(s.encoding, "pcm") {
		s.mu.Unlock()
		s.finish()
		return nil, inference.NewAPIConnectionError(fmt.Sprintf("unsupported elevenlabs TTS encoding %q: no decoder available", s.encoding))
	}
	body := s.resp.Body
	pendingErr := s.pcmPendingErr
	pendingEOF := s.pcmPendingEOF
	s.pcmPendingErr = nil
	s.pcmPendingEOF = false
	s.mu.Unlock()
	if pendingEOF {
		return s.finishPCM()
	}
	if pendingErr != nil {
		return nil, s.finishReadError(pendingErr, "pcm")
	}

	for {
		buf := make([]byte, 8192)
		n, err := body.Read(buf)

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, io.EOF
		}
		data := append(s.pcmCarry, buf[:n]...)
		s.pcmCarry = nil
		if len(data)%2 != 0 {
			s.pcmCarry = append(s.pcmCarry, data[len(data)-1])
			data = data[:len(data)-1]
		}
		if len(data) > 0 {
			s.emitted = true
			if err == io.EOF {
				s.pcmPendingEOF = true
			} else if err != nil {
				s.pcmPendingErr = err
			}
		}
		s.mu.Unlock()

		if len(data) > 0 {
			return &tts.SynthesizedAudio{
				Frame: &model.AudioFrame{
					Data:              bytes.Clone(data),
					SampleRate:        uint32(s.sampleRate),
					NumChannels:       1,
					SamplesPerChannel: uint32(len(data) / 2),
				},
			}, nil
		}
		if err == nil {
			continue
		}
		if err == io.EOF {
			return s.finishPCM()
		}
		return nil, s.finishReadError(err, "pcm")
	}
}

func (s *elevenLabsChunkedStream) ensureResponse() error {
	s.mu.Lock()
	if s.resp != nil {
		s.mu.Unlock()
		return nil
	}
	if s.closed || s.finalSent {
		s.mu.Unlock()
		return io.EOF
	}
	if s.requested {
		s.mu.Unlock()
		return io.EOF
	}
	s.requested = true
	requestCtx, requestCancel := context.WithTimeout(s.ctx, defaultElevenLabsSynthesizeTimeout)
	s.requestCancel = requestCancel
	s.mu.Unlock()

	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, s.apiURL, bytes.NewReader(s.jsonBody))
	if err != nil {
		s.finish()
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("xi-api-key", s.apiKey)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		s.finish()
		if closed {
			return io.EOF
		}
		if errors.Is(err, context.Canceled) {
			return context.Canceled
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return inference.NewAPITimeoutError(err.Error())
		}
		return inference.NewAPIConnectionError(err.Error())
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		s.finish()
		message := http.StatusText(resp.StatusCode)
		if message == "" {
			message = resp.Status
		}
		return inference.NewAPIStatusError(message, resp.StatusCode, "", nil)
	}
	if contentType := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type"))); !strings.HasPrefix(contentType, "audio/") {
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		s.finish()
		return inference.NewAPIConnectionError(fmt.Sprintf("elevenlabs returned non-audio data: %s", string(respBody)))
	}
	s.mu.Lock()
	if s.closed || s.finalSent {
		s.mu.Unlock()
		resp.Body.Close()
		requestCancel()
		return io.EOF
	}
	s.resp = resp
	s.mu.Unlock()
	return nil
}

func (s *elevenLabsChunkedStream) finishPCM() (*tts.SynthesizedAudio, error) {
	s.mu.Lock()
	emitted := s.emitted
	s.pcmCarry = nil
	s.pcmPendingErr = nil
	s.pcmPendingEOF = false
	s.mu.Unlock()
	if emitted {
		s.finish()
		return &tts.SynthesizedAudio{IsFinal: true}, nil
	}
	s.finish()
	if strings.TrimSpace(s.text) == "" {
		return nil, io.EOF
	}
	return nil, inference.NewAPIError(fmt.Sprintf("no audio frames were pushed for text: %s", s.text), nil, true)
}

func (s *elevenLabsChunkedStream) finishReadError(err error, encoding string) error {
	state := s.audioByteState()
	s.finish()
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return inference.NewAPITimeoutError(fmt.Sprintf("elevenlabs TTS chunked %s response read %s: %v", encoding, state, err))
	}
	var timeoutErr interface{ Timeout() bool }
	if errors.As(err, &timeoutErr) && timeoutErr.Timeout() {
		return inference.NewAPITimeoutError(fmt.Sprintf("elevenlabs TTS chunked %s response read %s: %v", encoding, state, err))
	}
	return inference.NewAPIConnectionError(fmt.Sprintf("elevenlabs TTS chunked %s response read %s: %v", encoding, state, err))
}

func (s *elevenLabsChunkedStream) nextDecodedCompressed() (*tts.SynthesizedAudio, error) {
	s.mu.Lock()
	if !s.started {
		s.started = true
		if strings.HasPrefix(s.encoding, "opus") {
			s.decoder = codecs.NewOpusAudioStreamDecoder(s.sampleRate, 1)
		} else {
			s.decoder = codecs.NewMP3AudioStreamDecoder()
		}
		decoder := s.decoder
		body := s.resp.Body
		go s.streamCompressedResponse(decoder, body)
	}
	decoder := s.decoder
	s.mu.Unlock()

	frame, err := decoder.Next()
	if err != nil {
		s.mu.Lock()
		readErr := s.mp3ReadErr
		readLen := s.mp3ReadLen
		emitted := s.emitted
		finalSent := s.finalSent
		if readErr == nil && readLen == 0 && !finalSent {
			s.finalSent = true
		}
		s.mu.Unlock()
		if readErr != nil {
			return nil, s.finishReadError(readErr, elevenLabsEncodingKind(s.encoding))
		}
		if readLen == 0 && !finalSent {
			s.finish()
			if strings.TrimSpace(s.text) != "" {
				return nil, inference.NewAPIError(fmt.Sprintf("no audio frames were pushed for text: %s", s.text), nil, true)
			}
			return &tts.SynthesizedAudio{IsFinal: true}, nil
		}
		if strings.Contains(err.Error(), "decoder closed") {
			if emitted && !finalSent {
				s.finish()
				return &tts.SynthesizedAudio{IsFinal: true}, nil
			}
			return nil, io.EOF
		}
		s.finish()
		return nil, inference.NewAPIConnectionError(fmt.Sprintf("elevenlabs TTS chunked %s decode %s: %v", elevenLabsEncodingKind(s.encoding), s.audioByteState(), err))
	}
	if strings.HasPrefix(s.encoding, "mp3") {
		frame, err = normalizeElevenLabsMP3Frame(frame, s.sampleRate)
		if err != nil {
			state := s.audioByteState()
			s.finish()
			return nil, inference.NewAPIConnectionError(fmt.Sprintf("elevenlabs TTS chunked mp3 resample %s: %v", state, err))
		}
	}
	s.mu.Lock()
	s.emitted = true
	s.mu.Unlock()
	return &tts.SynthesizedAudio{Frame: frame}, nil
}

func (s *elevenLabsChunkedStream) streamCompressedResponse(decoder codecs.AudioStreamDecoder, body io.Reader) {
	buf := make([]byte, 8192)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			s.mu.Lock()
			s.mp3ReadLen += n
			s.mu.Unlock()
			decoder.Push(chunk)
		}
		if err == nil {
			continue
		}
		if err == io.EOF {
			decoder.EndInput()
			return
		}
		s.mu.Lock()
		if !s.closed {
			s.mp3ReadErr = err
		}
		s.mu.Unlock()
		_ = decoder.Close()
		return
	}
}

func elevenLabsEncodingKind(encoding string) string {
	if strings.HasPrefix(encoding, "opus") {
		return "opus"
	}
	return "mp3"
}

func (s *elevenLabsChunkedStream) audioByteState() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.emitted {
		return "after audio bytes"
	}
	return "before audio bytes"
}

func (s *elevenLabsChunkedStream) Close() error {
	return s.closeResources()
}

func (s *elevenLabsChunkedStream) finish() {
	_ = s.closeResources()
}

func (s *elevenLabsChunkedStream) closeResources() error {
	s.mu.Lock()
	if s.closed {
		provider := s.provider
		s.mu.Unlock()
		if provider != nil {
			provider.unregisterChunkedStream(s)
		}
		return nil
	}
	s.closed = true
	s.finalSent = true
	var body io.ReadCloser
	if s.resp != nil {
		body = s.resp.Body
	}
	decoder := s.decoder
	cancel := s.cancel
	requestCancel := s.requestCancel
	provider := s.provider
	s.resp = nil
	s.decoder = nil
	s.cancel = nil
	s.requestCancel = nil
	s.pcmCarry = nil
	s.pcmPendingErr = nil
	s.pcmPendingEOF = false
	s.mu.Unlock()

	if requestCancel != nil {
		requestCancel()
	}
	if cancel != nil {
		cancel()
	}
	if decoder != nil {
		_ = decoder.Close()
	}
	var closeErr error
	if body != nil {
		closeErr = body.Close()
	}
	if provider != nil {
		provider.unregisterChunkedStream(s)
	}
	return closeErr
}

func (t *TTS) Stream(ctx context.Context) (tts.SynthesizeStream, error) {
	if t.isClosed() {
		return nil, io.ErrClosedPipe
	}
	if err := validateElevenLabsAPIKey(t.apiKey); err != nil {
		return nil, err
	}

	contextID := "ctx_" + uuid.NewString()[:12]
	ctx, cancel := context.WithCancel(ctx)
	stream := &elevenLabsStream{
		provider:                  t,
		audio:                     make(chan *tts.SynthesizedAudio, 100),
		errCh:                     make(chan error, 1),
		connReady:                 make(chan struct{}),
		ctx:                       ctx,
		cancel:                    cancel,
		encoding:                  t.encoding,
		sampleRate:                t.sampleRate,
		contextID:                 contextID,
		chunkLengthSchedule:       append([]int(nil), t.chunkLengthSchedule...),
		voiceSettings:             cloneElevenLabsVoiceSettings(t.voiceSettings),
		voiceParameters:           t.voiceParameters,
		pronunciationDictionaries: append([]ElevenLabsPronunciationDictionaryLocator(nil), t.pronunciationDictionaries...),
		enableSSMLParsing:         t.enableSSMLParsing,
		preferredAlignment:        elevenLabsPreferredAlignment(t.language, t.preferredAlignment),
		autoMode:                  t.autoMode != nil && *t.autoMode,
		responseTimeout:           t.streamResponseTimeout,
		dialogue:                  isElevenLabsDialogueModel(t.modelID),
		voiceID:                   t.voiceID,
	}

	if !t.registerStream(stream) {
		return nil, io.ErrClosedPipe
	}
	conn := t.currentConnection(ctx, buildElevenLabsStreamURL(t), t.streamHeader())
	stream.sharedConn = conn
	conn.registerStream(stream)
	return stream, nil
}

func (t *TTS) currentConnection(ctx context.Context, streamURL string, header http.Header) *elevenLabsTTSConnection {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.currentStreamConn != nil && t.currentStreamConn.matches(streamURL) {
		return t.currentStreamConn
	}
	connCtx := t.streamConnCtx
	if connCtx == nil {
		connCtx = context.Background()
	}
	conn := newElevenLabsTTSConnection(t, connCtx, streamURL, header)
	t.currentStreamConn = conn
	return conn
}

func (t *TTS) streamHeader() http.Header {
	header := make(http.Header)
	header.Set("xi-api-key", t.apiKey)
	return header
}

func elevenLabsWebsocketBaseURL(t *TTS) string {
	streamBaseURL := strings.TrimRight(t.baseURL, "/")
	if strings.HasPrefix(streamBaseURL, "http://") || strings.HasPrefix(streamBaseURL, "https://") {
		streamBaseURL = strings.Replace(streamBaseURL, "http", "ws", 1)
	}
	return streamBaseURL
}

func buildElevenLabsDialogueStreamURL(t *TTS) string {
	parsed, err := url.Parse(elevenLabsWebsocketBaseURL(t) + "/text-to-dialogue/multi-stream-input")
	if err != nil {
		parsed = &url.URL{Scheme: "wss", Host: "api.elevenlabs.io", Path: "/v1/text-to-dialogue/multi-stream-input"}
	}
	q := parsed.Query()
	q.Set("model_id", t.modelID)
	q.Set("output_format", t.encoding)
	if language := elevenLabsBaseLanguage(t.language); language != "" {
		q.Set("language_code", language)
	}
	q.Set("enable_logging", strconv.FormatBool(t.enableLogging))
	q.Set("apply_text_normalization", t.applyTextNormalization)
	if t.syncAlignment {
		q.Set("sync_alignment", "true")
	}
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

func buildElevenLabsStreamURL(t *TTS) string {
	if isElevenLabsDialogueModel(t.modelID) {
		return buildElevenLabsDialogueStreamURL(t)
	}
	parsed, err := url.Parse(elevenLabsWebsocketBaseURL(t) + fmt.Sprintf("/text-to-speech/%s/multi-stream-input", t.voiceID))
	if err != nil {
		u := url.URL{Scheme: "wss", Host: "api.elevenlabs.io", Path: fmt.Sprintf("/v1/text-to-speech/%s/multi-stream-input", t.voiceID)}
		parsed = &u
	}
	q := parsed.Query()
	q.Set("model_id", t.modelID)
	q.Set("output_format", t.encoding)
	if language := elevenLabsBaseLanguage(t.language); language != "" {
		q.Set("language_code", language)
	}
	q.Set("enable_ssml_parsing", strconv.FormatBool(t.enableSSMLParsing))
	q.Set("enable_logging", strconv.FormatBool(t.enableLogging))
	q.Set("inactivity_timeout", strconv.Itoa(t.inactivityTimeout))
	q.Set("apply_text_normalization", t.applyTextNormalization)
	if t.applyLanguageTextNormalization != nil {
		q.Set("apply_language_text_normalization", strconv.FormatBool(*t.applyLanguageTextNormalization))
	}
	if t.syncAlignment {
		q.Set("sync_alignment", "true")
	}
	if t.autoMode != nil {
		q.Set("auto_mode", strconv.FormatBool(*t.autoMode))
	}
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

func elevenLabsSampleRate(encoding string) int {
	sampleRate, err := parseElevenLabsSampleRate(encoding)
	if err != nil {
		return 0
	}
	return sampleRate
}

func parseElevenLabsSampleRate(encoding string) (int, error) {
	parts := strings.Split(encoding, "_")
	if len(parts) >= 2 {
		var sampleRate int
		if _, err := fmt.Sscanf(parts[1], "%d", &sampleRate); err == nil && sampleRate > 0 {
			return sampleRate, nil
		}
	}
	return 0, fmt.Errorf("invalid ElevenLabs TTS encoding %q: expected output_format sample rate", encoding)
}

type elevenLabsStream struct {
	provider       *TTS
	sharedConn     *elevenLabsTTSConnection
	conn           *websocket.Conn
	audio          chan *tts.SynthesizedAudio
	errCh          chan error
	connReady      chan struct{}
	mu             sync.Mutex
	closed         bool
	finished       bool
	inputErr       error
	connectErr     error
	inputEnd       bool
	closeAudioOnce sync.Once

	ctx    context.Context
	cancel context.CancelFunc

	encoding                  string
	sampleRate                int
	contextID                 string
	initSent                  bool
	chunkLengthSchedule       []int
	voiceSettings             *ElevenLabsVoiceSettings
	voiceParameters           map[string]any
	pronunciationDictionaries []ElevenLabsPronunciationDictionaryLocator
	enableSSMLParsing         bool
	preferredAlignment        string
	autoMode                  bool
	pendingText               string

	alignRunes    []rune
	alignStartsMs []int
	alignDurMs    []int

	mp3Decoder      codecs.AudioStreamDecoder
	mp3Input        chan []byte
	mp3DecodeDone   chan struct{}
	mp3Finalizing   bool
	mp3InputClosed  bool
	mp3DeltaText    string
	mp3Timed        []tts.TimedString
	pcmDeltaText    string
	pcmTimed        []tts.TimedString
	responseTimeout time.Duration
	responseTimer   *time.Timer
	responseTimerID uint64

	dialogue      bool
	voiceID       string
	dialogueClock elevenLabsDialogueClock
	keepAlive     *time.Timer
	keepAliveID   uint64
}

type elevenLabsAlignment struct {
	Chars                 []string `json:"chars"`
	CharStartTimesMs      []int    `json:"charStartTimesMs"`
	CharsStartTimesMs     []int    `json:"charsStartTimesMs"`
	CharDurationsMs       []int    `json:"charDurationsMs"`
	CharsDurationsMs      []int    `json:"charsDurationsMs"`
	CharStartTimesMsSnake []int    `json:"char_start_times_ms"`
	CharDurationsMsSnake  []int    `json:"char_durations_ms"`
}

func (a *elevenLabsAlignment) starts() []int {
	if a == nil {
		return nil
	}
	if len(a.CharStartTimesMs) > 0 {
		return a.CharStartTimesMs
	}
	if len(a.CharsStartTimesMs) > 0 {
		return a.CharsStartTimesMs
	}
	return a.CharStartTimesMsSnake
}

func (a *elevenLabsAlignment) durations() []int {
	if a == nil {
		return nil
	}
	if len(a.CharDurationsMs) > 0 {
		return a.CharDurationsMs
	}
	if len(a.CharsDurationsMs) > 0 {
		return a.CharsDurationsMs
	}
	return a.CharDurationsMsSnake
}

type elWSResponse struct {
	ContextID           string               `json:"context_id"`
	ContextIDCamel      string               `json:"contextId"`
	Audio               string               `json:"audio"`
	IsFinal             bool                 `json:"isFinal"`
	NormalizedAlignment *elevenLabsAlignment `json:"normalizedAlignment"`
	Alignment           *elevenLabsAlignment `json:"alignment"`
	Error               string               `json:"error,omitempty"`
}

func (r *elWSResponse) UnmarshalJSON(data []byte) error {
	type response elWSResponse
	var payload struct {
		response
		IsFinalSnake bool `json:"is_final"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return err
	}
	*r = elWSResponse(payload.response)
	r.IsFinal = r.IsFinal || payload.IsFinalSnake
	return nil
}

func (r elWSResponse) contextID() string {
	if r.ContextID != "" {
		return r.ContextID
	}
	return r.ContextIDCamel
}

type elevenLabsTTSConnection struct {
	provider  *TTS
	streamURL string
	header    http.Header
	dialer    *websocket.Dialer
	ctx       context.Context
	cancel    context.CancelFunc
	ready     chan struct{}

	mu      sync.Mutex
	conn    *websocket.Conn
	streams map[string]*elevenLabsStream
	closed  bool
	current bool
	err     error
}

func newElevenLabsTTSConnection(provider *TTS, ctx context.Context, streamURL string, header http.Header) *elevenLabsTTSConnection {
	connCtx, cancel := context.WithCancel(ctx)
	c := &elevenLabsTTSConnection{
		provider:  provider,
		streamURL: streamURL,
		header:    header.Clone(),
		dialer:    websocket.DefaultDialer,
		ctx:       connCtx,
		cancel:    cancel,
		ready:     make(chan struct{}),
		streams:   make(map[string]*elevenLabsStream),
		current:   true,
	}
	go c.connect()
	return c
}

func (c *elevenLabsTTSConnection) matches(streamURL string) bool {
	if c == nil || c.streamURL != streamURL {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed
}

func (c *elevenLabsTTSConnection) connect() {
	conn, resp, err := c.dialer.DialContext(c.ctx, c.streamURL, c.header)
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			err = inference.NewAPITimeoutError(err.Error())
		case resp != nil:
			err = inference.NewAPIStatusError("could not connect to ElevenLabs", resp.StatusCode, "", err.Error())
		default:
			err = inference.NewAPIConnectionError(fmt.Sprintf("could not connect to ElevenLabs: %v", err))
		}
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.ready)
		c.fail(err)
		return
	}
	defer close(c.ready)

	c.mu.Lock()
	if c.closed || c.provider.isClosed() {
		c.closed = true
		c.mu.Unlock()
		_ = conn.Close()
		return
	}
	c.conn = conn
	c.mu.Unlock()

	go c.readLoop()
}

func (c *elevenLabsTTSConnection) registerStream(stream *elevenLabsStream) {
	c.mu.Lock()
	c.streams[stream.contextID] = stream
	c.mu.Unlock()
}

func (c *elevenLabsTTSConnection) unregisterStream(stream *elevenLabsStream) {
	c.mu.Lock()
	shouldClose := false
	delete(c.streams, stream.contextID)
	if !c.current && len(c.streams) == 0 {
		shouldClose = true
	}
	c.mu.Unlock()
	if shouldClose {
		_ = c.close()
	}
}

func (c *elevenLabsTTSConnection) wait(ctx context.Context) (*websocket.Conn, error) {
	c.mu.Lock()
	if c.conn != nil {
		conn := c.conn
		c.mu.Unlock()
		return conn, nil
	}
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return nil, err
	}
	if c.closed {
		c.mu.Unlock()
		return nil, io.ErrClosedPipe
	}
	ready := c.ready
	c.mu.Unlock()

	select {
	case <-ready:
	case <-ctx.Done():
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		return c.conn, nil
	}
	if c.err != nil {
		return nil, c.err
	}
	if c.closed {
		return nil, io.ErrClosedPipe
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, inference.NewAPITimeoutError(ctx.Err().Error())
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, inference.NewAPIConnectionError("could not connect to ElevenLabs")
}

func (c *elevenLabsTTSConnection) writeJSON(ctx context.Context, payload any) error {
	conn, err := c.wait(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil {
		return io.ErrClosedPipe
	}
	return conn.WriteJSON(payload)
}

func (c *elevenLabsTTSConnection) readLoop() {
	defer c.close()
	for {
		conn, err := c.wait(c.ctx)
		if err != nil {
			return
		}
		msgType, message, err := conn.ReadMessage()
		if err != nil {
			c.fail(elevenLabsTTSUnexpectedCloseError(err))
			return
		}
		if msgType != websocket.TextMessage {
			continue
		}
		var resp elWSResponse
		if err := json.Unmarshal(message, &resp); err != nil {
			c.fail(elevenLabsTTSSynthesisStatusError(fmt.Errorf("elevenlabs TTS websocket response JSON: %w", err)))
			return
		}
		stream := c.stream(resp.contextID())
		if stream == nil {
			continue
		}
		if stream.handleResponse(resp) {
			stream.finishFromConnection()
			c.unregisterStream(stream)
		}
	}
}

func (c *elevenLabsTTSConnection) stream(contextID string) *elevenLabsStream {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.streams[contextID]
}

func (c *elevenLabsTTSConnection) fail(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.err = err
	streams := make([]*elevenLabsStream, 0, len(c.streams))
	for _, stream := range c.streams {
		streams = append(streams, stream)
	}
	c.streams = nil
	c.mu.Unlock()
	c.cancel()
	for _, stream := range streams {
		stream.failConnection(err)
	}
	time.AfterFunc(10*time.Millisecond, c.closeTransport)
}

func (c *elevenLabsTTSConnection) closeTransport() {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

func (c *elevenLabsTTSConnection) markNonCurrent() {
	c.mu.Lock()
	c.current = false
	shouldClose := len(c.streams) == 0
	c.mu.Unlock()
	if shouldClose {
		_ = c.close()
	}
}

func (c *elevenLabsTTSConnection) close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	streams := make([]*elevenLabsStream, 0, len(c.streams))
	for _, stream := range c.streams {
		streams = append(streams, stream)
	}
	c.streams = nil
	conn := c.conn
	c.mu.Unlock()
	c.cancel()
	for _, stream := range streams {
		stream.Close()
	}
	if conn != nil {
		return conn.Close()
	}
	return nil
}

func (s *elevenLabsStream) failConnection(err error) {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.inputErr = io.ErrClosedPipe
		s.connectErr = err
		s.cancelResponseTimeoutLocked()
		s.stopKeepAliveLocked()
	}
	s.mu.Unlock()
	s.sendError(err)
	s.provider.unregisterStream(s)
	s.closeAudio()
	s.cancel()
}

func (s *elevenLabsStream) finishFromConnection() {
	s.cancelResponseTimeout()
	s.closeMP3Decoder(false)
	s.closeAudio()
	s.provider.unregisterStream(s)
}

func (s *elevenLabsStream) closeAudio() {
	s.closeAudioOnce.Do(func() {
		close(s.audio)
	})
}

func (s *elevenLabsStream) handleResponse(resp elWSResponse) bool {
	if resp.Error != "" {
		logger.Logger.Errorw("ElevenLabs WebSocket returned error", nil, "error", resp.Error)
		s.sendError(inference.NewAPIStatusError("Could not synthesize", -1, "", resp.Error))
		return true
	}
	if s.dialogue {
		resp = s.applyDialogueClock(resp)
	}
	deltaText := s.deltaText(resp)
	timedTranscript := s.timedTranscriptFromAlignment(resp)

	if resp.Audio != "" {
		s.cancelResponseTimeout()
		if strings.HasPrefix(s.encoding, "mp3") || strings.HasPrefix(s.encoding, "opus") {
			if err := s.pushCompressedAudio(resp.Audio, deltaText, timedTranscript); err != nil {
				logger.Logger.Errorw("Failed to decode ElevenLabs audio", err)
				s.sendError(elevenLabsTTSSynthesisStatusError(err))
				return true
			}
		} else {
			audio, err := elevenLabsSynthesizedAudio(resp, s.sampleRate, s.encoding)
			if err != nil {
				logger.Logger.Errorw("Failed to decode ElevenLabs audio", err)
				s.sendError(elevenLabsTTSSynthesisStatusError(err))
				return true
			}
			audio.DeltaText, audio.TimedTranscript = s.takePCMMetadata(deltaText, timedTranscript)
			if resp.IsFinal {
				audio.IsFinal = false
			}
			select {
			case <-s.ctx.Done():
				return true
			case s.audio <- audio:
			}
			if resp.IsFinal {
				s.sendAudio(&tts.SynthesizedAudio{IsFinal: true})
				s.markFinished()
				return true
			}
		}
	} else if deltaText != "" && (strings.HasPrefix(s.encoding, "mp3") || strings.HasPrefix(s.encoding, "opus")) {
		s.bufferMP3Metadata(deltaText, timedTranscript)
	} else if deltaText != "" && !resp.IsFinal {
		s.bufferPCMMetadata(deltaText, timedTranscript)
	} else if resp.IsFinal || deltaText != "" {
		select {
		case <-s.ctx.Done():
			return true
		case s.audio <- &tts.SynthesizedAudio{
			IsFinal:         resp.IsFinal,
			DeltaText:       deltaText,
			TimedTranscript: timedTranscript,
		}:
		}
	}

	if resp.IsFinal {
		s.cancelResponseTimeout()
		s.markFinished()
		if (strings.HasPrefix(s.encoding, "mp3") || strings.HasPrefix(s.encoding, "opus")) && !s.hasCompressedDecoder() {
			s.sendAudio(&tts.SynthesizedAudio{
				IsFinal:         true,
				DeltaText:       deltaText,
				TimedTranscript: timedTranscript,
			})
			return true
		}
		s.closeMP3Decoder(true)
		return true
	}
	s.resetResponseTimeout()
	return false
}

func (s *elevenLabsStream) applyDialogueClock(resp elWSResponse) elWSResponse {
	resp.NormalizedAlignment = nil
	alignment := resp.Alignment
	if starts := alignment.starts(); len(starts) > 0 {
		shifted := make([]int, len(starts))
		for i, start := range starts {
			shifted[i] = int(math.Round(s.dialogueClock.offsetMs + float64(start)))
		}
		resp.Alignment = &elevenLabsAlignment{
			Chars:            alignment.Chars,
			CharStartTimesMs: shifted,
			CharDurationsMs:  alignment.durations(),
		}
	}
	var audio []byte
	if resp.Audio != "" {
		audio, _ = decodeElevenLabsBase64Audio(resp.Audio)
	}
	s.dialogueClock.advance(s.encoding, s.sampleRate, audio, alignment)
	return resp
}

func elevenLabsTTSSynthesisStatusError(err error) error {
	if err == nil {
		return nil
	}
	return inference.NewAPIStatusError("Could not synthesize", -1, "", err.Error())
}

func (s *elevenLabsStream) bufferMP3Metadata(deltaText string, timedTranscript []tts.TimedString) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bufferMP3MetadataLocked(deltaText, timedTranscript)
}

func (s *elevenLabsStream) bufferMP3MetadataLocked(deltaText string, timedTranscript []tts.TimedString) {
	if deltaText != "" {
		s.mp3DeltaText += deltaText
	}
	if len(timedTranscript) > 0 {
		s.mp3Timed = append(s.mp3Timed, timedTranscript...)
	}
}

func (s *elevenLabsStream) bufferPCMMetadata(deltaText string, timedTranscript []tts.TimedString) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if deltaText != "" {
		s.pcmDeltaText += deltaText
	}
	if len(timedTranscript) > 0 {
		s.pcmTimed = append(s.pcmTimed, timedTranscript...)
	}
}

func (s *elevenLabsStream) takePCMMetadata(deltaText string, timedTranscript []tts.TimedString) (string, []tts.TimedString) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pcmDeltaText != "" {
		deltaText = s.pcmDeltaText + deltaText
		s.pcmDeltaText = ""
	}
	if len(s.pcmTimed) > 0 {
		timedTranscript = append(append([]tts.TimedString(nil), s.pcmTimed...), timedTranscript...)
		s.pcmTimed = nil
	}
	return deltaText, timedTranscript
}

func (s *elevenLabsStream) pushMP3Audio(encoded string, deltaText string, timedTranscript []tts.TimedString) error {
	return s.pushCompressedAudio(encoded, deltaText, timedTranscript)
}

func (s *elevenLabsStream) pushCompressedAudio(encoded string, deltaText string, timedTranscript []tts.TimedString) error {
	data, err := decodeElevenLabsBase64Audio(encoded)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	s.mu.Lock()
	if s.mp3Decoder == nil {
		if strings.HasPrefix(s.encoding, "opus") {
			s.mp3Decoder = codecs.NewOpusAudioStreamDecoder(s.sampleRate, 1)
		} else {
			s.mp3Decoder = codecs.NewMP3AudioStreamDecoder()
		}
		s.mp3Input = make(chan []byte, 16)
		s.mp3DecodeDone = make(chan struct{})
		go s.mp3DecodeLoop(s.mp3Decoder, s.mp3Input, s.mp3DecodeDone)
	}
	s.bufferMP3MetadataLocked(deltaText, timedTranscript)
	input := s.mp3Input
	s.mu.Unlock()
	select {
	case <-s.ctx.Done():
	case input <- data:
	}
	return nil
}

func (s *elevenLabsStream) closeMP3Decoder(final bool) {
	s.mu.Lock()
	decoder := s.mp3Decoder
	input := s.mp3Input
	done := s.mp3DecodeDone
	if decoder == nil {
		s.mu.Unlock()
		return
	}
	if input != nil && !s.mp3InputClosed {
		close(input)
		s.mp3InputClosed = true
	}
	if final {
		s.mp3Finalizing = true
	} else {
		_ = decoder.Close()
	}
	s.mu.Unlock()
	<-done
}

func (s *elevenLabsStream) hasCompressedDecoder() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mp3Decoder != nil
}

func (s *elevenLabsStream) mp3DecodeLoop(decoder codecs.AudioStreamDecoder, input <-chan []byte, done chan<- struct{}) {
	defer close(done)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for chunk := range input {
			decoder.Push(chunk)
		}
		decoder.EndInput()
	}()
	emitted := false
	for {
		frame, err := decoder.Next()
		if err != nil {
			if strings.Contains(err.Error(), "decoder closed") {
				<-writerDone
				if emitted && s.isMP3Finalizing() {
					deltaText, timedTranscript := s.takeMP3Metadata()
					s.sendAudio(&tts.SynthesizedAudio{
						IsFinal:         true,
						DeltaText:       deltaText,
						TimedTranscript: timedTranscript,
					})
				}
				return
			}
			_ = decoder.Close()
			s.sendError(elevenLabsTTSSynthesisStatusError(fmt.Errorf("elevenlabs TTS websocket %s decode: %w", elevenLabsEncodingKind(s.encoding), err)))
			return
		}
		if strings.HasPrefix(s.encoding, "mp3") {
			frame, err = normalizeElevenLabsMP3Frame(frame, s.sampleRate)
			if err != nil {
				s.sendError(elevenLabsTTSSynthesisStatusError(fmt.Errorf("elevenlabs TTS websocket mp3 resample: %w", err)))
				return
			}
		}
		emitted = true
		deltaText, timedTranscript := s.takeMP3Metadata()
		s.sendAudio(&tts.SynthesizedAudio{
			Frame:           frame,
			DeltaText:       deltaText,
			TimedTranscript: timedTranscript,
		})
	}
}

func (s *elevenLabsStream) takeMP3Metadata() (string, []tts.TimedString) {
	s.mu.Lock()
	defer s.mu.Unlock()
	deltaText := s.mp3DeltaText
	timedTranscript := append([]tts.TimedString(nil), s.mp3Timed...)
	s.mp3DeltaText = ""
	s.mp3Timed = nil
	return deltaText, timedTranscript
}

func (s *elevenLabsStream) isMP3Finalizing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mp3Finalizing
}

func (s *elevenLabsStream) sendAudio(audio *tts.SynthesizedAudio) {
	select {
	case <-s.ctx.Done():
	case s.audio <- audio:
	}
}

func (s *elevenLabsStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *elevenLabsStream) isFinished() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finished
}

func (s *elevenLabsStream) markFinished() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished = true
}

func (s *elevenLabsStream) deliver(audio *tts.SynthesizedAudio) *tts.SynthesizedAudio {
	return audio
}

func elevenLabsTTSUnexpectedCloseError(err error) error {
	statusCode := -1
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) && closeErr.Code != 0 {
		statusCode = closeErr.Code
	}
	return inference.NewAPIStatusError("ElevenLabs websocket connection closed unexpectedly", statusCode, "", err.Error())
}

func elevenLabsSynthesizedAudio(resp elWSResponse, sampleRate int, encoding string) (*tts.SynthesizedAudio, error) {
	data, err := decodeElevenLabsBase64Audio(resp.Audio)
	if err != nil {
		return nil, err
	}
	deltaText := elevenLabsDeltaText(resp)
	timedTranscript := elevenLabsTimedTranscript(resp, resp.IsFinal)
	if len(timedTranscript) == 0 {
		timedTranscript = nil
	}
	if strings.HasPrefix(encoding, "mp3") {
		frame, err := decodeElevenLabsMP3Audio(data, sampleRate)
		if err != nil {
			return nil, err
		}
		return &tts.SynthesizedAudio{
			Frame:           frame,
			IsFinal:         resp.IsFinal,
			DeltaText:       deltaText,
			TimedTranscript: timedTranscript,
		}, nil
	}
	if strings.HasPrefix(encoding, "opus") {
		frame, err := codecs.DecodeOpusAudio(data, sampleRate, 1)
		if err != nil {
			return nil, err
		}
		return &tts.SynthesizedAudio{
			Frame:           frame,
			IsFinal:         resp.IsFinal,
			DeltaText:       deltaText,
			TimedTranscript: timedTranscript,
		}, nil
	}
	if !strings.HasPrefix(encoding, "pcm") {
		return nil, fmt.Errorf("unsupported elevenlabs TTS encoding %q: no decoder available", encoding)
	}

	return &tts.SynthesizedAudio{
		Frame: &model.AudioFrame{
			Data:              data,
			SampleRate:        uint32(sampleRate),
			NumChannels:       1,
			SamplesPerChannel: uint32(len(data) / 2),
		},
		IsFinal:         resp.IsFinal,
		DeltaText:       deltaText,
		TimedTranscript: timedTranscript,
	}, nil
}

func decodeElevenLabsBase64Audio(value string) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(value)
	if err == nil {
		return data, nil
	}
	filtered := make([]byte, 0, len(value))
	hasData := false
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c >= 'A' && c <= 'Z',
			c >= 'a' && c <= 'z',
			c >= '0' && c <= '9',
			c == '+',
			c == '/':
			filtered = append(filtered, c)
			hasData = true
		case c == '=':
			filtered = append(filtered, c)
		}
	}
	if !hasData {
		return nil, nil
	}
	return base64.StdEncoding.DecodeString(string(filtered))
}

func elevenLabsDeltaText(resp elWSResponse) string {
	return elevenLabsAlignmentText(preferredElevenLabsAlignment(resp))
}

func (s *elevenLabsStream) deltaText(resp elWSResponse) string {
	return elevenLabsAlignmentText(s.preferredElevenLabsAlignment(resp))
}

func elevenLabsAlignmentText(alignment *elevenLabsAlignment) string {
	var deltaText strings.Builder
	if !elevenLabsAlignmentValid(alignment) {
		return ""
	}
	for _, char := range alignment.Chars {
		deltaText.WriteString(char)
	}
	return deltaText.String()
}

func elevenLabsAlignmentValid(alignment *elevenLabsAlignment) bool {
	if alignment == nil {
		return false
	}
	startTimes := alignment.starts()
	durationTimes := alignment.durations()
	return len(alignment.Chars) == len(startTimes) && len(alignment.Chars) == len(durationTimes)
}

func (s *elevenLabsStream) timedTranscriptFromAlignment(resp elWSResponse) []tts.TimedString {
	alignment := s.preferredElevenLabsAlignment(resp)
	if alignment == nil {
		if resp.IsFinal {
			timed, _, _, _ := elevenLabsTimedWords(s.alignRunes, s.alignStartsMs, s.alignDurMs, true)
			s.alignRunes = nil
			s.alignStartsMs = nil
			s.alignDurMs = nil
			return timed
		}
		return nil
	}
	appendElevenLabsAlignment(&s.alignRunes, &s.alignStartsMs, &s.alignDurMs, alignment)
	timed, remainingRunes, remainingStarts, remainingDurations := elevenLabsTimedWords(s.alignRunes, s.alignStartsMs, s.alignDurMs, resp.IsFinal)
	s.alignRunes = remainingRunes
	s.alignStartsMs = remainingStarts
	s.alignDurMs = remainingDurations
	return timed
}

func elevenLabsTimedTranscript(resp elWSResponse, flush bool) []tts.TimedString {
	alignment := preferredElevenLabsAlignment(resp)
	if alignment == nil {
		return nil
	}
	var runes []rune
	var starts []int
	var durations []int
	appendElevenLabsAlignment(&runes, &starts, &durations, alignment)
	timed, _, _, _ := elevenLabsTimedWords(runes, starts, durations, flush)
	return timed
}

func preferredElevenLabsAlignment(resp elWSResponse) *elevenLabsAlignment {
	if resp.NormalizedAlignment != nil {
		return resp.NormalizedAlignment
	}
	return resp.Alignment
}

func (s *elevenLabsStream) preferredElevenLabsAlignment(resp elWSResponse) *elevenLabsAlignment {
	if s.preferredAlignment == "original" && resp.Alignment != nil {
		return resp.Alignment
	}
	if s.preferredAlignment == "normalized" && resp.NormalizedAlignment != nil {
		return resp.NormalizedAlignment
	}
	return preferredElevenLabsAlignment(resp)
}

func elevenLabsDefaultPreferredAlignment(language string) string {
	switch elevenLabsBaseLanguage(language) {
	case "ja", "ko", "zh":
		return "original"
	default:
		return "normalized"
	}
}

func elevenLabsBaseLanguage(language string) string {
	language = strings.TrimSpace(language)
	if language == "" {
		return ""
	}
	return langutil.Language(language)
}

func elevenLabsPreferredAlignment(language string, preferred string) string {
	if preferred == "normalized" || preferred == "original" {
		return preferred
	}
	return elevenLabsDefaultPreferredAlignment(language)
}

func appendElevenLabsAlignment(runes *[]rune, starts *[]int, durations *[]int, alignment *elevenLabsAlignment) {
	if !elevenLabsAlignmentValid(alignment) {
		return
	}
	startTimes := alignment.starts()
	durationTimes := alignment.durations()
	for i, char := range alignment.Chars {
		charRunes := []rune(char)
		if len(charRunes) == 0 {
			continue
		}
		for j, r := range charRunes {
			*runes = append(*runes, r)
			*starts = append(*starts, startTimes[i])
			if j == len(charRunes)-1 {
				*durations = append(*durations, durationTimes[i])
			} else {
				*durations = append(*durations, 0)
			}
		}
	}
}

func elevenLabsTimedWords(runes []rune, starts []int, durations []int, flush bool) ([]tts.TimedString, []rune, []int, []int) {
	if len(runes) == 0 || len(runes) != len(starts) || len(runes) != len(durations) {
		return nil, runes, starts, durations
	}
	wordStarts := elevenLabsWordStartIndices(runes)
	if len(wordStarts) == 0 {
		return nil, runes, starts, durations
	}

	timestamps := append(append([]int(nil), starts...), starts[len(starts)-1]+durations[len(durations)-1])
	timed := make([]tts.TimedString, 0, len(wordStarts))
	end := 0
	for i := 0; i+1 < len(wordStarts); i++ {
		start := wordStarts[i]
		end = wordStarts[i+1]
		timed = append(timed, tts.TimedString{
			Text:      string(runes[start:end]),
			StartTime: float64(timestamps[start]) / 1000,
			EndTime:   float64(timestamps[end]) / 1000,
		})
	}
	if flush {
		start := end
		timed = append(timed, tts.TimedString{
			Text:      string(runes[start:]),
			StartTime: float64(timestamps[start]) / 1000,
			EndTime:   float64(timestamps[len(runes)]) / 1000,
		})
		end = len(runes)
	}
	return timed, append([]rune(nil), runes[end:]...), append([]int(nil), starts[end:]...), append([]int(nil), durations[end:]...)
}

func elevenLabsWordStartIndices(runes []rune) []int {
	starts := []int{}
	inWord := false
	for i, r := range runes {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			inWord = false
			continue
		}
		if elevenLabsIsCharacterBasedWord(r) {
			starts = append(starts, i)
			inWord = false
			continue
		}
		if !inWord {
			starts = append(starts, i)
			inWord = true
		}
	}
	return starts
}

func elevenLabsIsCharacterBasedWord(r rune) bool {
	return (r >= '\u4e00' && r <= '\u9fff') ||
		(r >= '\u3040' && r <= '\u30ff') ||
		(r >= '\u3400' && r <= '\u4dbf') ||
		(r >= '\u0e00' && r <= '\u0e7f')
}

func decodeElevenLabsMP3Audio(data []byte, sampleRate int) (*model.AudioFrame, error) {
	decoder := codecs.NewMP3AudioStreamDecoder()
	defer decoder.Close()
	go func() {
		decoder.Push(data)
		decoder.EndInput()
	}()
	frame, err := decoder.Next()
	if err != nil {
		return nil, err
	}
	return normalizeElevenLabsMP3Frame(frame, sampleRate)
}

func normalizeElevenLabsMP3Frame(frame *model.AudioFrame, sampleRate int) (*model.AudioFrame, error) {
	frame = elevenLabsDownmixToMono(frame)
	if sampleRate <= 0 {
		return frame, nil
	}
	return coreaudio.ResampleAudioFrame(frame, uint32(sampleRate))
}

func elevenLabsDownmixToMono(frame *model.AudioFrame) *model.AudioFrame {
	if frame == nil || frame.NumChannels <= 1 {
		return frame
	}
	channels := int(frame.NumChannels)
	samples := int(frame.SamplesPerChannel)
	if samples == 0 {
		samples = len(frame.Data) / (channels * 2)
	}
	out := make([]byte, samples*2)
	for sample := 0; sample < samples; sample++ {
		sum := int32(0)
		for channel := 0; channel < channels; channel++ {
			offset := (sample*channels + channel) * 2
			if offset+2 > len(frame.Data) {
				break
			}
			sum += int32(int16(binary.LittleEndian.Uint16(frame.Data[offset : offset+2])))
		}
		binary.LittleEndian.PutUint16(out[sample*2:sample*2+2], uint16(int16(sum/int32(channels))))
	}
	mono := *frame
	mono.Data = out
	mono.NumChannels = 1
	mono.SamplesPerChannel = uint32(samples)
	return &mono
}

func (s *elevenLabsStream) sendError(err error) {
	select {
	case s.errCh <- err:
	default:
	}
}

func (s *elevenLabsStream) armResponseTimeoutLocked() {
	if s.responseTimeout <= 0 || s.responseTimer != nil {
		return
	}
	timeout := s.responseTimeout
	s.responseTimerID++
	timerID := s.responseTimerID
	s.responseTimer = time.AfterFunc(timeout, func() {
		s.mu.Lock()
		if s.responseTimer == nil || s.responseTimerID != timerID || s.closed || s.finished {
			s.mu.Unlock()
			return
		}
		s.responseTimer = nil
		s.responseTimerID++
		s.mu.Unlock()
		s.sendError(inference.NewAPITimeoutError(fmt.Sprintf("11labs tts timed out after %s", elevenLabsTimeoutString(timeout))))
		_ = s.Close()
	})
}

func (s *elevenLabsStream) resetResponseTimeout() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelResponseTimeoutLocked()
	s.armResponseTimeoutLocked()
}

func (s *elevenLabsStream) cancelResponseTimeout() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelResponseTimeoutLocked()
}

func (s *elevenLabsStream) cancelResponseTimeoutLocked() {
	if s.responseTimer != nil {
		s.responseTimer.Stop()
		s.responseTimer = nil
	}
	s.responseTimerID++
}

func elevenLabsTimeoutString(timeout time.Duration) string {
	if timeout%time.Second == 0 {
		return strconv.FormatInt(int64(timeout/time.Second), 10)
	}
	return strconv.FormatFloat(timeout.Seconds(), 'f', -1, 64)
}

func (s *elevenLabsStream) PushText(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return s.closedInputErrorLocked()
	}
	if s.inputEnd {
		return nil
	}
	if text == "" {
		return nil
	}
	if s.autoMode {
		s.pendingText += text
		if err := s.sendCompleteSentencesLocked(); err != nil {
			s.closeAfterWriteFailureLocked()
			return err
		}
		return nil
	}
	s.pendingText += text
	if err := s.sendCompleteWordsLocked(); err != nil {
		s.closeAfterWriteFailureLocked()
		return err
	}
	return nil
}

func (s *elevenLabsStream) sendCompleteSentencesLocked() error {
	for {
		s.pendingText = strings.TrimLeftFunc(s.pendingText, unicode.IsSpace)
		tokens := tokenize.NewBasicSentenceTokenizer().Tokenize(s.pendingText, "")
		if len(tokens) > 1 {
			sentence := tokens[0]
			if err := s.sendTextLocked(sentence, true); err != nil {
				return err
			}
			if !strings.HasPrefix(s.pendingText, sentence) {
				return fmt.Errorf("elevenlabs TTS sentence tokenizer returned a non-prefix token")
			}
			s.pendingText = s.pendingText[len(sentence):]
			continue
		}
		return nil
	}
}

func (s *elevenLabsStream) sendCompleteWordsLocked() error {
	tokens := tokenize.SplitWords(s.pendingText, false, false, false)
	if len(tokens) <= 1 {
		return nil
	}
	if s.enableSSMLParsing {
		cutoff, err := s.sendSSMLWordTokensLocked(tokens[:len(tokens)-1], tokens[len(tokens)-1].Start, false)
		if err != nil {
			return err
		}
		runes := []rune(s.pendingText)
		if cutoff < 0 || cutoff > len(runes) {
			s.pendingText = ""
			return nil
		}
		s.pendingText = strings.TrimLeftFunc(string(runes[cutoff:]), unicode.IsSpace)
		return nil
	}
	for _, token := range tokens[:len(tokens)-1] {
		if err := s.sendTextLocked(token.Token, false); err != nil {
			return err
		}
	}
	lastStart := tokens[len(tokens)-1].Start
	runes := []rune(s.pendingText)
	if lastStart < 0 || lastStart > len(runes) {
		s.pendingText = ""
		return nil
	}
	s.pendingText = strings.TrimLeftFunc(string(runes[lastStart:]), unicode.IsSpace)
	return nil
}

func (s *elevenLabsStream) sendSSMLWordTokensLocked(tokens []tokenize.TokenData, defaultCutoff int, flush bool) (int, error) {
	cutoff := defaultCutoff
	for i := 0; i < len(tokens); i++ {
		token := tokens[i]
		if elevenLabsStartsSSMLToken(token.Token) {
			end := -1
			for j := i; j < len(tokens); j++ {
				if elevenLabsEndsSSMLToken(tokens[j].Token) {
					end = j
					break
				}
			}
			if end == -1 {
				return token.Start, nil
			}
			parts := make([]string, 0, end-i+1)
			for _, part := range tokens[i : end+1] {
				parts = append(parts, part.Token)
			}
			if err := s.sendTextLocked(strings.Join(parts, " "), flush); err != nil {
				return cutoff, err
			}
			i = end
			continue
		}
		if err := s.sendTextLocked(token.Token, flush); err != nil {
			return cutoff, err
		}
	}
	return cutoff, nil
}

func elevenLabsStartsSSMLToken(token string) bool {
	return strings.HasPrefix(token, "<phoneme") || strings.HasPrefix(token, "<break")
}

func elevenLabsEndsSSMLToken(token string) bool {
	return strings.Contains(token, "</phoneme>") || strings.Contains(token, "/>")
}

func (s *elevenLabsStream) sendTextLocked(text string, flush bool) error {
	if err := s.sendInitLocked(); err != nil {
		return err
	}
	tts.MarkSynthesisStarted(s.ctx)
	payload := elevenLabsTextPayload(s.contextID, text, flush)
	if s.dialogue {
		payload = elevenLabsDialogueTextPayload(s.contextID, s.voiceID, text+" ", flush)
	}
	if err := s.writeJSONLocked(payload); err != nil {
		s.closeAfterWriteFailureLocked()
		return fmt.Errorf("failed to write text to elevenlabs: %w", err)
	}
	s.armResponseTimeoutLocked()
	s.armKeepAliveLocked()
	return nil
}

func (s *elevenLabsStream) armKeepAliveLocked() {
	if !s.dialogue {
		return
	}
	s.stopKeepAliveLocked()
	id := s.keepAliveID
	s.keepAlive = time.AfterFunc(elevenLabsDialogueKeepAliveInterval, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if id != s.keepAliveID || s.closed || s.inputEnd || s.finished {
			return
		}
		if err := s.writeJSONLocked(map[string]interface{}{"context_id": s.contextID, "keep_alive": true}); err != nil {
			return
		}
		s.armKeepAliveLocked()
	})
}

func (s *elevenLabsStream) stopKeepAliveLocked() {
	if s.keepAlive != nil {
		s.keepAlive.Stop()
		s.keepAlive = nil
	}
	s.keepAliveID++
}

func (s *elevenLabsStream) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return s.closedInputErrorLocked()
	}
	if s.inputEnd {
		return nil
	}
	return s.flushPendingTextLocked()
}

func (s *elevenLabsStream) EndInput() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return s.closedInputErrorLocked()
	}
	if s.inputEnd {
		return nil
	}
	if err := s.flushPendingTextLocked(); err != nil {
		return err
	}
	if err := s.sendInitLocked(); err != nil {
		return err
	}
	flushPayload := elevenLabsFlushPayload(s.contextID)
	if s.dialogue {
		flushPayload = elevenLabsDialogueTextPayload(s.contextID, s.voiceID, "", true)
	}
	if err := s.writeJSONLocked(flushPayload); err != nil {
		s.closeAfterWriteFailureLocked()
		return err
	}
	if err := s.writeJSONLocked(elevenLabsCloseContextPayload(s.contextID)); err != nil {
		s.closeAfterWriteFailureLocked()
		return err
	}
	s.armResponseTimeoutLocked()
	s.stopKeepAliveLocked()
	s.inputEnd = true
	return nil
}

func (s *elevenLabsStream) flushPendingTextLocked() error {
	if s.pendingText == "" {
		return nil
	}
	if s.enableSSMLParsing {
		tokens := tokenize.SplitWords(s.pendingText, false, false, false)
		if len(tokens) == 0 {
			s.pendingText = ""
			return nil
		}
		cutoff, err := s.sendSSMLWordTokensLocked(tokens, len([]rune(s.pendingText)), s.autoMode)
		if err != nil {
			return err
		}
		runes := []rune(s.pendingText)
		if cutoff < 0 || cutoff > len(runes) {
			s.pendingText = ""
			return nil
		}
		s.pendingText = strings.TrimLeftFunc(string(runes[cutoff:]), unicode.IsSpace)
		return nil
	}
	var text string
	if s.autoMode {
		text = strings.Join(tokenize.NewBasicSentenceTokenizer().Tokenize(s.pendingText, ""), " ")
	} else {
		tokens := tokenize.SplitWords(s.pendingText, false, false, false)
		words := make([]string, 0, len(tokens))
		for _, token := range tokens {
			words = append(words, token.Token)
		}
		text = strings.Join(words, " ")
	}
	s.pendingText = ""
	if text == "" {
		return nil
	}
	return s.sendTextLocked(text, s.autoMode)
}

func elevenLabsInitPayload(contextID string, voiceSettings map[string]interface{}, chunkLengthSchedule []int, dictionaries []ElevenLabsPronunciationDictionaryLocator) map[string]interface{} {
	var voiceSettingsValue interface{}
	if voiceSettings != nil {
		voiceSettingsValue = voiceSettings
	} else {
		voiceSettingsValue = map[string]interface{}{}
	}
	payload := map[string]interface{}{
		"text":           " ",
		"voice_settings": voiceSettingsValue,
		"context_id":     contextID,
	}
	if len(chunkLengthSchedule) > 0 {
		payload["generation_config"] = map[string]interface{}{
			"chunk_length_schedule": append([]int(nil), chunkLengthSchedule...),
		}
	}
	if len(dictionaries) > 0 {
		payload["pronunciation_dictionary_locators"] = elevenLabsPronunciationDictionaryLocatorsPayload(dictionaries)
	}
	return payload
}

func elevenLabsPronunciationDictionaryLocatorsPayload(dictionaries []ElevenLabsPronunciationDictionaryLocator) []map[string]interface{} {
	locators := make([]map[string]interface{}, 0, len(dictionaries))
	for _, locator := range dictionaries {
		locators = append(locators, map[string]interface{}{
			"pronunciation_dictionary_id": locator.PronunciationDictionaryID,
			"version_id":                  locator.VersionID,
		})
	}
	return locators
}

func elevenLabsDialogueInitPayload(contextID string, voiceID string, voiceSettings map[string]interface{}, dictionaries []ElevenLabsPronunciationDictionaryLocator) map[string]interface{} {
	payload := map[string]interface{}{
		"context_id": contextID,
		"voices":     []string{voiceID},
	}
	if voiceSettings != nil {
		payload["voice_settings"] = voiceSettings
	}
	if len(dictionaries) > 0 {
		payload["pronunciation_dictionary_locators"] = elevenLabsPronunciationDictionaryLocatorsPayload(dictionaries)
	}
	return payload
}

func elevenLabsDialogueVoiceSettingsPayload(settings *ElevenLabsVoiceSettings) map[string]interface{} {
	if settings == nil {
		return nil
	}
	return map[string]interface{}{"stability": settings.Stability}
}

func elevenLabsDialogueTextPayload(contextID string, voiceID string, text string, flush bool) map[string]interface{} {
	payload := map[string]interface{}{
		"context_id": contextID,
		"inputs":     []map[string]interface{}{{"text": text, "voice_id": voiceID}},
	}
	if flush {
		payload["flush"] = true
	}
	return payload
}

func elevenLabsVoiceSettingsPayload(settings *ElevenLabsVoiceSettings) map[string]interface{} {
	if settings == nil {
		return nil
	}
	payload := map[string]interface{}{
		"stability":        settings.Stability,
		"similarity_boost": settings.SimilarityBoost,
	}
	if settings.Style != nil {
		payload["style"] = *settings.Style
	}
	if settings.Speed != nil {
		payload["speed"] = *settings.Speed
	}
	if settings.UseSpeakerBoost != nil {
		payload["use_speaker_boost"] = *settings.UseSpeakerBoost
	}
	return payload
}

func mergeElevenLabsVoiceParameters(settings map[string]interface{}, parameters map[string]any) map[string]interface{} {
	if len(parameters) == 0 {
		return settings
	}
	if settings == nil {
		return parameters
	}
	maps.Copy(settings, parameters)
	return settings
}

func cloneElevenLabsVoiceSettings(settings *ElevenLabsVoiceSettings) *ElevenLabsVoiceSettings {
	if settings == nil {
		return nil
	}
	copied := *settings
	return &copied
}

func elevenLabsTextPayload(contextID string, text string, flush bool) map[string]interface{} {
	payload := map[string]interface{}{
		"text":       text + " ",
		"context_id": contextID,
	}
	if flush {
		payload["flush"] = true
	}
	return payload
}

func elevenLabsFlushPayload(contextID string) map[string]interface{} {
	return map[string]interface{}{
		"text":       "",
		"context_id": contextID,
		"flush":      true,
	}
}

func elevenLabsCloseContextPayload(contextID string) map[string]interface{} {
	return map[string]interface{}{
		"context_id":    contextID,
		"close_context": true,
	}
}

func (s *elevenLabsStream) sendInitLocked() error {
	if s.initSent {
		return nil
	}
	if err := s.waitConnectionLocked(); err != nil {
		return err
	}
	initPayload := elevenLabsInitPayload(s.contextID, mergeElevenLabsVoiceParameters(elevenLabsVoiceSettingsPayload(s.voiceSettings), s.voiceParameters), s.chunkLengthSchedule, s.pronunciationDictionaries)
	if s.dialogue {
		initPayload = elevenLabsDialogueInitPayload(s.contextID, s.voiceID, mergeElevenLabsVoiceParameters(elevenLabsDialogueVoiceSettingsPayload(s.voiceSettings), s.voiceParameters), s.pronunciationDictionaries)
	}
	if err := s.writeJSONLocked(initPayload); err != nil {
		s.closeAfterWriteFailureLocked()
		return fmt.Errorf("failed to write initial config to elevenlabs: %w", err)
	}
	s.initSent = true
	return nil
}

func (s *elevenLabsStream) writeJSONLocked(payload any) error {
	if s.sharedConn != nil {
		return s.sharedConn.writeJSON(s.ctx, payload)
	}
	if s.conn == nil {
		return inference.NewAPIConnectionError("could not connect to ElevenLabs")
	}
	return s.conn.WriteJSON(payload)
}

func (s *elevenLabsStream) waitConnectionLocked() error {
	if s.sharedConn != nil {
		conn, err := s.sharedConn.wait(s.ctx)
		if err != nil {
			return err
		}
		s.conn = conn
		return nil
	}
	if s.conn != nil {
		return nil
	}
	if s.connectErr != nil {
		return s.connectErr
	}
	if s.closed {
		if err := s.closedInputErrorLocked(); err != nil {
			return err
		}
		return io.ErrClosedPipe
	}
	ready := s.connReady
	if ready == nil {
		return inference.NewAPIConnectionError("could not connect to ElevenLabs")
	}
	s.mu.Unlock()
	select {
	case <-ready:
	case <-s.ctx.Done():
	}
	s.mu.Lock()
	if s.conn != nil {
		return nil
	}
	if s.connectErr != nil {
		return s.connectErr
	}
	if s.closed {
		if err := s.closedInputErrorLocked(); err != nil {
			return err
		}
		return io.ErrClosedPipe
	}
	if errors.Is(s.ctx.Err(), context.DeadlineExceeded) {
		return inference.NewAPITimeoutError(s.ctx.Err().Error())
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return inference.NewAPIConnectionError("could not connect to ElevenLabs")
}

func (s *elevenLabsStream) closeAfterWriteFailureLocked() {
	var err error = inference.NewAPIConnectionError("failed to write to elevenlabs")
	if s.sharedConn != nil {
		s.sharedConn.mu.Lock()
		if s.sharedConn.err != nil {
			err = s.sharedConn.err
		}
		s.sharedConn.mu.Unlock()
	}
	s.closed = true
	s.inputErr = io.ErrClosedPipe
	s.sendError(err)
	s.cancelResponseTimeoutLocked()
	s.stopKeepAliveLocked()
	if s.cancel != nil {
		s.cancel()
	}
	if s.provider != nil {
		s.provider.unregisterStream(s)
	}
	if s.conn != nil {
		_ = s.conn.Close()
	}
	if s.sharedConn != nil {
		sharedConn := s.sharedConn
		go sharedConn.fail(err)
	}
}

func (s *elevenLabsStream) closedInputErrorLocked() error {
	return s.inputErr
}

func (s *elevenLabsStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	s.cancelResponseTimeoutLocked()
	s.stopKeepAliveLocked()
	s.cancel()
	if s.mp3Decoder != nil {
		if s.mp3Input != nil && !s.mp3InputClosed {
			close(s.mp3Input)
			s.mp3InputClosed = true
		}
		_ = s.mp3Decoder.Close()
	}
	if s.initSent && !s.inputEnd {
		if s.sharedConn != nil {
			_ = s.sharedConn.writeJSON(s.ctx, elevenLabsCloseContextPayload(s.contextID))
		} else if s.conn != nil {
			_ = s.conn.WriteJSON(elevenLabsCloseContextPayload(s.contextID))
		}
	}
	s.provider.unregisterStream(s)
	if s.sharedConn != nil {
		s.sharedConn.unregisterStream(s)
		return nil
	}
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}

func (s *elevenLabsStream) Next() (*tts.SynthesizedAudio, error) {
	if s.isClosed() && !s.isFinished() {
		select {
		case err := <-s.errCh:
			return nil, err
		default:
		}
		return nil, io.EOF
	}

	select {
	case audio, ok := <-s.audio:
		if ok {
			return s.deliver(audio), nil
		}
		select {
		case err := <-s.errCh:
			return nil, err
		default:
			return nil, io.EOF
		}
	default:
	}

	select {
	case <-s.ctx.Done():
		select {
		case err := <-s.errCh:
			return nil, err
		default:
		}
		if errors.Is(s.ctx.Err(), context.DeadlineExceeded) {
			return nil, inference.NewAPITimeoutError(s.ctx.Err().Error())
		}
		return nil, io.EOF
	case err := <-s.errCh:
		return nil, err
	case audio, ok := <-s.audio:
		if !ok {
			select {
			case err := <-s.errCh:
				return nil, err
			default:
				return nil, io.EOF
			}
		}
		return s.deliver(audio), nil
	}
}

// Deprecated: use TTS.
type ElevenLabsTTS = TTS

// Deprecated: use TTSOption.
type ElevenLabsTTSOption = TTSOption

// Deprecated: use NewTTS.
func NewElevenLabsTTS(apiKey string, voiceID string, modelID string, opts ...TTSOption) (*TTS, error) {
	return NewTTS(apiKey, voiceID, modelID, opts...)
}
