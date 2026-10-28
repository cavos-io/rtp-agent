package google

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"strconv"
	"sync"
	"time"

	speech "cloud.google.com/go/speech/apiv1"
	"cloud.google.com/go/speech/apiv1/speechpb"
	speechv2 "cloud.google.com/go/speech/apiv2"
	speechv2pb "cloud.google.com/go/speech/apiv2/speechpb"
	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/inference"
	"github.com/cavos-io/rtp-agent/core/stt"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const (
	googleSTTMaxSessionDuration           = 240 * time.Second
	googleSTTRequestTimeout               = 10 * time.Second
	googleSTTMaxTransientRestarts         = 5
	googleSTTTransientRestartBackoff      = 200 * time.Millisecond
	googleSTTReplayBufferDuration         = 30 * time.Second
	googleSTTMaxTransientRestartBackoff   = 2 * time.Second
	googleSTTMaxLifetimeTransientRestarts = 50
)

type STT struct {
	migrationMu            sync.Mutex
	updateMu               sync.Mutex
	mu                     sync.Mutex
	reconnects             sync.WaitGroup
	streams                map[*googleSTTStream]struct{}
	client                 googleSpeechClient
	clientV2               googleSpeechV2Client
	newClient              func(context.Context, string) (googleSpeechClient, error)
	newClientV2            func(context.Context, string) (googleSpeechV2Client, error)
	clientGeneration       uint64
	retirements            map[*googleSTTClientRetirement]struct{}
	retirementErrors       []error
	closed                 bool
	model                  string
	language               string
	streaming              bool
	detectLanguage         bool
	interimResults         bool
	finalizeConfirmedTurns bool
	punctuate              bool
	spokenPunctuation      bool
	profanityFilter        bool
	voiceActivityEvents    bool
	sampleRate             int32
	minConfidence          float64
	enableWordTimeOffset   bool
	enableWordConfidence   bool
	speechStartTimeout     time.Duration
	speechStartTimeoutSet  bool
	speechEndTimeout       time.Duration
	speechEndTimeoutSet    bool
	location               string
	project                string
	endpointingSensitivity string
	keywords               []GoogleSTTKeyword
	adaptation             *speechpb.SpeechAdaptation
	adaptationV2           *speechv2pb.SpeechAdaptation
	denoiserConfig         *speechv2pb.DenoiserConfig
	alternativeLanguages   []string
	streamSetupTimeout     time.Duration
}

type googleSpeechClient interface {
	StreamingRecognize(ctx context.Context, opts ...gax.CallOption) (speechpb.Speech_StreamingRecognizeClient, error)
	Recognize(ctx context.Context, req *speechpb.RecognizeRequest, opts ...gax.CallOption) (*speechpb.RecognizeResponse, error)
	Close() error
}

type googleSpeechV2Client interface {
	StreamingRecognize(ctx context.Context, opts ...gax.CallOption) (speechv2pb.Speech_StreamingRecognizeClient, error)
	Recognize(ctx context.Context, req *speechv2pb.RecognizeRequest, opts ...gax.CallOption) (*speechv2pb.RecognizeResponse, error)
	Close() error
}

type googleSTTClientRetirement struct {
	once     sync.Once
	client   googleSpeechClient
	clientV2 googleSpeechV2Client
	err      error
	reported bool
}

func (r *googleSTTClientRetirement) close() error {
	if r == nil {
		return nil
	}
	r.once.Do(func() {
		var clientErr, clientV2Err error
		if r.client != nil {
			clientErr = r.client.Close()
		}
		if r.clientV2 != nil {
			clientV2Err = r.clientV2.Close()
		}
		r.err = errors.Join(clientErr, clientV2Err)
	})
	return r.err
}

type STTOption func(*STT)

type GoogleSTTKeyword struct {
	Value string
	Boost float32
}

func WithGoogleSTTModel(model string) STTOption {
	return func(s *STT) {
		s.model = model
	}
}

func WithGoogleSTTLanguage(language string) STTOption {
	return func(s *STT) {
		s.language = language
	}
}

func WithGoogleSTTStreaming(enabled bool) STTOption {
	return func(s *STT) {
		s.streaming = enabled
	}
}

func WithGoogleSTTDetectLanguage(enabled bool) STTOption {
	return func(s *STT) {
		s.detectLanguage = enabled
	}
}

func WithGoogleSTTInterimResults(enabled bool) STTOption {
	return func(s *STT) {
		s.interimResults = enabled
	}
}

// WithGoogleSTTFinalizeConfirmedTurns allows the agent to half-close a
// finals-only Chirp 3 RPC when the audio turn detector confirms completion or
// speech stays paused past the fallback deadline without a final transcript.
func WithGoogleSTTFinalizeConfirmedTurns(enabled bool) STTOption {
	return func(s *STT) { s.finalizeConfirmedTurns = enabled }
}

func WithGoogleSTTPunctuate(punctuate bool) STTOption {
	return func(s *STT) {
		s.punctuate = punctuate
	}
}

func WithGoogleSTTSpokenPunctuation(spokenPunctuation bool) STTOption {
	return func(s *STT) {
		s.spokenPunctuation = spokenPunctuation
	}
}

func WithGoogleSTTProfanityFilter(profanityFilter bool) STTOption {
	return func(s *STT) {
		s.profanityFilter = profanityFilter
	}
}

func WithGoogleSTTVoiceActivityEvents(enabled bool) STTOption {
	return func(s *STT) {
		s.voiceActivityEvents = enabled
	}
}

func WithGoogleSTTSpeechStartTimeout(timeout time.Duration) STTOption {
	return func(s *STT) {
		s.speechStartTimeout = timeout
		s.speechStartTimeoutSet = true
	}
}

func WithGoogleSTTSpeechEndTimeout(timeout time.Duration) STTOption {
	return func(s *STT) {
		s.speechEndTimeout = timeout
		s.speechEndTimeoutSet = true
	}
}

func WithGoogleSTTEndpointingSensitivity(sensitivity string) STTOption {
	return func(s *STT) {
		s.endpointingSensitivity = sensitivity
	}
}

func WithGoogleSTTProject(project string) STTOption {
	return func(s *STT) {
		s.project = project
	}
}

func WithGoogleSTTWordConfidence(enabled bool) STTOption {
	return func(s *STT) {
		s.enableWordConfidence = enabled
	}
}

func WithGoogleSTTWordTimeOffsets(enabled bool) STTOption {
	return func(s *STT) {
		s.enableWordTimeOffset = enabled
	}
}

func WithGoogleSTTSampleRate(sampleRate int32) STTOption {
	return func(s *STT) {
		s.sampleRate = sampleRate
	}
}

func WithGoogleSTTMinConfidenceThreshold(threshold float64) STTOption {
	return func(s *STT) {
		s.minConfidence = threshold
	}
}

func WithGoogleSTTKeywords(keywords ...GoogleSTTKeyword) STTOption {
	return func(s *STT) {
		s.keywords = append([]GoogleSTTKeyword(nil), keywords...)
	}
}

func WithGoogleSTTAdaptation(adaptation *speechpb.SpeechAdaptation) STTOption {
	return func(s *STT) {
		s.adaptation = adaptation
		s.adaptationV2 = nil
	}
}

func WithGoogleSTTAdaptationV2(adaptation *speechv2pb.SpeechAdaptation) STTOption {
	return func(s *STT) {
		s.adaptation = nil
		s.adaptationV2 = adaptation
	}
}

func WithGoogleSTTDenoiserConfig(config *speechv2pb.DenoiserConfig) STTOption {
	return func(s *STT) {
		s.denoiserConfig = config
	}
}

func WithGoogleSTTAlternativeLanguages(languages ...string) STTOption {
	return func(s *STT) {
		s.alternativeLanguages = append([]string(nil), languages...)
	}
}

func WithGoogleSTTLocation(location string) STTOption {
	return func(s *STT) {
		s.location = location
	}
}

// NewGoogleSTT creates a new STT client using Application Default Credentials,
// or by providing a path to a credentials JSON file.
func NewSTT(credentialsFile string, providerOpts ...STTOption) (*STT, error) {
	ctx := context.Background()
	provider := newGoogleSTTWithClient(nil, providerOpts...)
	if err := googleSTTValidateAdaptation(provider); err != nil {
		return nil, err
	}
	if provider.project == "" {
		project, err := googleProjectFromCredentialsFile(credentialsFile)
		if err != nil {
			return nil, err
		}
		provider.project = project
	}
	provider.newClient = func(ctx context.Context, location string) (googleSpeechClient, error) {
		clientOpts, err := googleSTTClientOptionsForLocation(credentialsFile, location)
		if err != nil {
			return nil, err
		}
		return speech.NewClient(ctx, clientOpts...)
	}
	provider.newClientV2 = func(ctx context.Context, location string) (googleSpeechV2Client, error) {
		clientOpts, err := googleSTTClientOptionsForLocation(credentialsFile, location)
		if err != nil {
			return nil, err
		}
		return speechv2.NewClient(ctx, clientOpts...)
	}

	if err := provider.initializeClient(ctx); err != nil {
		return nil, err
	}

	return provider, nil
}

func (s *STT) initializeClient(ctx context.Context) error {
	if googleSTTUsesV2(s.model) {
		_, err := s.ensureClientV2(ctx)
		return err
	}
	_, err := s.ensureClient(ctx)
	return err
}

func googleSTTClientOptions(credentialsFile string, provider *STT) ([]option.ClientOption, error) {
	return googleSTTClientOptionsForLocation(credentialsFile, provider.location)
}

func googleSTTClientOptionsForLocation(credentialsFile, location string) ([]option.ClientOption, error) {
	clientOpts, err := googleClientOptionsFromCredentialsFile(credentialsFile)
	if err != nil {
		return nil, err
	}
	if endpoint := googleSTTEndpointForLocation(location); endpoint != "" {
		clientOpts = append(clientOpts, option.WithEndpoint(endpoint))
	}
	return clientOpts, nil
}

func newGoogleSTTWithClient(client googleSpeechClient, opts ...STTOption) *STT {
	provider := &STT{
		streams:              make(map[*googleSTTStream]struct{}),
		client:               client,
		model:                "latest_long",
		language:             "en-US",
		streaming:            true,
		detectLanguage:       true,
		interimResults:       true,
		punctuate:            true,
		sampleRate:           16000,
		minConfidence:        0.65,
		enableWordTimeOffset: true,
		location:             "global",
	}
	for _, opt := range opts {
		opt(provider)
	}
	googleSTTSanitizeEndpointing(provider)
	return provider
}

func googleSTTValidateAdaptation(s *STT) error {
	if googleSTTUsesV2(s.model) {
		if s.adaptation != nil {
			return errors.New("adaptation must be cloud_speech_v2.SpeechAdaptation for v2 models")
		}
		return nil
	}
	if s.adaptationV2 != nil {
		return errors.New("adaptation must be resource_v1.SpeechAdaptation for v1 models")
	}
	return nil
}

func newGoogleSTTWithV2Client(client googleSpeechV2Client, opts ...STTOption) *STT {
	provider := newGoogleSTTWithClient(nil, opts...)
	provider.clientV2 = client
	return provider
}

func googleSTTEndpoint(s *STT) string {
	return googleSTTEndpointForLocation(s.location)
}

func googleSTTEndpointForLocation(location string) string {
	if location == "global" {
		return ""
	}

	return location + "-speech.googleapis.com:443"
}

// Label returns the provider-specific STT label.
func (s *STT) Label() string { return "google.STT" }

// Model returns the configured Google STT model.
func (s *STT) Model() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.model
}

