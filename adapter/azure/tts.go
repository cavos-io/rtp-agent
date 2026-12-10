package azure

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/inference"
	"github.com/cavos-io/rtp-agent/core/tts"
)

const (
	defaultAzureTTSVoice        = "en-US-JennyNeural"
	defaultAzureTTSLanguage     = "en-US"
	defaultAzureTTSSampleRate   = 24000
	defaultAzureTTSSampleFormat = "raw-24khz-16bit-mono-pcm"
	azureSpeechEndpointEnv      = "AZURE_SPEECH_ENDPOINT"
	azureTTSRequestTimeout      = 30 * time.Second
)

var azureTTSXMLName = regexp.MustCompile(`^[A-Za-z_][\w.-]*(:[A-Za-z_][\w.-]*)?$`)

var azureTTSSampleFormats = map[int]string{
	8000:  "raw-8khz-16bit-mono-pcm",
	16000: "raw-16khz-16bit-mono-pcm",
	22050: "raw-22050hz-16bit-mono-pcm",
	24000: defaultAzureTTSSampleFormat,
	44100: "raw-44100hz-16bit-mono-pcm",
	48000: "raw-48khz-16bit-mono-pcm",
}

type TTS struct {
	apiKey         string
	region         string
	voice          string
	language       string
	sampleRate     int
	speechEndpoint string
	deploymentID   string
	authToken      string
	prosody        AzureTTSProsody
	prosodySet     bool
	style          AzureTTSStyle
	styleSet       bool
	lexiconURI     string
	lexiconURISet  bool
	elements       []AzureTTSElement
	httpClient     *http.Client
	mu             sync.Mutex
	streams        map[*azureTTSChunkedStream]struct{}
	closed         bool
}

type AzureTTSProsody struct {
	Rate   string
	Volume string
	Pitch  string
}

type AzureTTSStyle struct {
	Style  string
	Degree float64
}

type AzureTTSElement struct {
	Name       string
	Attributes map[string]string
}

type TTSOption func(*TTS)

func WithAzureTTSLanguage(language string) TTSOption {
	return func(t *TTS) {
		t.language = language
	}
}

func WithAzureTTSSampleRate(sampleRate int) TTSOption {
	return func(t *TTS) {
		if sampleRate > 0 {
			t.sampleRate = sampleRate
		}
	}
}

func WithAzureTTSProsody(prosody AzureTTSProsody) TTSOption {
	return func(t *TTS) {
		t.prosody = prosody
		t.prosodySet = true
	}
}

func WithAzureTTSStyle(style AzureTTSStyle) TTSOption {
	return func(t *TTS) {
		t.style = style
		t.styleSet = true
	}
}

func WithAzureTTSLexiconURI(lexiconURI string) TTSOption {
	return func(t *TTS) {
		t.lexiconURI = lexiconURI
		t.lexiconURISet = true
	}
}

func WithAzureTTSElements(elements []AzureTTSElement) TTSOption {
	return func(t *TTS) {
		t.elements = slices.Clone(elements)
	}
}

func WithAzureTTSSpeechEndpoint(speechEndpoint string) TTSOption {
	return func(t *TTS) {
		if speechEndpoint != "" {
			t.speechEndpoint = speechEndpoint
		}
	}
}

func WithAzureTTSDeploymentID(deploymentID string) TTSOption {
	return func(t *TTS) {
		if deploymentID != "" {
			t.deploymentID = deploymentID
		}
	}
}

func WithAzureTTSAuthToken(authToken string) TTSOption {
	return func(t *TTS) {
		if authToken != "" {
			t.authToken = authToken
		}
	}
}

func NewTTS(apiKey string, region string, voice string, languages ...string) (*TTS, error) {
	opts := []TTSOption{}
	if len(languages) > 0 {
		opts = append(opts, WithAzureTTSLanguage(languages[0]))
	}
	return NewAzureTTSWithOptions(apiKey, region, voice, opts...)
}

