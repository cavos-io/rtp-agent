package beta

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/inference"
	"github.com/cavos-io/rtp-agent/core/tts"
	"github.com/cavos-io/rtp-agent/library/logger"
	cavosmath "github.com/cavos-io/rtp-agent/library/math"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"google.golang.org/genai"
)

const (
	defaultTTSModel = "gemini-3.8-flash-lite-tts"
	defaultTTSVoice = "Kore"
	ttsSampleRate   = 24000
)

var ttsPrebuiltVoices = map[string]struct{}{
	"Zephyr": {}, "Puck": {}, "Charon": {}, "Kore": {}, "Fenrir": {}, "Leda": {}, "Orus": {}, "Aoede": {},
	"Callirrhoe": {}, "Autonoe": {}, "Enceladus": {}, "Iapetus": {}, "Umbriel": {}, "Algieba": {}, "Despina": {},
	"Erinome": {}, "Algenib": {}, "Rasalgethi": {}, "Laomedeia": {}, "Achernar": {}, "Alnilam": {}, "Schedar": {},
	"Gacrux": {}, "Pulcherrima": {}, "Achird": {}, "Zubenelgenubi": {}, "Vindemiatrix": {}, "Sadachbia": {},
	"Sadaltager": {}, "Sulafat": {},
}

type TTS struct {
	tts.MetricsEmitter

	client     *genai.Client
	model      string
	voice      string
	style      string
	parameters map[string]any
	mu         sync.Mutex
	streams    map[*ttsChunkedStream]struct{}
	closed     bool
}

type TTSOption func(*ttsOptions)

type ttsOptions struct {
	model      string
	voice      string
	style      string
	parameters map[string]any
	baseURL    string
}

func WithTTSModel(value string) TTSOption {
	return func(o *ttsOptions) {
		if value != "" {
			o.model = value
		}
	}
}

func WithTTSVoice(value string) TTSOption {
	return func(o *ttsOptions) {
		if value != "" {
			o.voice = value
		}
	}
}

func WithTTSStyle(value string) TTSOption {
	return func(o *ttsOptions) { o.style = value }
}

func WithTTSParameters(value map[string]any) TTSOption {
	return func(o *ttsOptions) { o.parameters = value }
}

func WithTTSBaseURL(value string) TTSOption {
	return func(o *ttsOptions) { o.baseURL = value }
}

func NewTTS(apiKey string, opts ...TTSOption) (*TTS, error) {
	options := ttsOptions{model: defaultTTSModel, voice: defaultTTSVoice}
	for _, opt := range opts {
		opt(&options)
	}
	if apiKey == "" {
		return nil, errors.New("gemini tts: API key is required")
	}
	config := &genai.ClientConfig{APIKey: apiKey, Backend: genai.BackendGeminiAPI}
	if options.baseURL != "" {
		config.HTTPOptions.BaseURL = options.baseURL
	}
	client, err := genai.NewClient(context.Background(), config)
	if err != nil {
		return nil, err
	}
	return &TTS{
		client:     client,
		model:      options.model,
		voice:      options.voice,
		style:      options.style,
		parameters: options.parameters,
		streams:    make(map[*ttsChunkedStream]struct{}),
	}, nil
}

func (t *TTS) Label() string    { return "google.beta.GeminiTTS" }
func (t *TTS) Model() string    { return t.model }
func (t *TTS) Provider() string { return "Gemini" }
func (t *TTS) Capabilities() tts.TTSCapabilities {
	return tts.TTSCapabilities{Streaming: false, AlignedTranscript: false}
}
func (t *TTS) SampleRate() int  { return ttsSampleRate }
func (t *TTS) NumChannels() int { return 1 }

func (t *TTS) Stream(context.Context) (tts.SynthesizeStream, error) {
	return nil, errors.New("streaming gemini tts is not supported")
}

func (t *TTS) Synthesize(ctx context.Context, text string) (tts.ChunkedStream, error) {
	ctx, cancel := context.WithCancel(ctx)
	stream := &ttsChunkedStream{
		cancel:    cancel,
		owner:     t,
		audio:     make(chan []byte, 16),
		done:      make(chan struct{}),
		requestID: cavosmath.ShortUUID(""),
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		cancel()
		return nil, io.ErrClosedPipe
	}
	t.streams[stream] = struct{}{}
	t.mu.Unlock()
	go stream.run(ctx, t, text)
	return stream, nil
}

func (t *TTS) contents(text string) []*genai.Content {
	part := &genai.Part{Text: text}
	if t.style != "" {
		part.SpeechMetadata = &genai.SpeechMetadata{Style: t.style}
	}
	return []*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{part}}}
}

func (t *TTS) config(withParameters bool) *genai.GenerateContentConfig {
	voice := &genai.VoiceConfig{Voice: t.voice}
	if _, ok := ttsPrebuiltVoices[t.voice]; ok {
		voice = &genai.VoiceConfig{PrebuiltVoiceConfig: &genai.PrebuiltVoiceConfig{VoiceName: t.voice}}
	}
	config := &genai.GenerateContentConfig{
		ResponseModalities: []string{string(genai.ModalityAudio)},
		SpeechConfig:       &genai.SpeechConfig{VoiceConfig: voice},
	}
	if withParameters && len(t.parameters) > 0 {
		config.HTTPOptions = &genai.HTTPOptions{ExtrasRequestProvider: func(body map[string]any) map[string]any {
			merged := mergeTTSParameters(t.parameters, body)
			if generation, ok := merged["generationConfig"].(map[string]any); ok {
				delete(generation, "responseFormat")
				if speech, ok := generation["speechConfig"].(map[string]any); ok {
					if owned, ok := body["generationConfig"].(map[string]any)["speechConfig"].(map[string]any); ok {
						speech["voiceConfig"] = owned["voiceConfig"]
					}
				}
			}
			return merged
		}}
	}
	return config
}