// Provider returns the Google STT provider name.
func (s *STT) Provider() string        { return "Google Cloud Platform" }
func (s *STT) InputSampleRate() uint32 { return uint32(s.sampleRate) }
func (s *STT) SupportsTurnFinalization() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finalizeConfirmedTurns && s.model == "chirp_3" && s.streaming && !s.interimResults
}

func (s *STT) Capabilities() stt.STTCapabilities {
	alignedTranscript := ""
	if s.streaming && googleEnableWordTimeOffsets(s) {
		alignedTranscript = "word"
	}
	return stt.STTCapabilities{Streaming: s.streaming, InterimResults: true, Diarization: false, AlignedTranscript: alignedTranscript, OfflineRecognize: true}
}

func (s *STT) UpdateOptions(opts ...STTOption) error {
	if len(opts) == 0 {
		return nil
	}
	s.migrationMu.Lock()
	s.updateMu.Lock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.updateMu.Unlock()
		s.migrationMu.Unlock()
		return io.ErrClosedPipe
	}
	previous := googleSTTCaptureConfig(s)
	oldLanguage := s.language
	oldDetectLanguage := s.detectLanguage
	oldLocation := s.location
	oldAlternativeLanguages := append([]string(nil), s.alternativeLanguages...)
	for _, opt := range opts {
		opt(s)
	}
	googleSTTSanitizeEndpointing(s)
	if err := googleSTTValidateAdaptation(s); err != nil {
		previous.restore(s)
		s.mu.Unlock()
		s.updateMu.Unlock()
		s.migrationMu.Unlock()
		return err
	}
	minConfidence := s.minConfidence
	language := s.language
	languageChanged := oldLanguage != language
	detectLanguageChanged := oldDetectLanguage != s.detectLanguage
	alternativeLanguagesChanged := !googleStringSlicesEqual(oldAlternativeLanguages, s.alternativeLanguages)
	includeAlternativeLanguages := false
	includeAlternativeLanguagesSet := false
	var retiredClient googleSpeechClient
	var retiredClientV2 googleSpeechV2Client
	if oldLocation != s.location {
		s.clientGeneration++
		if s.newClient != nil {
			retiredClient = s.client
			s.client = nil
		}
		if s.newClientV2 != nil {
			retiredClientV2 = s.clientV2
			s.clientV2 = nil
		}
	}
	if languageChanged && googleStringSlicesEqual(oldAlternativeLanguages, s.alternativeLanguages) {
		s.alternativeLanguages = nil
	}
	if languageChanged || alternativeLanguagesChanged {
		includeAlternativeLanguages = true
		includeAlternativeLanguagesSet = true
	} else if detectLanguageChanged {
		includeAlternativeLanguagesSet = true
	}
	streams := make([]*googleSTTStream, 0, len(s.streams))
	for stream := range s.streams {
		streams = append(streams, stream)
	}
	var retirement *googleSTTClientRetirement
	if retiredClient != nil || retiredClientV2 != nil {
		retirement = &googleSTTClientRetirement{client: retiredClient, clientV2: retiredClientV2}
		if s.retirements == nil {
			s.retirements = make(map[*googleSTTClientRetirement]struct{})
		}
		s.retirements[retirement] = struct{}{}
	}
	s.mu.Unlock()

	var reconnects sync.WaitGroup
	for _, stream := range streams {
		stream.updateConfig(minConfidence, language, languageChanged, includeAlternativeLanguages, includeAlternativeLanguagesSet)
		reconnects.Add(1)
		s.reconnects.Add(1)
		go func(stream *googleSTTStream) {
			defer reconnects.Done()
			defer s.reconnects.Done()
			if err := stream.reconnectForUpdatedConfig(); err != nil {
				stream.failWithError(err)
			}
		}(stream)
	}
	s.updateMu.Unlock()
	if len(streams) == 0 {
		if retirement != nil {
			_ = s.closeRetirement(retirement)
		}
		s.migrationMu.Unlock()
		return nil
	}
	go func() {
		reconnects.Wait()
		if retirement != nil {
			_ = s.closeRetirement(retirement)
		}
		s.migrationMu.Unlock()
	}()
	return nil
}

func (s *STT) closeRetirement(retirement *googleSTTClientRetirement) error {
	err := retirement.close()
	s.mu.Lock()
	delete(s.retirements, retirement)
	if err != nil && !retirement.reported {
		retirement.reported = true
		s.retirementErrors = append(s.retirementErrors, err)
	}
	s.mu.Unlock()
	return err
}

type googleSTTConfigState struct {
	model                  string
	language               string
	streaming              bool
	detectLanguage         bool
	interimResults         bool
	finalizeConfirmedTurns bool
	punctuate              bool
	spokenPunctuation      bool
	profanityFilter        bool
	voiceActivityEvents    bool
	sampleRate             int32
	minConfidence          float64
	wordTimeOffset         bool
	wordConfidence         bool
	speechStartTimeout     time.Duration
	speechStartTimeoutSet  bool
	speechEndTimeout       time.Duration
	speechEndTimeoutSet    bool
	location               string
	project                string
	endpointing            string
	keywords               []GoogleSTTKeyword
	adaptation             *speechpb.SpeechAdaptation
	adaptationV2           *speechv2pb.SpeechAdaptation
	denoiserConfig         *speechv2pb.DenoiserConfig
	alternativeLanguages   []string
}

func googleSTTCaptureConfig(s *STT) googleSTTConfigState {
	return googleSTTConfigState{
		model:                  s.model,
		language:               s.language,
		streaming:              s.streaming,
		detectLanguage:         s.detectLanguage,
		interimResults:         s.interimResults,
		finalizeConfirmedTurns: s.finalizeConfirmedTurns,
		punctuate:              s.punctuate,
		spokenPunctuation:      s.spokenPunctuation,
		profanityFilter:        s.profanityFilter,
		voiceActivityEvents:    s.voiceActivityEvents,
		sampleRate:             s.sampleRate,
		minConfidence:          s.minConfidence,
		wordTimeOffset:         s.enableWordTimeOffset,
		wordConfidence:         s.enableWordConfidence,
		speechStartTimeout:     s.speechStartTimeout,
		speechStartTimeoutSet:  s.speechStartTimeoutSet,
		speechEndTimeout:       s.speechEndTimeout,
		speechEndTimeoutSet:    s.speechEndTimeoutSet,
		location:               s.location,
		project:                s.project,
		endpointing:            s.endpointingSensitivity,
		keywords:               append([]GoogleSTTKeyword(nil), s.keywords...),
		adaptation:             s.adaptation,
		adaptationV2:           s.adaptationV2,
		denoiserConfig:         s.denoiserConfig,
		alternativeLanguages:   append([]string(nil), s.alternativeLanguages...),
	}
}

func (c googleSTTConfigState) restore(s *STT) {
	s.model = c.model
	s.language = c.language
	s.streaming = c.streaming
	s.detectLanguage = c.detectLanguage
	s.interimResults = c.interimResults
	s.finalizeConfirmedTurns = c.finalizeConfirmedTurns
	s.punctuate = c.punctuate
	s.spokenPunctuation = c.spokenPunctuation
	s.profanityFilter = c.profanityFilter
	s.voiceActivityEvents = c.voiceActivityEvents
	s.sampleRate = c.sampleRate
	s.minConfidence = c.minConfidence
	s.enableWordTimeOffset = c.wordTimeOffset
	s.enableWordConfidence = c.wordConfidence
	s.speechStartTimeout = c.speechStartTimeout
	s.speechStartTimeoutSet = c.speechStartTimeoutSet
	s.speechEndTimeout = c.speechEndTimeout
	s.speechEndTimeoutSet = c.speechEndTimeoutSet
	s.location = c.location
	s.project = c.project
	s.endpointingSensitivity = c.endpointing
	s.keywords = append([]GoogleSTTKeyword(nil), c.keywords...)
	s.adaptation = c.adaptation
	s.adaptationV2 = c.adaptationV2
	s.denoiserConfig = c.denoiserConfig
	s.alternativeLanguages = append([]string(nil), c.alternativeLanguages...)
}

func (s *STT) Close() error {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	s.mu.Lock()
	s.closed = true
	client := s.client
	clientV2 := s.clientV2
	s.client = nil
	s.clientV2 = nil
	streams := make([]*googleSTTStream, 0, len(s.streams))
	for stream := range s.streams {
		streams = append(streams, stream)
	}
	s.streams = make(map[*googleSTTStream]struct{})
	s.mu.Unlock()

	for _, stream := range streams {
		_ = stream.Close()
	}
	s.reconnects.Wait()
	s.mu.Lock()
	retirements := make([]*googleSTTClientRetirement, 0, len(s.retirements))
	for retirement := range s.retirements {
		retirements = append(retirements, retirement)
	}
	s.mu.Unlock()
	var clientErr, clientV2Err error
	if client != nil {
		clientErr = client.Close()
	}
	if clientV2 != nil {
		clientV2Err = clientV2.Close()
	}
	retirementErrs := make([]error, 0, len(retirements)+2)
	retirementErrs = append(retirementErrs, clientErr, clientV2Err)
	for _, retirement := range retirements {
		_ = s.closeRetirement(retirement)
	}
	s.mu.Lock()
	retirementErrs = append(retirementErrs, s.retirementErrors...)
	s.retirementErrors = nil
	s.mu.Unlock()
	return errors.Join(retirementErrs...)
}

func (s *STT) isClosed() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *STT) registerStream(stream *googleSTTStream) bool {
	if s == nil || stream == nil {
		return false
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = stream.Close()
		return false
	}
	if s.streams == nil {
		s.streams = make(map[*googleSTTStream]struct{})
	}
	s.streams[stream] = struct{}{}
	s.mu.Unlock()
	return true
}

func (s *STT) unregisterStream(stream *googleSTTStream) {
	s.mu.Lock()
	delete(s.streams, stream)
	s.mu.Unlock()
}

func (s *STT) Stream(ctx context.Context, language string) (stt.RecognizeStream, error) {
	if s.isClosed() {
		return nil, io.ErrClosedPipe
	}
	explicitLanguage := language != ""
	if language == "" {
		language = s.language
	}

	gs := &googleSTTStream{
		owner:                       s,
		ctx:                         ctx,
		sessionConnectedAt:          time.Now(),
		language:                    language,
		includeAlternativeLanguages: !explicitLanguage,
		minConfidence:               s.minConfidence,
		events:                      make(chan *stt.SpeechEvent, 10),
		errCh:                       make(chan error, 1),
		done:                        make(chan struct{}),
		replayBuffer:                newGoogleSTTAudioReplayBuffer(googleSTTReplayBufferDuration),
	}
	if googleSTTUsesV2(s.model) {
		stream, err := s.newStreamingRecognizeStreamV2(ctx, language, !explicitLanguage)
		if err != nil {
			return nil, err
		}
		gs.streamV2 = stream
	} else {
		stream, err := s.newStreamingRecognizeStream(ctx, language, !explicitLanguage)
		if err != nil {
			return nil, err
		}
		gs.stream = stream
	}
	if s.isClosed() {
		gs.closeSend()
		return nil, io.ErrClosedPipe
	}

	if !s.registerStream(gs) {
		return nil, io.ErrClosedPipe
	}
	gs.replayBuffer.BeginRPC()
	go gs.readLoop()

	return gs, nil
}