func NewAzureTTSWithOptions(apiKey string, region string, voice string, opts ...TTSOption) (*TTS, error) {
	if apiKey == "" {
		apiKey = os.Getenv(azureSpeechKeyEnv)
	}
	if region == "" {
		region = os.Getenv(azureSpeechRegionEnv)
	}
	authToken := os.Getenv(azureSpeechAuthTokenEnv)
	if voice == "" {
		voice = defaultAzureTTSVoice
	}
	provider := &TTS{
		apiKey:         apiKey,
		region:         region,
		voice:          voice,
		language:       defaultAzureTTSLanguage,
		sampleRate:     defaultAzureTTSSampleRate,
		speechEndpoint: os.Getenv(azureSpeechEndpointEnv),
		authToken:      authToken,
		httpClient:     http.DefaultClient,
		streams:        make(map[*azureTTSChunkedStream]struct{}),
	}
	for _, opt := range opts {
		opt(provider)
	}
	if provider.speechEndpoint == "" && !((provider.apiKey != "" && provider.region != "") || (provider.authToken != "" && provider.region != "")) {
		return nil, fmt.Errorf("azure speech config requires AZURE_SPEECH_ENDPOINT or AZURE_SPEECH_KEY and AZURE_SPEECH_REGION or AZURE_SPEECH_AUTH_TOKEN and AZURE_SPEECH_REGION")
	}
	if _, ok := azureTTSSampleFormats[provider.sampleRate]; !ok {
		return nil, fmt.Errorf("azure tts unsupported sample rate: %d", provider.sampleRate)
	}
	if err := validateAzureTTSVoiceControls(provider); err != nil {
		return nil, err
	}
	return provider, nil
}

func (t *TTS) Label() string { return "azure.TTS" }
func (t *TTS) Model() string { return "unknown" }
func (t *TTS) Provider() string {
	return "Azure TTS"
}
func (t *TTS) Capabilities() tts.TTSCapabilities {
	return tts.TTSCapabilities{Streaming: false, AlignedTranscript: false}
}
func (t *TTS) SampleRate() int  { return t.sampleRate }
func (t *TTS) NumChannels() int { return 1 }
func (t *TTS) Language() string { return t.language }

func (t *TTS) UpdateOptions(voice string, language string, opts ...TTSOption) error {
	next := TTS{
		apiKey:         t.apiKey,
		region:         t.region,
		voice:          t.voice,
		language:       t.language,
		sampleRate:     t.sampleRate,
		speechEndpoint: t.speechEndpoint,
		deploymentID:   t.deploymentID,
		authToken:      t.authToken,
		prosody:        t.prosody,
		prosodySet:     t.prosodySet,
		style:          t.style,
		styleSet:       t.styleSet,
		lexiconURI:     t.lexiconURI,
		lexiconURISet:  t.lexiconURISet,
		elements:       t.elements,
		httpClient:     t.httpClient,
	}
	if voice != "" {
		next.voice = voice
	}
	if language != "" {
		next.language = language
	}
	for _, opt := range opts {
		opt(&next)
	}
	if _, ok := azureTTSSampleFormats[next.sampleRate]; !ok {
		return fmt.Errorf("azure tts unsupported sample rate: %d", next.sampleRate)
	}
	if next.sampleRate != t.sampleRate {
		return fmt.Errorf("azure tts sample rate is immutable after construction")
	}
	if next.apiKey != t.apiKey || next.region != t.region || next.speechEndpoint != t.speechEndpoint || next.deploymentID != t.deploymentID || next.authToken != t.authToken {
		return fmt.Errorf("azure tts transport configuration is immutable after construction")
	}
	if err := validateAzureTTSVoiceControls(&next); err != nil {
		return err
	}
	t.apiKey = next.apiKey
	t.region = next.region
	t.voice = next.voice
	t.language = next.language
	t.sampleRate = next.sampleRate
	t.speechEndpoint = next.speechEndpoint
	t.deploymentID = next.deploymentID
	t.authToken = next.authToken
	t.prosody = next.prosody
	t.prosodySet = next.prosodySet
	t.style = next.style
	t.styleSet = next.styleSet
	t.lexiconURI = next.lexiconURI
	t.lexiconURISet = next.lexiconURISet
	t.elements = next.elements
	t.httpClient = next.httpClient
	return nil
}