func mergeTTSParameters(parameters map[string]any, owned map[string]any) map[string]any {
	merged := make(map[string]any, len(parameters)+len(owned))
	for key, value := range parameters {
		merged[key] = value
	}
	for key, value := range owned {
		parameter, parameterIsMap := merged[key].(map[string]any)
		ownedMap, ownedIsMap := value.(map[string]any)
		if parameterIsMap && ownedIsMap {
			merged[key] = mergeTTSParameters(parameter, ownedMap)
			continue
		}
		merged[key] = value
	}
	return merged
}

func (t *TTS) Close() error {
	t.mu.Lock()
	t.closed = true
	streams := make([]*ttsChunkedStream, 0, len(t.streams))
	for stream := range t.streams {
		streams = append(streams, stream)
	}
	t.mu.Unlock()
	for _, stream := range streams {
		_ = stream.Close()
	}
	return nil
}

func (t *TTS) unregister(stream *ttsChunkedStream) {
	t.mu.Lock()
	delete(t.streams, stream)
	t.mu.Unlock()
}

type ttsChunkedStream struct {
	cancel    context.CancelFunc
	owner     *TTS
	audio     chan []byte
	done      chan struct{}
	err       error
	requestID string
	carry     []byte
	finalSent bool
	closeOnce sync.Once
	usage     *genai.GenerateContentResponseUsageMetadata
}

func (s *ttsChunkedStream) run(ctx context.Context, t *TTS, text string) {
	defer close(s.done)
	defer close(s.audio)
	sent, err := s.generate(ctx, t, text, true)
	var apiErr genai.APIError
	if err != nil && !sent && len(t.parameters) > 0 && errors.As(err, &apiErr) && apiErr.Code == 400 {
		logger.Logger.Warnw("gemini tts rejected parameters; retrying without them", err, "model", t.model)
		_, err = s.generate(ctx, t, text, false)
	}
	if err != nil {
		s.err = ttsError(ctx, err)
	}
	// A failed or cut-off response that already reported usage is still billed.
	if s.usage != nil && (s.usage.PromptTokenCount > 0 || s.usage.CandidatesTokenCount > 0) {
		t.EmitMetricsCollected(&telemetry.TTSMetrics{
			RequestID:    s.requestID,
			InputTokens:  int(s.usage.PromptTokenCount),
			OutputTokens: int(s.usage.CandidatesTokenCount),
			TotalTokens:  int(s.usage.TotalTokenCount),
		})
	}
}

func (s *ttsChunkedStream) generate(ctx context.Context, t *TTS, text string, withParameters bool) (bool, error) {
	sent := false
	for response, err := range t.client.Models.GenerateContentStream(ctx, t.model, t.contents(text), t.config(withParameters)) {
		if err != nil {
			return sent, err
		}
		if usage := response.UsageMetadata; usage != nil && (s.usage == nil || usage.TotalTokenCount >= s.usage.TotalTokenCount) {
			s.usage = usage
		}
		if len(response.Candidates) == 0 || response.Candidates[0].Content == nil {
			continue
		}
		for _, part := range response.Candidates[0].Content.Parts {
			if part.InlineData == nil || len(part.InlineData.Data) == 0 || !strings.HasPrefix(part.InlineData.MIMEType, "audio/") {
				continue
			}
			select {
			case s.audio <- part.InlineData.Data:
				sent = true
			case <-ctx.Done():
				return sent, ctx.Err()
			}
		}
	}
	return sent, nil
}

func ttsError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return io.EOF
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		retryable := apiErr.Code >= 500 || apiErr.Code == 429 || apiErr.Code == 499
		return inference.NewAPIStatusErrorWithRetryable("gemini tts request failed", apiErr.Code, "", apiErr.Message+" "+apiErr.Status, retryable)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return inference.NewAPITimeoutError(err.Error())
	}
	return inference.NewAPIConnectionError("gemini tts: error generating speech " + err.Error())
}

func (s *ttsChunkedStream) Next() (*tts.SynthesizedAudio, error) {
	for {
		data, ok := <-s.audio
		if !ok {
			<-s.done
			if s.finalSent {
				return nil, io.EOF
			}
			s.finalSent = true
			s.owner.unregister(s)
			if s.err != nil && !errors.Is(s.err, io.EOF) {
				return nil, s.err
			}
			return &tts.SynthesizedAudio{RequestID: s.requestID, IsFinal: true}, nil
		}
		data = append(s.carry, data...)
		even := len(data) - len(data)%2
		s.carry = append([]byte(nil), data[even:]...)
		if even == 0 {
			continue
		}
		return &tts.SynthesizedAudio{
			RequestID: s.requestID,
			Frame: &model.AudioFrame{
				Data:              data[:even],
				SampleRate:        ttsSampleRate,
				NumChannels:       1,
				SamplesPerChannel: uint32(even / 2),
			},
		}, nil
	}
}

func (s *ttsChunkedStream) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		s.owner.unregister(s)
	})
	return nil
}