func (s *STT) newStreamingRecognizeStream(ctx context.Context, language string, includeAlternativeLanguages bool) (speechpb.Speech_StreamingRecognizeClient, error) {
	client, err := s.ensureClient(ctx)
	if err != nil {
		return nil, googleSTTStartupError(err)
	}
	stream, err := client.StreamingRecognize(ctx)
	if err != nil {
		return nil, googleSTTStartupError(err)
	}
	err = stream.Send(&speechpb.StreamingRecognizeRequest{
		StreamingRequest: &speechpb.StreamingRecognizeRequest_StreamingConfig{
			StreamingConfig: &speechpb.StreamingRecognitionConfig{
				Config:                    googleRecognitionConfigWithAlternatives(s, language, includeAlternativeLanguages),
				InterimResults:            s.interimResults,
				EnableVoiceActivityEvents: s.voiceActivityEvents,
			},
		},
	})
	if err != nil {
		_ = stream.CloseSend()
		return nil, googleSTTStartupError(err)
	}
	return stream, nil
}

func (s *STT) ensureClient(ctx context.Context) (googleSpeechClient, error) {
	for {
		s.mu.Lock()
		client := s.client
		newClient := s.newClient
		closed := s.closed
		generation := s.clientGeneration
		location := s.location
		s.mu.Unlock()
		if closed {
			return nil, io.ErrClosedPipe
		}
		if client != nil {
			return client, nil
		}
		if newClient == nil {
			return nil, errors.New("google STT v1 client is not configured")
		}
		clientCtx, cancel := context.WithTimeout(ctx, googleSTTRequestTimeout)
		client, err := newClient(clientCtx, location)
		cancel()
		if err != nil {
			s.mu.Lock()
			stale := generation != s.clientGeneration
			closed = s.closed
			s.mu.Unlock()
			if closed {
				return nil, io.ErrClosedPipe
			}
			if stale {
				continue
			}
			return nil, err
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = client.Close()
			return nil, io.ErrClosedPipe
		}
		if generation != s.clientGeneration {
			s.mu.Unlock()
			_ = client.Close()
			continue
		}
		if s.client == nil {
			s.client = client
			s.mu.Unlock()
			return client, nil
		}
		existing := s.client
		s.mu.Unlock()
		_ = client.Close()
		return existing, nil
	}
}

func (s *STT) newStreamingRecognizeStreamV2(ctx context.Context, language string, includeAlternativeLanguages bool) (speechv2pb.Speech_StreamingRecognizeClient, error) {
	if err := googleValidateEndpointingSensitivityV2(s.model, s.endpointingSensitivity); err != nil {
		return nil, googleSTTStartupError(err)
	}
	clientV2, err := s.ensureClientV2(ctx)
	if err != nil {
		return nil, googleSTTStartupError(err)
	}
	recognizer := googleSTTRecognizer(s)
	if recognizer == "" {
		return nil, googleSTTStartupError(errors.New("google STT v2 project is required via WithGoogleSTTProject"))
	}
	configReq := &speechv2pb.StreamingRecognizeRequest{
		Recognizer: recognizer,
		StreamingRequest: &speechv2pb.StreamingRecognizeRequest_StreamingConfig{
			StreamingConfig: googleStreamingRecognitionConfigV2(s, language, includeAlternativeLanguages),
		},
	}

	type v2SetupResult struct {
		stream speechv2pb.Speech_StreamingRecognizeClient
		err    error
	}
	setupCtx, cancelSetup := context.WithCancel(ctx)
	handedOff := false
	defer func() {
		if !handedOff {
			cancelSetup()
		}
	}()
	resultCh := make(chan v2SetupResult, 1)
	go func() {
		stream, err := clientV2.StreamingRecognize(setupCtx)
		if err != nil {
			resultCh <- v2SetupResult{err: err}
			return
		}
		if err := stream.Send(configReq); err != nil {
			_ = stream.CloseSend()
			resultCh <- v2SetupResult{err: err}
			return
		}
		resultCh <- v2SetupResult{stream: stream}
	}()

	drainAbortedSetup := func() {
		go func() {
			if res := <-resultCh; res.stream != nil {
				_ = res.stream.CloseSend()
			}
		}()
	}

	setupTimeout := s.setupTimeout()
	select {
	case res := <-resultCh:
		if res.err != nil {
			return nil, googleSTTStartupError(res.err)
		}
		handedOff = true
		return res.stream, nil
	case <-ctx.Done():
		drainAbortedSetup()
		return nil, googleSTTStartupError(ctx.Err())
	case <-time.After(setupTimeout):
		drainAbortedSetup()
		return nil, googleSTTStartupError(fmt.Errorf("google STT v2 stream setup timed out after %s (model %q, location %q)", setupTimeout, s.model, s.location))
	}
}

func (s *STT) setupTimeout() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.streamSetupTimeout > 0 {
		return s.streamSetupTimeout
	}
	return googleSTTRequestTimeout
}

func (s *STT) ensureClientV2(ctx context.Context) (googleSpeechV2Client, error) {
	for {
		s.mu.Lock()
		clientV2 := s.clientV2
		newClientV2 := s.newClientV2
		closed := s.closed
		generation := s.clientGeneration
		location := s.location
		s.mu.Unlock()
		if closed {
			return nil, io.ErrClosedPipe
		}
		if clientV2 != nil {
			return clientV2, nil
		}
		if newClientV2 == nil {
			return nil, errors.New("google STT v2 client is not configured")
		}
		clientCtx, cancel := context.WithTimeout(ctx, googleSTTRequestTimeout)
		clientV2, err := newClientV2(clientCtx, location)
		cancel()
		if err != nil {
			s.mu.Lock()
			stale := generation != s.clientGeneration
			closed = s.closed
			s.mu.Unlock()
			if closed {
				return nil, io.ErrClosedPipe
			}
			if stale {
				continue
			}
			return nil, err
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = clientV2.Close()
			return nil, io.ErrClosedPipe
		}
		if generation != s.clientGeneration {
			s.mu.Unlock()
			_ = clientV2.Close()
			continue
		}
		if s.clientV2 == nil {
			s.clientV2 = clientV2
			s.mu.Unlock()
			return clientV2, nil
		}
		existing := s.clientV2
		s.mu.Unlock()
		_ = clientV2.Close()
		return existing, nil
	}
}

func (s *STT) Recognize(ctx context.Context, frames []*model.AudioFrame, language string) (*stt.SpeechEvent, error) {
	if s.isClosed() {
		return nil, io.ErrClosedPipe
	}
	explicitLanguage := language != ""
	if language == "" {
		language = s.language
	}

	var buf bytes.Buffer
	for _, f := range frames {
		buf.Write(f.Data)
	}

	if googleSTTUsesV2(s.model) {
		clientV2, err := s.ensureClientV2(ctx)
		if err != nil {
			return nil, googleSTTRecognizeError(err)
		}
		recognizer := googleSTTRecognizer(s)
		if recognizer == "" {
			return nil, googleSTTRecognizeError(errors.New("google STT v2 project is required via WithGoogleSTTProject"))
		}
		resp, err := clientV2.Recognize(ctx, &speechv2pb.RecognizeRequest{
			Recognizer: recognizer,
			Config:     googleRecognitionConfigV2ForFrames(s, language, !explicitLanguage, frames),
			AudioSource: &speechv2pb.RecognizeRequest_Content{
				Content: buf.Bytes(),
			},
		}, gax.WithTimeout(googleSTTRequestTimeout))
		if err != nil {
			return nil, googleSTTRecognizeError(err)
		}
		alternatives, err := googleSpeechDataFromRecognizeResultsV2Strict(resp.GetResults())
		if err != nil {
			return nil, inference.NewAPIConnectionError(err.Error())
		}
		return &stt.SpeechEvent{
			Type:         stt.SpeechEventFinalTranscript,
			Alternatives: alternatives,
		}, nil
	}

	client, err := s.ensureClient(ctx)
	if err != nil {
		return nil, googleSTTRecognizeError(err)
	}
	resp, err := client.Recognize(ctx, &speechpb.RecognizeRequest{
		Config: googleRecognitionConfigForFrames(s, language, !explicitLanguage, frames),
		Audio: &speechpb.RecognitionAudio{
			AudioSource: &speechpb.RecognitionAudio_Content{
				Content: buf.Bytes(),
			},
		},
	}, gax.WithTimeout(googleSTTRequestTimeout))

	if err != nil {
		return nil, googleSTTRecognizeError(err)
	}

	alternatives, err := googleSpeechDataFromRecognizeResultsStrict(resp.Results)
	if err != nil {
		return nil, inference.NewAPIConnectionError(err.Error())
	}
	return &stt.SpeechEvent{
		Type:         stt.SpeechEventFinalTranscript,
		Alternatives: alternatives,
	}, nil
}

func googleRecognitionConfig(s *STT, language string) *speechpb.RecognitionConfig {
	return googleRecognitionConfigWithAlternatives(s, language, true)
}

func googleRecognitionConfigWithAlternatives(s *STT, language string, includeAlternativeLanguages bool) *speechpb.RecognitionConfig {
	return &speechpb.RecognitionConfig{
		Encoding:                   speechpb.RecognitionConfig_LINEAR16,
		SampleRateHertz:            s.sampleRate,
		AudioChannelCount:          1,
		LanguageCode:               language,
		AlternativeLanguageCodes:   googleAlternativeLanguageCodes(s, includeAlternativeLanguages),
		EnableWordTimeOffsets:      googleEnableWordTimeOffsets(s),
		EnableWordConfidence:       s.enableWordConfidence,
		EnableAutomaticPunctuation: s.punctuate,
		EnableSpokenPunctuation:    wrapperspb.Bool(s.spokenPunctuation),
		ProfanityFilter:            s.profanityFilter,
		Model:                      s.model,
		Adaptation:                 googleSpeechAdaptation(s),
	}
}

func googleRecognitionConfigForFrames(s *STT, language string, includeAlternativeLanguages bool, frames []*model.AudioFrame) *speechpb.RecognitionConfig {
	config := googleRecognitionConfigWithAlternatives(s, language, includeAlternativeLanguages)
	haveSampleRate := false
	haveChannels := false
	for _, frame := range frames {
		if frame == nil {
			continue
		}
		if frame.SampleRate > 0 && !haveSampleRate {
			config.SampleRateHertz = int32(frame.SampleRate)
			haveSampleRate = true
		}
		if frame.NumChannels > 0 && !haveChannels {
			config.AudioChannelCount = int32(frame.NumChannels)
			haveChannels = true
		}
		if haveSampleRate && haveChannels {
			break
		}
	}
	return config
}

func googleRecognitionConfigV2ForFrames(s *STT, language string, includeAlternativeLanguages bool, frames []*model.AudioFrame) *speechv2pb.RecognitionConfig {
	config := &speechv2pb.RecognitionConfig{
		DecodingConfig: &speechv2pb.RecognitionConfig_ExplicitDecodingConfig{
			ExplicitDecodingConfig: &speechv2pb.ExplicitDecodingConfig{
				Encoding:          speechv2pb.ExplicitDecodingConfig_LINEAR16,
				SampleRateHertz:   s.sampleRate,
				AudioChannelCount: 1,
			},
		},
		LanguageCodes:  googleLanguageCodesV2(s, language, includeAlternativeLanguages),
		Model:          s.model,
		Adaptation:     googleSpeechAdaptationV2(s),
		DenoiserConfig: s.denoiserConfig,
		Features: &speechv2pb.RecognitionFeatures{
			EnableAutomaticPunctuation: s.punctuate,
			EnableWordTimeOffsets:      googleEnableWordTimeOffsets(s),
			EnableSpokenPunctuation:    s.spokenPunctuation,
			EnableWordConfidence:       s.enableWordConfidence,
			ProfanityFilter:            s.profanityFilter,
		},
	}
	decoding := config.GetExplicitDecodingConfig()
	haveSampleRate := false
	haveChannels := false
	for _, frame := range frames {
		if frame == nil {
			continue
		}
		if frame.SampleRate > 0 && !haveSampleRate {
			decoding.SampleRateHertz = int32(frame.SampleRate)
			haveSampleRate = true
		}
		if frame.NumChannels > 0 && !haveChannels {
			decoding.AudioChannelCount = int32(frame.NumChannels)
			haveChannels = true
		}
		if haveSampleRate && haveChannels {
			break
		}
	}
	return config
}