func (t *TTS) Synthesize(ctx context.Context, text string) (tts.ChunkedStream, error) {
	if t.isClosed() {
		return nil, io.ErrClosedPipe
	}
	streamCtx, cancel := context.WithCancel(ctx)
	req, err := buildAzureTTSRequest(streamCtx, t, text)
	if err != nil {
		cancel()
		return nil, err
	}

	client := t.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	stream := &azureTTSChunkedStream{
		req:        req,
		client:     client,
		cancel:     cancel,
		sampleRate: t.sampleRate,
		provider:   t,
	}
	if !t.registerStream(stream) {
		stream.Close()
		return nil, io.ErrClosedPipe
	}
	return stream, nil
}

func (t *TTS) Close() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	streams := make([]*azureTTSChunkedStream, 0, len(t.streams))
	for stream := range t.streams {
		streams = append(streams, stream)
	}
	t.streams = make(map[*azureTTSChunkedStream]struct{})
	t.mu.Unlock()

	var closeErr error
	for _, stream := range streams {
		if err := stream.Close(); err != nil && closeErr == nil {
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

func (t *TTS) registerStream(stream *azureTTSChunkedStream) bool {
	if t == nil || stream == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.streams[stream] = struct{}{}
	return true
}

func (t *TTS) unregisterStream(stream *azureTTSChunkedStream) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.streams, stream)
}

func buildAzureTTSRequest(ctx context.Context, t *TTS, text string) (*http.Request, error) {
	endpointURL, err := azureTTSEndpointURL(t)
	if err != nil {
		return nil, err
	}
	language := t.language
	if language == "" {
		language = defaultAzureTTSLanguage
	}
	ssml := buildAzureTTSSSML(t, language, text)

	req, err := http.NewRequestWithContext(ctx, "POST", endpointURL, bytes.NewBufferString(ssml))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/ssml+xml")
	req.Header.Set("X-Microsoft-OutputFormat", azureTTSSampleFormats[t.sampleRate])
	if t.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+t.authToken)
	} else if t.apiKey != "" {
		req.Header.Set("Ocp-Apim-Subscription-Key", t.apiKey)
	}
	req.Header.Set("User-Agent", "LiveKit Agents")
	return req, nil
}