func googleStreamingRecognitionConfigV2(s *STT, language string, includeAlternativeLanguages bool) *speechv2pb.StreamingRecognitionConfig {
	return &speechv2pb.StreamingRecognitionConfig{
		Config: &speechv2pb.RecognitionConfig{
			DecodingConfig: &speechv2pb.RecognitionConfig_ExplicitDecodingConfig{
				ExplicitDecodingConfig: &speechv2pb.ExplicitDecodingConfig{
					Encoding:          speechv2pb.ExplicitDecodingConfig_LINEAR16,
					SampleRateHertz:   s.sampleRate,
					AudioChannelCount: 1,
				},
			},
			LanguageCodes:  googleLanguageCodesV2(s, language, includeAlternativeLanguages),
			Model:          s.model,
			Adaptation:     googleSpeechAdaptationV2(s),
			DenoiserConfig: s.denoiserConfig,
			Features: &speechv2pb.RecognitionFeatures{
				EnableAutomaticPunctuation: s.punctuate,
				EnableWordTimeOffsets:      googleEnableWordTimeOffsets(s),
				EnableSpokenPunctuation:    s.spokenPunctuation,
				EnableWordConfidence:       s.enableWordConfidence,
				ProfanityFilter:            s.profanityFilter,
			},
		},
		StreamingFeatures: googleStreamingRecognitionFeaturesV2(s),
	}
}

func googleStreamingRecognitionFeaturesV2(s *STT) *speechv2pb.StreamingRecognitionFeatures {
	timeout := googleVoiceActivityTimeoutV2(s)
	return &speechv2pb.StreamingRecognitionFeatures{
		InterimResults:            s.interimResults,
		EnableVoiceActivityEvents: s.voiceActivityEvents || timeout != nil,
		VoiceActivityTimeout:      timeout,
		EndpointingSensitivity:    googleEndpointingSensitivityV2(s.model, s.endpointingSensitivity),
	}
}

func googleLanguageCodesV2(s *STT, language string, includeAlternativeLanguages bool) []string {
	languages := []string{language}
	languages = append(languages, googleAlternativeLanguageCodes(s, includeAlternativeLanguages)...)
	return languages
}

func googleVoiceActivityTimeoutV2(s *STT) *speechv2pb.StreamingRecognitionFeatures_VoiceActivityTimeout {
	if !s.speechStartTimeoutSet && !s.speechEndTimeoutSet {
		return nil
	}
	timeout := &speechv2pb.StreamingRecognitionFeatures_VoiceActivityTimeout{}
	if s.speechStartTimeoutSet {
		timeout.SpeechStartTimeout = durationpb.New(s.speechStartTimeout)
	}
	if s.speechEndTimeoutSet {
		timeout.SpeechEndTimeout = durationpb.New(s.speechEndTimeout)
	}
	return timeout
}

func googleEndpointingSensitivityV2(model string, value string) speechv2pb.StreamingRecognitionFeatures_EndpointingSensitivity {
	if model != "chirp_3" {
		return speechv2pb.StreamingRecognitionFeatures_ENDPOINTING_SENSITIVITY_UNSPECIFIED
	}
	if enum, ok := speechv2pb.StreamingRecognitionFeatures_EndpointingSensitivity_value[value]; ok {
		return speechv2pb.StreamingRecognitionFeatures_EndpointingSensitivity(enum)
	}
	return speechv2pb.StreamingRecognitionFeatures_ENDPOINTING_SENSITIVITY_UNSPECIFIED
}

func googleValidateEndpointingSensitivityV2(model string, value string) error {
	if model != "chirp_3" || value == "" {
		return nil
	}
	if _, ok := speechv2pb.StreamingRecognitionFeatures_EndpointingSensitivity_value[value]; ok {
		return nil
	}
	return fmt.Errorf("invalid Google STT endpointing_sensitivity %q", value)
}

func googleSTTRecognizer(s *STT) string {
	if s == nil {
		return ""
	}
	project := s.project
	if project == "" {
		project = googleProjectFromADCEnv()
	}
	if project == "" {
		return ""
	}
	location := s.location
	return "projects/" + project + "/locations/" + location + "/recognizers/_"
}

func googleAlternativeLanguageCodes(s *STT, include bool) []string {
	if s == nil || !include || !s.detectLanguage {
		return nil
	}
	return append([]string(nil), s.alternativeLanguages...)
}

func googleStringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func googleSpeechAdaptation(s *STT) *speechpb.SpeechAdaptation {
	if s == nil {
		return nil
	}
	if s.adaptation != nil {
		return s.adaptation
	}
	if len(s.keywords) == 0 {
		return nil
	}
	phrases := make([]*speechpb.PhraseSet_Phrase, 0, len(s.keywords))
	for _, keyword := range s.keywords {
		phrases = append(phrases, &speechpb.PhraseSet_Phrase{
			Value: keyword.Value,
			Boost: keyword.Boost,
		})
	}
	if len(phrases) == 0 {
		return nil
	}
	return &speechpb.SpeechAdaptation{
		PhraseSets: []*speechpb.PhraseSet{{
			Name:    "keywords",
			Phrases: phrases,
		}},
	}
}

func googleSpeechAdaptationV2(s *STT) *speechv2pb.SpeechAdaptation {
	if s == nil {
		return nil
	}
	if s.adaptationV2 != nil {
		return s.adaptationV2
	}
	if len(s.keywords) == 0 {
		return nil
	}
	phrases := make([]*speechv2pb.PhraseSet_Phrase, 0, len(s.keywords))
	for _, keyword := range s.keywords {
		phrases = append(phrases, &speechv2pb.PhraseSet_Phrase{
			Value: keyword.Value,
			Boost: keyword.Boost,
		})
	}
	if len(phrases) == 0 {
		return nil
	}
	return &speechv2pb.SpeechAdaptation{
		PhraseSets: []*speechv2pb.SpeechAdaptation_AdaptationPhraseSet{{
			Value: &speechv2pb.SpeechAdaptation_AdaptationPhraseSet_InlinePhraseSet{
				InlinePhraseSet: &speechv2pb.PhraseSet{
					DisplayName: "keywords",
					Phrases:     phrases,
				},
			},
		}},
	}
}

func googleEnableWordTimeOffsets(s *STT) bool {
	if s.model == "chirp_3" {
		return false
	}
	return s.enableWordTimeOffset
}

func googleSTTUsesV2(model string) bool {
	switch model {
	case "telephony", "chirp_2", "chirp_3":
		return true
	default:
		return false
	}
}

func googleSTTSanitizeEndpointing(s *STT) {
	if s == nil || s.model == "chirp_3" {
		return
	}
	s.endpointingSensitivity = ""
}

func googleSpeechDataFromAlternative(alt *speechpb.SpeechRecognitionAlternative) stt.SpeechData {
	return googleSpeechDataFromAlternativeOffset(alt, 0)
}

func googleSpeechDataFromAlternativeOffset(alt *speechpb.SpeechRecognitionAlternative, startTimeOffset float64) stt.SpeechData {
	if alt == nil {
		return stt.SpeechData{}
	}

	data := stt.SpeechData{
		Text:       alt.GetTranscript(),
		Confidence: float64(alt.GetConfidence()),
		Words:      googleTimedStringsOffset(alt.GetWords(), startTimeOffset),
	}
	googleApplySpeechDataTiming(&data, alt.GetWords(), startTimeOffset)
	return data
}

func googleSpeechDataFromRecognizeResults(results []*speechpb.SpeechRecognitionResult) []stt.SpeechData {
	if len(results) == 0 {
		return []stt.SpeechData{}
	}
	var text string
	var confidence float64
	var count int
	var firstWords []*speechpb.WordInfo
	var lastWords []*speechpb.WordInfo
	for _, result := range results {
		if len(result.GetAlternatives()) == 0 {
			continue
		}
		alt := result.GetAlternatives()[0]
		text += alt.GetTranscript()
		confidence += float64(alt.GetConfidence())
		if count == 0 {
			firstWords = alt.GetWords()
		}
		lastWords = alt.GetWords()
		count++
	}
	if count == 0 {
		return []stt.SpeechData{}
	}
	data := stt.SpeechData{
		Language:   googleRecognizeResultLanguage(results),
		Text:       text,
		Confidence: confidence / float64(count),
		Words:      googleTimedStrings(firstWords),
	}
	googleApplyRecognizeSpeechDataTiming(&data, firstWords, lastWords)
	return []stt.SpeechData{data}
}

func googleSpeechDataFromRecognizeResultsStrict(results []*speechpb.SpeechRecognitionResult) ([]stt.SpeechData, error) {
	for _, result := range results {
		if len(result.GetAlternatives()) == 0 {
			return nil, errors.New("google STT recognize result missing alternatives")
		}
	}
	return googleSpeechDataFromRecognizeResults(results), nil
}

func googleSpeechDataFromRecognizeResultsV2(results []*speechv2pb.SpeechRecognitionResult) []stt.SpeechData {
	if len(results) == 0 {
		return []stt.SpeechData{}
	}
	var text string
	var confidence float64
	var count int
	var firstWords []*speechv2pb.WordInfo
	var lastWords []*speechv2pb.WordInfo
	for _, result := range results {
		if len(result.GetAlternatives()) == 0 {
			continue
		}
		alt := result.GetAlternatives()[0]
		text += alt.GetTranscript()
		confidence += float64(alt.GetConfidence())
		if count == 0 {
			firstWords = alt.GetWords()
		}
		lastWords = alt.GetWords()
		count++
	}
	if count == 0 {
		return []stt.SpeechData{}
	}
	data := stt.SpeechData{
		Language:   googleRecognizeResultLanguageV2(results),
		Text:       text,
		Confidence: confidence / float64(count),
		Words:      googleTimedStringsOffsetV2(firstWords, 0),
	}
	googleApplyRecognizeSpeechDataTimingV2(&data, firstWords, lastWords)
	return []stt.SpeechData{data}
}

func googleSpeechDataFromRecognizeResultsV2Strict(results []*speechv2pb.SpeechRecognitionResult) ([]stt.SpeechData, error) {
	for _, result := range results {
		if len(result.GetAlternatives()) == 0 {
			return nil, errors.New("google STT recognize result missing alternatives")
		}
	}
	return googleSpeechDataFromRecognizeResultsV2(results), nil
}

func googleRecognizeResultLanguage(results []*speechpb.SpeechRecognitionResult) string {
	if len(results) == 0 {
		return ""
	}
	return results[0].GetLanguageCode()
}

func googleRecognizeResultLanguageV2(results []*speechv2pb.SpeechRecognitionResult) string {
	if len(results) == 0 {
		return ""
	}
	return results[0].GetLanguageCode()
}

func googleApplyRecognizeSpeechDataTiming(data *stt.SpeechData, firstWords []*speechpb.WordInfo, lastWords []*speechpb.WordInfo) {
	if data == nil || len(firstWords) == 0 || len(lastWords) == 0 {
		return
	}
	data.StartTime = firstWords[0].GetStartTime().AsDuration().Seconds()
	data.EndTime = lastWords[len(lastWords)-1].GetEndTime().AsDuration().Seconds()
}

func googleApplyRecognizeSpeechDataTimingV2(data *stt.SpeechData, firstWords []*speechv2pb.WordInfo, lastWords []*speechv2pb.WordInfo) {
	if data == nil || len(firstWords) == 0 || len(lastWords) == 0 {
		return
	}
	data.StartTime = firstWords[0].GetStartOffset().AsDuration().Seconds()
	data.EndTime = lastWords[len(lastWords)-1].GetEndOffset().AsDuration().Seconds()
}

func googleTimedStrings(words []*speechpb.WordInfo) []stt.TimedString {
	return googleTimedStringsOffset(words, 0)
}

func googleTimedStringsOffset(words []*speechpb.WordInfo, startTimeOffset float64) []stt.TimedString {
	if len(words) == 0 {
		return nil
	}

	timed := make([]stt.TimedString, 0, len(words))
	for _, word := range words {
		timed = append(timed, stt.TimedString{
			Text:            word.GetWord(),
			StartTime:       word.GetStartTime().AsDuration().Seconds() + startTimeOffset,
			EndTime:         word.GetEndTime().AsDuration().Seconds() + startTimeOffset,
			StartTimeOffset: startTimeOffset,
			Confidence:      float64(word.GetConfidence()),
			SpeakerID:       googleSpeakerID(word),
		})
	}
	return timed
}

func googleSpeakerID(word *speechpb.WordInfo) string {
	return word.GetSpeakerLabel()
}

type googleSTTStream struct {
	mu                          sync.Mutex
	owner                       *STT
	ctx                         context.Context
	stream                      speechpb.Speech_StreamingRecognizeClient
	streamV2                    speechv2pb.Speech_StreamingRecognizeClient
	sessionConnectedAt          time.Time
	language                    string
	includeAlternativeLanguages bool
	minConfidence               float64
	events                      chan *stt.SpeechEvent
	errCh                       chan error
	pendingErr                  error
	closed                      bool
	inputClosed                 bool
	callerClosedInput           bool
	audioPushed                 bool
	pushedSampleRate            uint32
	inputAudio                  googleSTTInputAudioNormalizer
	timingMu                    sync.Mutex
	startTimeOffset             float64
	startTime                   float64
	transientRestarts           int
	totalTransientRestarts      int
	internalErr                 error
	restarting                  bool
	replayBuffer                *googleSTTAudioReplayBuffer
	resultClock                 googleSTTResultClock
	done                        chan struct{}
	doneOnce                    sync.Once
}

type googleSTTInputAudioNormalizer struct {
	sampleRate  uint32
	numChannels uint32
	targetRate  uint32
	remainder   uint64
	lastSample  []byte
}

func (n *googleSTTInputAudioNormalizer) normalize(frame *model.AudioFrame, targetRate uint32) (*model.AudioFrame, error) {
	if frame == nil || targetRate == 0 || frame.SampleRate == targetRate {
		n.reset()
		return frame, nil
	}
	if frame.SampleRate == 0 {
		return nil, errors.New("cannot resample audio with zero sample rate")
	}
	if frame.NumChannels == 0 {
		return nil, errors.New("cannot resample audio with zero channels")
	}
	if len(frame.Data)%2 != 0 {
		return nil, errors.New("cannot resample non-16-bit PCM audio")
	}
	samplesPerChannel := frame.SamplesPerChannel
	if samplesPerChannel == 0 {
		samplesPerChannel = uint32(len(frame.Data)) / frame.NumChannels / 2
	}
	expectedBytes := int(samplesPerChannel * frame.NumChannels * 2)
	if len(frame.Data) < expectedBytes {
		return nil, errors.New("audio frame data is shorter than declared sample count")
	}
	if n.sampleRate != frame.SampleRate || n.numChannels != frame.NumChannels || n.targetRate != targetRate {
		n.sampleRate = frame.SampleRate
		n.numChannels = frame.NumChannels
		n.targetRate = targetRate
		n.remainder = 0
		n.lastSample = nil
	}
	if samplesPerChannel == 0 {
		return &model.AudioFrame{
			SampleRate:        targetRate,
			NumChannels:       frame.NumChannels,
			SamplesPerChannel: 0,
			ParticipantID:     frame.ParticipantID,
		}, nil
	}

	scaledSamples := uint64(samplesPerChannel)*uint64(targetRate) + n.remainder
	outSamples := uint32(scaledSamples / uint64(frame.SampleRate))
	n.remainder = scaledSamples % uint64(frame.SampleRate)
	out := make([]byte, int(outSamples*frame.NumChannels*2))
	channelCount := int(frame.NumChannels)
	for outIdx := uint32(0); outIdx < outSamples; outIdx++ {
		srcIdx := uint32(uint64(outIdx) * uint64(frame.SampleRate) / uint64(targetRate))
		if srcIdx >= samplesPerChannel {
			srcIdx = samplesPerChannel - 1
		}
		for ch := 0; ch < channelCount; ch++ {
			inOffset := (int(srcIdx)*channelCount + ch) * 2
			outOffset := (int(outIdx)*channelCount + ch) * 2
			copy(out[outOffset:outOffset+2], frame.Data[inOffset:inOffset+2])
		}
	}
	if n.remainder > 0 {
		offset := int((samplesPerChannel - 1) * frame.NumChannels * 2)
		n.lastSample = append(n.lastSample[:0], frame.Data[offset:offset+int(frame.NumChannels*2)]...)
	} else {
		n.lastSample = nil
	}

	return &model.AudioFrame{
		Data:              out,
		SampleRate:        targetRate,
		NumChannels:       frame.NumChannels,
		SamplesPerChannel: outSamples,
		ParticipantID:     frame.ParticipantID,
	}, nil
}

func (n *googleSTTInputAudioNormalizer) flush() *model.AudioFrame {
	if n == nil || n.remainder == 0 || len(n.lastSample) == 0 || n.targetRate == 0 || n.numChannels == 0 {
		return nil
	}
	frame := &model.AudioFrame{
		Data:              append([]byte(nil), n.lastSample...),
		SampleRate:        n.targetRate,
		NumChannels:       n.numChannels,
		SamplesPerChannel: 1,
	}
	n.remainder = 0
	n.lastSample = nil
	return frame
}

func (n *googleSTTInputAudioNormalizer) reset() {
	n.sampleRate = 0
	n.numChannels = 0
	n.targetRate = 0
	n.remainder = 0
	n.lastSample = nil
}

func googleSTTMonoAudioFrame(frame *model.AudioFrame) (*model.AudioFrame, error) {
	if frame == nil || frame.NumChannels <= 1 {
		return frame, nil
	}
	if len(frame.Data)%2 != 0 {
		return nil, errors.New("cannot downmix non-16-bit PCM audio")
	}
	samplesPerChannel := frame.SamplesPerChannel
	if samplesPerChannel == 0 && len(frame.Data) != 0 {
		bytesPerSampleSet := int(frame.NumChannels * 2)
		if len(frame.Data)%bytesPerSampleSet != 0 {
			return nil, errors.New("audio frame data is not aligned to declared channels")
		}
		samplesPerChannel = uint32(len(frame.Data) / bytesPerSampleSet)
	}
	expectedBytes := int(samplesPerChannel * frame.NumChannels * 2)
	if len(frame.Data) < expectedBytes {
		return nil, errors.New("audio frame data is shorter than declared sample count")
	}
	if samplesPerChannel == 0 {
		return &model.AudioFrame{
			SampleRate:        frame.SampleRate,
			NumChannels:       1,
			SamplesPerChannel: 0,
			ParticipantID:     frame.ParticipantID,
		}, nil
	}

	channelCount := int(frame.NumChannels)
	out := make([]byte, int(samplesPerChannel*2))
	for sample := 0; sample < int(samplesPerChannel); sample++ {
		var sum int32
		for ch := 0; ch < channelCount; ch++ {
			offset := (sample*channelCount + ch) * 2
			sum += int32(int16(binary.LittleEndian.Uint16(frame.Data[offset:])))
		}
		avg := int16(sum / int32(channelCount))
		binary.LittleEndian.PutUint16(out[sample*2:], uint16(avg))
	}

	return &model.AudioFrame{
		Data:              out,
		SampleRate:        frame.SampleRate,
		NumChannels:       1,
		SamplesPerChannel: samplesPerChannel,
		ParticipantID:     frame.ParticipantID,
	}, nil
}

func (s *googleSTTStream) readLoop() {
	defer close(s.events)
	for {
		var switched bool
		if s.usesV2() {
			switched = s.readLoopV2()
		} else {
			switched = s.readLoopV1()
		}
		if !switched {
			return
		}
	}
}

func (s *googleSTTStream) readLoopV1() bool {
	var lastUsageEventTime float64
	var usageStream speechpb.Speech_StreamingRecognizeClient
	var speechStarted bool
	for {
		stream := s.currentStream()
		if stream == nil {
			if s.currentStreamV2() != nil {
				return true
			}
			s.terminate()
			return false
		}
		if stream != usageStream {
			lastUsageEventTime = 0
			usageStream = stream
		}
		resp, err := stream.Recv()
		if err != nil {
			if s.currentStream() != stream {
				return true
			}
			if s.shouldRestartAfterConflict(err) {
				restarted, restartErr := s.restartStreamWithError(stream)
				if restarted {
					if speechStarted {
						s.events <- &stt.SpeechEvent{Type: stt.SpeechEventEndOfSpeech}
						speechStarted = false
					}
					lastUsageEventTime = 0
					continue
				}
				if restartErr != nil {
					err = restartErr
				}
			} else if googleSTTStatusTransient(err) && s.markTransientRestart() {
				proceed := s.waitBeforeRestart(s.transientRestartBackoff(err))
				var restarted bool
				var restartErr error
				if proceed {
					restarted, restartErr = s.restartStreamWithError(stream)
				}
				if restarted {
					if replayErr := s.replayBufferedFrames(); replayErr != nil {
						restarted = false
						restartErr = replayErr
					}
				}
				s.endTransientRestart()
				if restarted {
					if speechStarted {
						s.events <- &stt.SpeechEvent{Type: stt.SpeechEventEndOfSpeech}
						speechStarted = false
					}
					lastUsageEventTime = 0
					continue
				}
				if restartErr != nil {
					err = restartErr
				}
			}
			if s.isClosed() {
				if err != io.EOF {
					s.recordInternalError(googleSTTStreamError(err))
				}
				s.terminate()
				return false
			}
			if err != io.EOF {
				s.errCh <- googleSTTStreamError(err)
			}
			s.terminate()
			return false
		}
		if s.isClosed() {
			s.terminate()
			return false
		}

		switch resp.GetSpeechEventType() {
		case speechpb.StreamingRecognizeResponse_SPEECH_ACTIVITY_BEGIN:
			s.events <- &stt.SpeechEvent{Type: stt.SpeechEventStartOfSpeech}
			speechStarted = true
		case speechpb.StreamingRecognizeResponse_SPEECH_ACTIVITY_END:
			s.events <- &stt.SpeechEvent{Type: stt.SpeechEventEndOfSpeech}
			speechStarted = false
		}

		if resp.GetSpeechEventType() == speechpb.StreamingRecognizeResponse_SPEECH_EVENT_UNSPECIFIED {
			if len(resp.Results) > 0 {
				s.acknowledgeFinalResults(resp.Results)
				data, eventType, ok := googleSpeechDataFromStreamingResultsOffset(resp.Results, s.currentMinConfidence(), s.currentStartTimeOffset())
				if !ok {
					continue
				}
				if eventType == stt.SpeechEventFinalTranscript {
					s.resetTransientRestarts()
				}
				s.events <- &stt.SpeechEvent{
					Type:         eventType,
					Alternatives: []stt.SpeechData{data},
				}
				if eventType == stt.SpeechEventFinalTranscript && s.shouldRestartAfterMaxSession(stream) {
					if speechStarted {
						s.events <- &stt.SpeechEvent{Type: stt.SpeechEventEndOfSpeech}
						speechStarted = false
					}
					restarted, restartErr := s.restartStreamWithError(stream)
					if restarted {
						lastUsageEventTime = 0
						continue
					}
					if restartErr != nil {
						s.errCh <- googleSTTStreamError(restartErr)
						s.terminate()
						return false
					}
				}
			}
		}

		if audioDuration := googleStreamingAudioDuration(resp, lastUsageEventTime); audioDuration > 0 {
			s.events <- &stt.SpeechEvent{
				Type:      stt.SpeechEventRecognitionUsage,
				RequestID: strconv.FormatInt(resp.GetRequestId(), 10),
				RecognitionUsage: &stt.RecognitionUsage{
					AudioDuration: audioDuration,
				},
			}
			lastUsageEventTime += audioDuration
		}
	}
}