func azureTTSEndpointURL(t *TTS) (string, error) {
	endpointURL := t.speechEndpoint
	if endpointURL == "" {
		endpointURL = fmt.Sprintf("https://%s.tts.speech.microsoft.com/cognitiveservices/v1", t.region)
	}
	if t.deploymentID == "" {
		return endpointURL, nil
	}
	parsed, err := url.Parse(endpointURL)
	if err != nil {
		return "", fmt.Errorf("azure tts endpoint url: %w", err)
	}
	query := parsed.Query()
	query.Set("deploymentId", t.deploymentID)
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

func validateAzureTTSVoiceControls(t *TTS) error {
	if t.style.Degree != 0 && (t.style.Degree < 0.1 || t.style.Degree > 2.0) {
		return fmt.Errorf("style degree must be between 0.1 and 2.0")
	}
	if t.prosody.Rate != "" && !azureTTSAllowed(t.prosody.Rate, "x-slow", "slow", "medium", "fast", "x-fast") {
		rate, err := strconv.ParseFloat(t.prosody.Rate, 64)
		if err != nil {
			return fmt.Errorf("prosody rate must be one of 'x-slow', 'slow', 'medium', 'fast', 'x-fast'")
		}
		if rate < 0.5 || rate > 2 {
			return fmt.Errorf("prosody rate must be between 0.5 and 2")
		}
	}
	if t.prosody.Volume != "" && !azureTTSAllowed(t.prosody.Volume, "silent", "x-soft", "soft", "medium", "loud", "x-loud") {
		volume, err := strconv.ParseFloat(t.prosody.Volume, 64)
		if err != nil {
			return fmt.Errorf("prosody volume must be one of 'silent', 'x-soft', 'soft', 'medium', 'loud', 'x-loud'")
		}
		if volume < 0 || volume > 100 {
			return fmt.Errorf("prosody volume must be between 0 and 100")
		}
	}
	if t.prosody.Pitch != "" && !azureTTSAllowed(t.prosody.Pitch, "x-low", "low", "medium", "high", "x-high") {
		return fmt.Errorf("prosody pitch must be one of 'x-low', 'low', 'medium', 'high', 'x-high'")
	}
	for _, element := range t.elements {
		if !azureTTSXMLName.MatchString(element.Name) {
			return fmt.Errorf("invalid SSML element name %q", element.Name)
		}
		for name := range element.Attributes {
			if !azureTTSXMLName.MatchString(name) {
				return fmt.Errorf("invalid SSML attribute name %q on %s", name, element.Name)
			}
		}
	}
	return nil
}

func azureTTSAllowed(value string, allowed ...string) bool {
	for _, candidate := range allowed {
		if value == candidate {
			return true
		}
	}
	return false
}

func buildAzureTTSSSML(t *TTS, language string, text string) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf(`<speak version="1.0" xmlns="http://www.w3.org/2001/10/synthesis" xmlns:mstts="http://www.w3.org/2001/mstts" xml:lang="%s">`, language))
	b.WriteString(fmt.Sprintf(`<voice name="%s">`, t.voice))
	if t.lexiconURISet {
		b.WriteString(fmt.Sprintf(`<lexicon uri="%s"/>`, t.lexiconURI))
	}
	for _, element := range t.elements {
		b.WriteString("<" + element.Name)
		for _, name := range slices.Sorted(maps.Keys(element.Attributes)) {
			b.WriteString(fmt.Sprintf(` %s="%s"`, name, html.EscapeString(element.Attributes[name])))
		}
		b.WriteString(">")
	}
	if t.styleSet {
		b.WriteString(fmt.Sprintf(`<mstts:express-as style="%s"`, t.style.Style))
		if t.style.Degree != 0 {
			b.WriteString(fmt.Sprintf(` styledegree="%s"`, strconv.FormatFloat(t.style.Degree, 'f', -1, 64)))
		}
		b.WriteString(">")
	}
	if t.prosodySet {
		b.WriteString("<prosody")
		if t.prosody.Rate != "" {
			b.WriteString(fmt.Sprintf(` rate="%s"`, t.prosody.Rate))
		}
		if t.prosody.Volume != "" {
			b.WriteString(fmt.Sprintf(` volume="%s"`, t.prosody.Volume))
		}
		if t.prosody.Pitch != "" {
			b.WriteString(fmt.Sprintf(` pitch="%s"`, t.prosody.Pitch))
		}
		b.WriteString(">")
		b.WriteString(text)
		b.WriteString("</prosody>")
	} else {
		b.WriteString(text)
	}
	if t.styleSet {
		b.WriteString("</mstts:express-as>")
	}
	for _, element := range slices.Backward(t.elements) {
		b.WriteString("</" + element.Name + ">")
	}
	b.WriteString("</voice></speak>")
	return b.String()
}

func (t *TTS) Stream(ctx context.Context) (tts.SynthesizeStream, error) {
	return nil, fmt.Errorf("streaming azure tts is not supported")
}

type azureTTSChunkedStream struct {
	body       io.ReadCloser
	req        *http.Request
	client     *http.Client
	cancel     context.CancelFunc
	sampleRate int
	carry      byte
	hasCarry   bool
	pendingEOF bool
	pendingErr error
	finalSent  bool
	closed     atomic.Bool
	provider   *TTS
}

func (s *azureTTSChunkedStream) Next() (*tts.SynthesizedAudio, error) {
	if s.closed.Load() {
		return nil, io.EOF
	}
	if s.body == nil && s.req != nil {
		if err := s.start(); err != nil {
			return nil, err
		}
	}
	if s.body == nil {
		return nil, io.EOF
	}
	if s.pendingEOF {
		s.pendingEOF = false
		return s.emitFinal()
	}
	if s.pendingErr != nil {
		err := s.pendingErr
		s.pendingErr = nil
		if s.closed.Load() {
			return nil, io.EOF
		}
		return nil, s.failRead(err)
	}
	buf := make([]byte, 4096)
	var start int

	for {
		if s.body == nil {
			return nil, io.EOF
		}
		if s.hasCarry {
			buf[0] = s.carry
			start = 1
		} else {
			start = 0
		}

		n, err := s.body.Read(buf[start:])
		if err != nil && n == 0 {
			if err == io.EOF {
				return s.emitFinal()
			}
			if s.closed.Load() {
				return nil, io.EOF
			}
			return nil, s.failRead(err)
		}

		total := start + n
		if total%2 != 0 {
			s.carry = buf[total-1]
			s.hasCarry = true
			total--
		} else {
			s.hasCarry = false
		}

		if total > 0 {
			if err == io.EOF {
				s.pendingEOF = true
			} else if err != nil {
				s.pendingErr = err
			}
			return &tts.SynthesizedAudio{
				Frame: &model.AudioFrame{
					Data:              buf[:total],
					SampleRate:        uint32(s.sampleRate),
					NumChannels:       1,
					SamplesPerChannel: uint32(total / 2),
				},
			}, nil
		}

		if err != nil {
			if err == io.EOF {
				return s.emitFinal()
			}
			if s.closed.Load() {
				return nil, io.EOF
			}
			return nil, s.failRead(err)
		}
	}
}