func (s *googleSTTStream) readLoopV2() bool {
	var speechStarted bool
	var lastUsageEventTime float64
	var usageStream speechv2pb.Speech_StreamingRecognizeClient
	for {
		stream := s.currentStreamV2()
		if stream == nil {
			if s.currentStream() != nil {
				return true
			}
			s.terminate()
			return false
		}
		if stream != usageStream {
			lastUsageEventTime = 0
			usageStream = stream
		}
		resp, err := stream.Recv()
		if err != nil {
			if s.currentStreamV2() != stream {
				return true
			}
			if s.shouldRestartAfterConflict(err) {
				restarted, restartErr := s.restartStreamV2WithError(stream)
				if restarted {
					if speechStarted {
						s.events <- &stt.SpeechEvent{Type: stt.SpeechEventEndOfSpeech}
						speechStarted = false
					}
					lastUsageEventTime = 0
					continue
				}
				if restartErr != nil {
					err = restartErr
				}
			} else if googleSTTStatusTransient(err) && s.markTransientRestart() {
				proceed := s.waitBeforeRestart(s.transientRestartBackoff(err))
				var restarted bool
				var restartErr error
				if proceed {
					restarted, restartErr = s.restartStreamV2WithError(stream)
				}
				if restarted {
					if replayErr := s.replayBufferedFrames(); replayErr != nil {
						restarted = false
						restartErr = replayErr
					}
				}
				s.endTransientRestart()
				if restarted {
					if speechStarted {
						s.events <- &stt.SpeechEvent{Type: stt.SpeechEventEndOfSpeech}
						speechStarted = false
					}
					lastUsageEventTime = 0
					continue
				}
				if restartErr != nil {
					err = restartErr
				}
			}
			if s.isClosed() {
				if err != io.EOF {
					s.recordInternalError(googleSTTStreamError(err))
				}
				s.terminate()
				return false
			}
			if err != io.EOF {
				s.errCh <- googleSTTStreamError(err)
			}
			s.terminate()
			return false
		}
		if s.isClosed() {
			s.terminate()
			return false
		}

		switch resp.GetSpeechEventType() {
		case speechv2pb.StreamingRecognizeResponse_SPEECH_ACTIVITY_BEGIN:
			s.events <- &stt.SpeechEvent{Type: stt.SpeechEventStartOfSpeech}
			speechStarted = true
		case speechv2pb.StreamingRecognizeResponse_SPEECH_ACTIVITY_END:
			s.events <- &stt.SpeechEvent{Type: stt.SpeechEventEndOfSpeech}
			speechStarted = false
		}

		if resp.GetSpeechEventType() == speechv2pb.StreamingRecognizeResponse_SPEECH_EVENT_TYPE_UNSPECIFIED {
			if len(resp.Results) > 0 {
				s.acknowledgeFinalResultsV2(resp.Results)
				data, eventType, resultEnd, ok := googleSpeechDataFromStreamingResultsV2(resp.Results, s.currentMinConfidence(), s.currentStartTimeOffset())
				if !ok {
					continue
				}
				if eventType == stt.SpeechEventFinalTranscript {
					s.resetTransientRestarts()
				}
				s.events <- &stt.SpeechEvent{
					Type:          eventType,
					Alternatives:  []stt.SpeechData{data},
					SpeechEndTime: s.finalAudioEndV2(stream, resultEnd),
				}
				if eventType == stt.SpeechEventFinalTranscript && s.shouldRestartAfterMaxSessionV2(stream) {
					if speechStarted {
						s.events <- &stt.SpeechEvent{Type: stt.SpeechEventEndOfSpeech}
						speechStarted = false
					}
					restarted, restartErr := s.restartStreamV2WithError(stream)
					if restarted {
						lastUsageEventTime = 0
						continue
					}
					if restartErr != nil {
						s.errCh <- googleSTTStreamError(restartErr)
						s.terminate()
						return false
					}
				}
			}
		}

		if audioDuration := googleStreamingAudioDurationV2(resp, lastUsageEventTime); audioDuration > 0 {
			s.events <- &stt.SpeechEvent{
				Type:      stt.SpeechEventRecognitionUsage,
				RequestID: googleStreamingRequestIDV2(resp),
				RecognitionUsage: &stt.RecognitionUsage{
					AudioDuration: audioDuration,
				},
			}
			lastUsageEventTime += audioDuration
		}
	}
}

func (s *googleSTTStream) currentStream() speechpb.Speech_StreamingRecognizeClient {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stream
}

func (s *googleSTTStream) currentStreamV2() speechv2pb.Speech_StreamingRecognizeClient {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streamV2
}

func (s *googleSTTStream) usesV2() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streamV2 != nil
}

func (s *googleSTTStream) shouldRestartAfterConflict(err error) bool {
	if status.Code(err) != codes.AlreadyExists {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && !s.inputClosed
}

func (s *googleSTTStream) markTransientRestart() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.inputClosed {
		return false
	}
	if s.transientRestarts >= googleSTTMaxTransientRestarts {
		return false
	}
	if s.totalTransientRestarts >= googleSTTMaxLifetimeTransientRestarts {
		return false
	}
	s.transientRestarts++
	s.totalTransientRestarts++
	s.restarting = true
	return true
}

func (s *googleSTTStream) replayBufferedFrames() error {
	replayed := 0
	s.mu.Lock()
	s.replayBuffer.BeginRPC()
	s.mu.Unlock()
	for {
		s.mu.Lock()
		frames := s.replayBuffer.FramesFrom(replayed)
		streamV2 := s.streamV2
		stream := s.stream
		if len(frames) == 0 {
			s.restarting = false
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()

		for _, frame := range frames {
			if err := sendGoogleSTTReplayFrame(stream, streamV2, frame.AudioFrame); err != nil {
				return err
			}
			s.mu.Lock()
			if streamV2 != nil && streamV2 == s.streamV2 {
				s.resultClock.append(frame.AudioFrame, frame.receivedAt)
			}
			s.mu.Unlock()
		}
		replayed += len(frames)
	}
}

func (s *googleSTTStream) endTransientRestart() {
	s.mu.Lock()
	s.restarting = false
	s.mu.Unlock()
}

func sendGoogleSTTReplayFrame(stream speechpb.Speech_StreamingRecognizeClient, streamV2 speechv2pb.Speech_StreamingRecognizeClient, frame *model.AudioFrame) error {
	switch {
	case streamV2 != nil:
		return streamV2.Send(&speechv2pb.StreamingRecognizeRequest{StreamingRequest: &speechv2pb.StreamingRecognizeRequest_Audio{Audio: frame.Data}})
	case stream != nil:
		return stream.Send(&speechpb.StreamingRecognizeRequest{StreamingRequest: &speechpb.StreamingRecognizeRequest_AudioContent{AudioContent: frame.Data}})
	default:
		return io.ErrClosedPipe
	}
}

func (s *googleSTTStream) transientRestartBackoff(err error) time.Duration {
	if !googleSTTStatusRateLimited(err) {
		return googleSTTJitteredBackoff(googleSTTTransientRestartBackoff)
	}
	s.mu.Lock()
	attempt := s.transientRestarts
	s.mu.Unlock()
	if attempt < 1 {
		attempt = 1
	}
	backoff := googleSTTTransientRestartBackoff << (attempt - 1)
	if backoff > googleSTTMaxTransientRestartBackoff {
		backoff = googleSTTMaxTransientRestartBackoff
	}
	return googleSTTJitteredBackoff(backoff)
}

func googleSTTJitteredBackoff(d time.Duration) time.Duration {
	return d - d/4 + time.Duration(rand.Int63n(int64(d)/2+1))
}

func googleSTTStatusRateLimited(err error) bool {
	return status.Code(err) == codes.ResourceExhausted
}

func (s *googleSTTStream) waitBeforeRestart(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	var ctxDone <-chan struct{}
	if s.ctx != nil {
		ctxDone = s.ctx.Done()
	}
	select {
	case <-timer.C:
		return true
	case <-s.done:
		return false
	case <-ctxDone:
		return false
	}
}

func (s *googleSTTStream) signalDone() {
	if s.done == nil {
		return
	}
	s.doneOnce.Do(func() { close(s.done) })
}

func (s *googleSTTStream) resetTransientRestarts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transientRestarts = 0
}

func (s *googleSTTStream) acknowledgeFinalResults(results []*speechpb.StreamingRecognitionResult) {
	var end time.Duration
	for _, result := range results {
		if result.GetIsFinal() && result.GetResultEndTime() != nil {
			end = max(end, result.GetResultEndTime().AsDuration())
		}
	}
	if end <= 0 {
		return
	}
	s.mu.Lock()
	s.replayBuffer.Acknowledge(end)
	s.mu.Unlock()
}

func (s *googleSTTStream) acknowledgeFinalResultsV2(results []*speechv2pb.StreamingRecognitionResult) {
	var end time.Duration
	for _, result := range results {
		if result.GetIsFinal() && result.GetResultEndOffset() != nil {
			end = max(end, result.GetResultEndOffset().AsDuration())
		}
	}
	if end <= 0 {
		return
	}
	s.mu.Lock()
	s.replayBuffer.Acknowledge(end)
	s.mu.Unlock()
}

func (s *googleSTTStream) shouldRestartAfterMaxSession(stream speechpb.Speech_StreamingRecognizeClient) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && !s.inputClosed && s.stream == stream && !s.sessionConnectedAt.IsZero() && time.Since(s.sessionConnectedAt) > googleSTTMaxSessionDuration
}

func (s *googleSTTStream) shouldRestartAfterMaxSessionV2(stream speechv2pb.Speech_StreamingRecognizeClient) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && !s.inputClosed && s.streamV2 == stream && !s.sessionConnectedAt.IsZero() && time.Since(s.sessionConnectedAt) > googleSTTMaxSessionDuration
}

func (s *googleSTTStream) restartStreamWithError(old speechpb.Speech_StreamingRecognizeClient) (bool, error) {
	_ = old.CloseSend()
	stream, err := s.owner.newStreamingRecognizeStream(s.ctx, s.language, s.includeAlternativeLanguages)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	if s.closed || s.inputClosed || s.stream != old {
		s.mu.Unlock()
		_ = stream.CloseSend()
		return false, nil
	}
	s.stream = stream
	s.sessionConnectedAt = time.Now()
	s.audioPushed = false
	s.mu.Unlock()
	return true, nil
}

func (s *googleSTTStream) restartFromV2ToV1WithError(old speechv2pb.Speech_StreamingRecognizeClient) (bool, error) {
	_ = old.CloseSend()
	stream, err := s.owner.newStreamingRecognizeStream(s.ctx, s.language, s.includeAlternativeLanguages)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	if s.closed || s.inputClosed || s.streamV2 != old {
		s.mu.Unlock()
		_ = stream.CloseSend()
		return false, nil
	}
	s.stream = stream
	s.streamV2 = nil
	s.sessionConnectedAt = time.Now()
	s.audioPushed = false
	s.mu.Unlock()
	return true, nil
}

func (s *googleSTTStream) restartStreamV2WithError(old speechv2pb.Speech_StreamingRecognizeClient) (bool, error) {
	_ = old.CloseSend()
	stream, err := s.owner.newStreamingRecognizeStreamV2(s.ctx, s.language, s.includeAlternativeLanguages)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	if s.closed || s.inputClosed || s.streamV2 != old {
		s.mu.Unlock()
		_ = stream.CloseSend()
		return false, nil
	}
	s.streamV2 = stream
	s.resultClock = googleSTTResultClock{}
	s.sessionConnectedAt = time.Now()
	s.audioPushed = false
	s.mu.Unlock()
	return true, nil
}

func (s *googleSTTStream) restartFromV1ToV2WithError(old speechpb.Speech_StreamingRecognizeClient) (bool, error) {
	_ = old.CloseSend()
	stream, err := s.owner.newStreamingRecognizeStreamV2(s.ctx, s.language, s.includeAlternativeLanguages)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	if s.closed || s.inputClosed || s.stream != old {
		s.mu.Unlock()
		_ = stream.CloseSend()
		return false, nil
	}
	s.stream = nil
	s.streamV2 = stream
	s.resultClock = googleSTTResultClock{}
	s.sessionConnectedAt = time.Now()
	s.audioPushed = false
	s.mu.Unlock()
	return true, nil
}

func (s *googleSTTStream) reconnectForUpdatedConfig() error {
	wantV2 := s.owner != nil && s.owner.usesCurrentModelV2()
	haveV2 := s.usesV2()
	if wantV2 && haveV2 {
		_, err := s.restartStreamV2WithError(s.currentStreamV2())
		return err
	}
	if wantV2 {
		_, err := s.restartFromV1ToV2WithError(s.currentStream())
		return err
	}
	if haveV2 {
		_, err := s.restartFromV2ToV1WithError(s.currentStreamV2())
		return err
	}
	_, err := s.restartStreamWithError(s.currentStream())
	return err
}

func (s *STT) usesCurrentModelV2() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return googleSTTUsesV2(s.model)
}

func (s *googleSTTStream) failWithError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.inputClosed = true
	stream := s.stream
	streamV2 := s.streamV2
	s.mu.Unlock()

	s.errCh <- googleSTTStreamError(err)
	if streamV2 != nil {
		_ = streamV2.CloseSend()
	} else {
		_ = stream.CloseSend()
	}
	s.unregister()
}

func (s *googleSTTStream) terminate() {
	s.signalDone()
	s.mu.Lock()
	if s.inputClosed {
		s.mu.Unlock()
		s.unregister()
		return
	}
	s.inputClosed = true
	s.mu.Unlock()
	s.closeSend()
	s.unregister()
}

func (s *googleSTTStream) closeSend() {
	s.mu.Lock()
	stream := s.stream
	streamV2 := s.streamV2
	s.mu.Unlock()
	if streamV2 != nil {
		_ = streamV2.CloseSend()
		return
	}
	if stream != nil {
		_ = stream.CloseSend()
	}
}

func googleSTTStreamError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded {
		return inference.NewAPITimeoutError(err.Error())
	}
	if st, ok := status.FromError(err); ok {
		return inference.NewAPIStatusErrorWithRetryable(st.Message(), int(st.Code()), "", st.Message(), googleSTTStatusRetryable(st.Code()))
	}
	return err
}

func googleSTTStartupError(err error) error {
	return googleSTTWrapGenericConnectionError(googleSTTStreamError(err))
}

func googleSTTRecognizeError(err error) error {
	return googleSTTWrapGenericConnectionError(googleSTTStreamError(err))
}

func googleSTTWrapGenericConnectionError(mapped error) error {
	if mapped == nil {
		return nil
	}
	if errors.Is(mapped, context.Canceled) {
		return mapped
	}
	var timeoutErr *inference.APITimeoutError
	if errors.As(mapped, &timeoutErr) {
		return mapped
	}
	var statusErr *inference.APIStatusError
	if errors.As(mapped, &statusErr) {
		return mapped
	}
	var connectionErr *inference.APIConnectionError
	if errors.As(mapped, &connectionErr) {
		return mapped
	}
	return inference.NewAPIConnectionError(mapped.Error())
}

func googleSTTStatusRetryable(code codes.Code) bool {
	switch code {
	case codes.InvalidArgument, codes.NotFound, codes.PermissionDenied, codes.Unauthenticated, codes.FailedPrecondition:
		return false
	default:
		return true
	}
}

func googleSTTSendFailureDefersToReadLoop(err error) bool {
	return errors.Is(err, io.EOF) || googleSTTStatusTransient(err)
}

func googleSTTStatusTransient(err error) bool {
	switch status.Code(err) {
	case codes.Internal, codes.Unavailable, codes.Aborted, codes.ResourceExhausted, codes.DeadlineExceeded, codes.OutOfRange:
		return true
	default:
		return false
	}
}

func googleStreamingAudioDuration(resp *speechpb.StreamingRecognizeResponse, lastUsageEventTime float64) float64 {
	if resp == nil {
		return 0
	}
	var total float64
	if resp.GetTotalBilledTime() != nil {
		total = resp.GetTotalBilledTime().AsDuration().Seconds()
	} else if resp.GetSpeechEventTime() != nil {
		total = resp.GetSpeechEventTime().AsDuration().Seconds()
	}
	return total - lastUsageEventTime
}

func googleStreamingAudioDurationV2(resp *speechv2pb.StreamingRecognizeResponse, lastUsageEventTime float64) float64 {
	if resp == nil {
		return 0
	}
	var total float64
	if resp.GetMetadata().GetTotalBilledDuration() != nil {
		total = resp.GetMetadata().GetTotalBilledDuration().AsDuration().Seconds()
	} else if resp.GetSpeechEventOffset() != nil {
		total = resp.GetSpeechEventOffset().AsDuration().Seconds()
	}
	return total - lastUsageEventTime
}

func googleStreamingRequestIDV2(resp *speechv2pb.StreamingRecognizeResponse) string {
	if resp == nil || resp.GetMetadata() == nil {
		return ""
	}
	return resp.GetMetadata().GetRequestId()
}

func googleSpeechDataFromStreamingResultsOffset(results []*speechpb.StreamingRecognitionResult, minConfidence float64, startTimeOffset float64) (stt.SpeechData, stt.SpeechEventType, bool) {
	if len(results) == 0 {
		return stt.SpeechData{}, "", false
	}
	if data, handled, ok := googleFinalSpeechDataFromStreamingResults(results, startTimeOffset); handled {
		if !ok {
			return stt.SpeechData{}, "", false
		}
		eventType := stt.SpeechEventInterimTranscript
		if results[0].GetIsFinal() {
			eventType = stt.SpeechEventFinalTranscript
		}
		return data, eventType, true
	}
	var text string
	var confidence float64
	var count int
	resultCount := len(results)
	var words []*speechpb.WordInfo
	for _, result := range results {
		if len(result.GetAlternatives()) == 0 {
			continue
		}
		alt := result.GetAlternatives()[0]
		text += alt.GetTranscript()
		confidence += float64(alt.GetConfidence())
		words = append(words, alt.GetWords()...)
		count++
	}
	if count == 0 || text == "" {
		return stt.SpeechData{}, "", false
	}
	confidence = confidence / float64(resultCount)
	if confidence < minConfidence {
		return stt.SpeechData{}, "", false
	}
	data := stt.SpeechData{
		Language:   googleStreamingResultLanguage(results[0]),
		Text:       text,
		Confidence: confidence,
		Words:      googleTimedStringsOffset(words, startTimeOffset),
	}
	googleApplySpeechDataTiming(&data, words, startTimeOffset)
	return data, stt.SpeechEventInterimTranscript, true
}

func googleSpeechDataFromStreamingResultsV2(results []*speechv2pb.StreamingRecognitionResult, minConfidence float64, startTimeOffset float64) (stt.SpeechData, stt.SpeechEventType, time.Duration, bool) {
	if len(results) == 0 {
		return stt.SpeechData{}, "", 0, false
	}
	if data, result, ok := googleFinalSpeechDataFromStreamingResultsV2(results, startTimeOffset); result != nil {
		if !ok {
			return stt.SpeechData{}, "", 0, false
		}
		eventType := stt.SpeechEventInterimTranscript
		if results[0].GetIsFinal() {
			eventType = stt.SpeechEventFinalTranscript
		}
		var resultEnd time.Duration
		if eventType == stt.SpeechEventFinalTranscript && result.GetResultEndOffset().IsValid() {
			resultEnd = result.GetResultEndOffset().AsDuration()
		}
		return data, eventType, resultEnd, true
	}
	var text string
	var confidence float64
	var count int
	resultCount := len(results)
	var words []*speechv2pb.WordInfo
	for _, result := range results {
		if len(result.GetAlternatives()) == 0 {
			continue
		}
		alt := result.GetAlternatives()[0]
		text += alt.GetTranscript()
		confidence += float64(alt.GetConfidence())
		words = append(words, alt.GetWords()...)
		count++
	}
	if count == 0 || text == "" {
		return stt.SpeechData{}, "", 0, false
	}
	confidence = confidence / float64(resultCount)
	if confidence < minConfidence {
		return stt.SpeechData{}, "", 0, false
	}
	data := stt.SpeechData{
		Language:   googleStreamingResultLanguageV2(results[0]),
		Text:       text,
		Confidence: confidence,
		Words:      googleTimedStringsOffsetV2(words, startTimeOffset),
	}
	googleApplySpeechDataTimingV2(&data, words, startTimeOffset)
	return data, stt.SpeechEventInterimTranscript, 0, true
}

func googleFinalSpeechDataFromStreamingResults(results []*speechpb.StreamingRecognitionResult, startTimeOffset float64) (stt.SpeechData, bool, bool) {
	for _, result := range results {
		if !result.GetIsFinal() || len(result.GetAlternatives()) == 0 {
			continue
		}
		alt := result.GetAlternatives()[0]
		words := alt.GetWords()
		if alt.GetTranscript() == "" {
			return stt.SpeechData{}, true, false
		}
		data := stt.SpeechData{
			Language:   googleStreamingResultLanguage(result),
			Text:       alt.GetTranscript(),
			Confidence: float64(alt.GetConfidence()),
			Words:      googleTimedStringsOffset(words, startTimeOffset),
		}
		googleApplySpeechDataTiming(&data, words, startTimeOffset)
		return data, true, true
	}
	return stt.SpeechData{}, false, false
}

func googleFinalSpeechDataFromStreamingResultsV2(results []*speechv2pb.StreamingRecognitionResult, startTimeOffset float64) (stt.SpeechData, *speechv2pb.StreamingRecognitionResult, bool) {
	for _, result := range results {
		if !result.GetIsFinal() || len(result.GetAlternatives()) == 0 {
			continue
		}
		alt := result.GetAlternatives()[0]
		words := alt.GetWords()
		if alt.GetTranscript() == "" {
			return stt.SpeechData{}, result, false
		}

		confidence := float64(alt.GetConfidence())
		if confidence == 0 {
			confidence = stt.DefaultTranscriptConfidence(alt.GetTranscript())
		}
		data := stt.SpeechData{
			Language:   googleStreamingResultLanguageV2(result),
			Text:       alt.GetTranscript(),
			Confidence: confidence,
			Words:      googleTimedStringsOffsetV2(words, startTimeOffset),
		}
		googleApplySpeechDataTimingV2(&data, words, startTimeOffset)
		return data, result, true
	}
	return stt.SpeechData{}, nil, false
}