func (s *azureTTSChunkedStream) start() error {
	client := s.client
	if client == nil {
		client = http.DefaultClient
	}
	req := s.req
	s.req = nil
	s.client = nil
	timeoutCtx, timeoutCancel := context.WithTimeout(req.Context(), azureTTSRequestTimeout)
	if previousCancel := s.cancel; previousCancel != nil {
		s.cancel = func() {
			timeoutCancel()
			previousCancel()
		}
	} else {
		s.cancel = timeoutCancel
	}
	req = req.Clone(timeoutCtx)
	resp, err := client.Do(req)
	if err != nil {
		s.cancelRequest()
		s.unregister()
		if errors.Is(err, context.Canceled) && s.closed.Load() {
			return io.EOF
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return inference.NewAPITimeoutError(err.Error())
		}
		return inference.NewAPIConnectionError(err.Error())
	}
	if s.closed.Load() {
		resp.Body.Close()
		s.unregister()
		return io.EOF
	}
	if resp.StatusCode != http.StatusOK {
		s.cancelRequest()
		s.unregister()
		if resp.StatusCode == 499 {
			resp.Body.Close()
			return io.EOF
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return inference.NewAPIStatusError("Azure TTS request failed", resp.StatusCode, "", string(respBody))
	}
	s.body = resp.Body
	return nil
}

func (s *azureTTSChunkedStream) cancelRequest() {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}

func (s *azureTTSChunkedStream) emitFinal() (*tts.SynthesizedAudio, error) {
	if s.finalSent {
		return nil, io.EOF
	}
	s.finalSent = true
	s.closed.Store(true)
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	if s.body != nil {
		body := s.body
		s.body = nil
		s.carry = 0
		s.hasCarry = false
		_ = body.Close()
	}
	s.unregister()
	return &tts.SynthesizedAudio{IsFinal: true}, nil
}

func (s *azureTTSChunkedStream) failRead(err error) error {
	s.closed.Store(true)
	s.finalSent = true
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	if s.body != nil {
		body := s.body
		s.body = nil
		s.carry = 0
		s.hasCarry = false
		_ = body.Close()
	}
	s.unregister()
	if errors.Is(err, context.DeadlineExceeded) {
		return inference.NewAPITimeoutError(err.Error())
	}
	return inference.NewAPIConnectionError(err.Error())
}

func (s *azureTTSChunkedStream) Close() error {
	if s.closed.Load() {
		s.unregister()
		return nil
	}
	s.closed.Store(true)
	s.finalSent = true
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.req = nil
	s.client = nil
	if s.body == nil {
		s.unregister()
		return nil
	}
	body := s.body
	s.body = nil
	s.carry = 0
	s.hasCarry = false
	_ = body.Close()
	s.unregister()
	return nil
}

func (s *azureTTSChunkedStream) unregister() {
	if s.provider != nil {
		s.provider.unregisterStream(s)
	}
}

// Deprecated: use TTS.
type AzureTTS = TTS

// Deprecated: use TTSOption.
type AzureTTSOption = TTSOption

// Deprecated: use NewTTS.
func NewAzureTTS(apiKey string, region string, voice string, languages ...string) (*TTS, error) {
	return NewTTS(apiKey, region, voice, languages...)
}