func googleStreamingResultLanguage(result *speechpb.StreamingRecognitionResult) string {
	if result == nil {
		return ""
	}
	return result.GetLanguageCode()
}

func googleStreamingResultLanguageV2(result *speechv2pb.StreamingRecognitionResult) string {
	if result == nil {
		return ""
	}
	return result.GetLanguageCode()
}

func googleApplySpeechDataTiming(data *stt.SpeechData, words []*speechpb.WordInfo, startTimeOffset float64) {
	if data == nil {
		return
	}
	if len(words) == 0 {
		// A stream offset is not a speech endpoint when word timing is unknown.
		data.StartTime = 0
		data.EndTime = 0
		return
	}
	data.StartTime = words[0].GetStartTime().AsDuration().Seconds() + startTimeOffset
	data.EndTime = words[len(words)-1].GetEndTime().AsDuration().Seconds() + startTimeOffset
}

func googleApplySpeechDataTimingV2(data *stt.SpeechData, words []*speechv2pb.WordInfo, startTimeOffset float64) {
	if data == nil {
		return
	}
	if len(words) == 0 {
		// Chirp 3 omits word timestamps; keep timing unknown like the reference.
		data.StartTime = 0
		data.EndTime = 0
		return
	}
	data.StartTime = words[0].GetStartOffset().AsDuration().Seconds() + startTimeOffset
	data.EndTime = words[len(words)-1].GetEndOffset().AsDuration().Seconds() + startTimeOffset
}

func googleTimedStringsOffsetV2(words []*speechv2pb.WordInfo, startTimeOffset float64) []stt.TimedString {
	if len(words) == 0 {
		return nil
	}

	timed := make([]stt.TimedString, 0, len(words))
	for _, word := range words {
		timed = append(timed, stt.TimedString{
			Text:            word.GetWord(),
			StartTime:       word.GetStartOffset().AsDuration().Seconds() + startTimeOffset,
			EndTime:         word.GetEndOffset().AsDuration().Seconds() + startTimeOffset,
			StartTimeOffset: startTimeOffset,
			Confidence:      float64(word.GetConfidence()),
			SpeakerID:       word.GetSpeakerLabel(),
		})
	}
	return timed
}

func (s *googleSTTStream) StartTimeOffset() float64 {
	s.timingMu.Lock()
	defer s.timingMu.Unlock()
	return s.startTimeOffset
}

func (s *googleSTTStream) SetStartTimeOffset(offset float64) {
	if offset < 0 {
		panic("start_time_offset must be non-negative")
	}
	s.timingMu.Lock()
	defer s.timingMu.Unlock()
	s.startTimeOffset = offset
}

func (s *googleSTTStream) StartTime() float64 {
	s.timingMu.Lock()
	defer s.timingMu.Unlock()
	return s.startTime
}

func (s *googleSTTStream) SetStartTime(startTime float64) {
	if startTime < 0 {
		panic("start_time must be non-negative")
	}
	s.timingMu.Lock()
	defer s.timingMu.Unlock()
	s.startTime = startTime
}

func (s *googleSTTStream) currentStartTimeOffset() float64 {
	s.timingMu.Lock()
	defer s.timingMu.Unlock()
	return s.startTimeOffset
}

func (s *googleSTTStream) currentMinConfidence() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.minConfidence
}

func (s *googleSTTStream) updateConfig(minConfidence float64, language string, languageChanged bool, includeAlternativeLanguages bool, includeAlternativeLanguagesSet bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.minConfidence = minConfidence
	if languageChanged {
		s.language = language
	}
	if includeAlternativeLanguagesSet {
		s.includeAlternativeLanguages = includeAlternativeLanguages
	}
}

func (s *googleSTTStream) PushFrame(frame *model.AudioFrame) error {
	s.mu.Lock()
	if s.closed || s.inputClosed {
		s.mu.Unlock()
		if s.callerClosedInput {
			return errors.New("stream input ended")
		}
		return io.ErrClosedPipe
	}
	if frame != nil && frame.SampleRate != 0 {
		if s.pushedSampleRate != 0 && s.pushedSampleRate != frame.SampleRate {
			s.mu.Unlock()
			return errors.New("the sample rate of the input frames must be consistent")
		}
		s.pushedSampleRate = frame.SampleRate
		normalized, err := s.inputAudio.normalize(frame, uint32(s.owner.sampleRate))
		if err != nil {
			s.mu.Unlock()
			return err
		}
		frame = normalized
	}
	mono, err := googleSTTMonoAudioFrame(frame)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	frame = mono
	s.mu.Unlock()
	return s.sendAudioFrame(frame)
}

func (s *googleSTTStream) sendAudioFrame(frame *model.AudioFrame) error {
	if frame == nil || len(frame.Data) == 0 {
		return nil
	}
	s.mu.Lock()
	if s.closed || s.inputClosed {
		s.mu.Unlock()
		if s.callerClosedInput {
			return errors.New("stream input ended")
		}
		return io.ErrClosedPipe
	}
	streamV2 := s.streamV2
	stream := s.stream
	receivedAt := time.Now()
	s.replayBuffer.Append(frame, receivedAt)
	if s.restarting {
		s.mu.Unlock()
		return nil
	}
	// Record the frame before Send so an immediate final can resolve its offset.
	if streamV2 != nil {
		s.resultClock.append(frame, receivedAt)
	}
	s.mu.Unlock()

	if streamV2 != nil {
		if err := streamV2.Send(&speechv2pb.StreamingRecognizeRequest{
			StreamingRequest: &speechv2pb.StreamingRecognizeRequest_Audio{
				Audio: bytes.Clone(frame.Data),
			},
		}); err != nil {
			if googleSTTSendFailureDefersToReadLoop(err) {
				return googleSTTStreamError(err)
			}
			mapped := googleSTTStreamError(err)
			s.mu.Lock()
			if !s.closed {
				s.closed = true
				s.recordInternalErrorLocked(mapped)
				_ = streamV2.CloseSend()
				s.unregister()
			}
			s.mu.Unlock()
			s.signalDone()
			return mapped
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || s.inputClosed {
			if s.callerClosedInput {
				return errors.New("stream input ended")
			}
			return io.ErrClosedPipe
		}
		s.audioPushed = true
		return nil
	}
	if err := stream.Send(&speechpb.StreamingRecognizeRequest{
		StreamingRequest: &speechpb.StreamingRecognizeRequest_AudioContent{
			AudioContent: bytes.Clone(frame.Data),
		},
	}); err != nil {
		if googleSTTSendFailureDefersToReadLoop(err) {
			return googleSTTStreamError(err)
		}
		mapped := googleSTTStreamError(err)
		s.mu.Lock()
		if !s.closed {
			s.closed = true
			s.recordInternalErrorLocked(mapped)
			_ = stream.CloseSend()
			s.unregister()
		}
		s.mu.Unlock()
		s.signalDone()
		return mapped
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.inputClosed {
		if s.callerClosedInput {
			return errors.New("stream input ended")
		}
		return io.ErrClosedPipe
	}
	s.audioPushed = true
	return nil
}

func (s *googleSTTStream) Flush() error {
	s.mu.Lock()
	if s.closed || s.inputClosed {
		s.mu.Unlock()
		if s.callerClosedInput {
			return errors.New("stream input ended")
		}
		return io.ErrClosedPipe
	}
	tail := s.inputAudio.flush()
	s.mu.Unlock()
	if tail != nil {
		mono, err := googleSTTMonoAudioFrame(tail)
		if err != nil {
			return err
		}
		if err := s.sendAudioFrame(mono); err != nil {
			return err
		}
	}
	// Google has no finalize request. Flush buffered audio without advancing
	// the audio clock; EndInput closes the send side.
	return nil
}

func (s *googleSTTStream) EndInput() error {
	if err := s.Flush(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.inputClosed {
		s.mu.Unlock()
		if s.callerClosedInput {
			return errors.New("stream input ended")
		}
		return io.ErrClosedPipe
	}
	s.inputClosed = true
	s.callerClosedInput = true
	streamV2 := s.streamV2
	stream := s.stream
	s.mu.Unlock()
	if streamV2 != nil {
		if err := streamV2.CloseSend(); err != nil && s.isClosed() {
			return io.ErrClosedPipe
		}
	} else if stream != nil {
		if err := stream.CloseSend(); err != nil && s.isClosed() {
			return io.ErrClosedPipe
		}
	}
	return nil
}

func (s *googleSTTStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.inputClosed = true
	s.callerClosedInput = true
	streamV2 := s.streamV2
	stream := s.stream
	s.unregister()
	s.mu.Unlock()
	s.signalDone()
	if streamV2 != nil {
		_ = streamV2.CloseSend()
	} else if stream != nil {
		_ = stream.CloseSend()
	}
	return nil
}

func (s *googleSTTStream) recordInternalError(err error) {
	s.mu.Lock()
	s.recordInternalErrorLocked(err)
	s.mu.Unlock()
}

func (s *googleSTTStream) recordInternalErrorLocked(err error) {
	if err == nil || errors.Is(err, io.EOF) {
		return
	}
	if !s.callerClosedInput && s.internalErr == nil {
		s.internalErr = err
	}
}

func (s *googleSTTStream) takeInternalError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.internalErr
	s.internalErr = nil
	return err
}

func (s *googleSTTStream) callerClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.callerClosedInput
}

func (s *googleSTTStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *googleSTTStream) Next() (*stt.SpeechEvent, error) {
	if s.isClosed() {
		if !s.callerClosed() {
			if event, ok := s.nextQueuedEvent(); ok {
				return event, nil
			}
		}
		if err := s.takeInternalError(); err != nil {
			return nil, err
		}
		return nil, io.EOF
	}
	if s.pendingErr != nil {
		if event, ok := s.nextQueuedEvent(); ok {
			return event, nil
		}
		err := s.pendingErr
		s.pendingErr = nil
		return nil, err
	}
	if event, ok := s.nextQueuedEvent(); ok {
		return event, nil
	}
	select {
	case event, ok := <-s.events:
		if !ok {
			select {
			case err := <-s.errCh:
				return nil, err
			default:
			}
			if err := s.takeInternalError(); err != nil {
				return nil, err
			}
			return nil, io.EOF
		}
		return event, nil
	case err := <-s.errCh:
		if event, ok := s.nextQueuedEvent(); ok {
			s.pendingErr = err
			return event, nil
		}
		return nil, err
	}
}

func (s *googleSTTStream) nextQueuedEvent() (*stt.SpeechEvent, bool) {
	select {
	case event, ok := <-s.events:
		if ok {
			return event, true
		}
	default:
	}
	return nil, false
}

func (s *googleSTTStream) unregister() {
	if s.owner != nil {
		s.owner.unregisterStream(s)
	}
}

// Deprecated: use STT.
type GoogleSTT = STT

// Deprecated: use STTOption.
type GoogleSTTOption = STTOption

// Deprecated: use NewSTT.
func NewGoogleSTT(credentialsFile string, providerOpts ...STTOption) (*STT, error) {
	return NewSTT(credentialsFile, providerOpts...)
}
