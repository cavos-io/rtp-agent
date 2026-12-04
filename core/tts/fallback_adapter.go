package tts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/inference"
	"github.com/cavos-io/rtp-agent/library/logger"
	cavosmath "github.com/cavos-io/rtp-agent/library/math"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

type FallbackAdapter struct {
	MetricsEmitter
	ErrorEmitter

	ttss                 []TTS
	capabilities         TTSCapabilities
	sampleRate           int
	numChannels          int
	maxRetryPerTTS       int
	attemptTimeout       time.Duration
	retryInterval        time.Duration
	availabilityHandlers []availabilityHandlerSubscription
	nextAvailabilityID   uint64

	mu     sync.Mutex
	status []fallbackTTSStatus
	closed bool

	nextRecoveryID uint64
	recoveryWG     sync.WaitGroup

	metricsUnsubscribes []func()
}

type fallbackTTSStatus struct {
	available      bool
	recovering     bool
	recoveryID     uint64
	recoveryCancel context.CancelFunc
}

type AvailabilityChangedEvent struct {
	TTS       TTS
	Available bool
}

type AvailabilityChangedHandler func(AvailabilityChangedEvent)

type availabilityHandlerSubscription struct {
	id      uint64
	handler AvailabilityChangedHandler
}

type FallbackAdapterOptions struct {
	MaxRetryPerTTS int
	DisableRetries bool
	SampleRate     int
	AttemptTimeout time.Duration
	RetryInterval  time.Duration
}

const (
	defaultFallbackAttemptTimeout = 10 * time.Second
	defaultFallbackRetryInterval  = 2 * time.Second
	firstFallbackRetryInterval    = 100 * time.Millisecond
)

func NewFallbackAdapter(ttss []TTS) *FallbackAdapter {
	return NewFallbackAdapterWithOptions(ttss, FallbackAdapterOptions{})
}

func NewFallbackAdapterWithOptions(ttss []TTS, options FallbackAdapterOptions) *FallbackAdapter {
	if len(ttss) == 0 {
		panic("at least one TTS instance must be provided.")
	}

	numChannels := ttss[0].NumChannels()
	capabilities := TTSCapabilities{AlignedTranscript: true}
	sampleRate := options.SampleRate
	maxRetryPerTTS := options.MaxRetryPerTTS
	attemptTimeout := options.AttemptTimeout
	if attemptTimeout <= 0 {
		attemptTimeout = defaultFallbackAttemptTimeout
	}
	retryInterval := options.RetryInterval
	if retryInterval <= 0 {
		retryInterval = defaultFallbackRetryInterval
	}
	if options.DisableRetries {
		maxRetryPerTTS = 0
	} else if maxRetryPerTTS == 0 {
		maxRetryPerTTS = 2
	}
	for _, tts := range ttss {
		if tts.NumChannels() != numChannels {
			panic("all TTS must have the same number of channels")
		}
		ttsCapabilities := tts.Capabilities()
		capabilities.Streaming = capabilities.Streaming || ttsCapabilities.Streaming
		capabilities.AlignedTranscript = capabilities.AlignedTranscript && ttsCapabilities.AlignedTranscript
		if options.SampleRate == 0 && tts.SampleRate() > sampleRate {
			sampleRate = tts.SampleRate()
		}
	}

	status := make([]fallbackTTSStatus, len(ttss))
	for i := range status {
		status[i].available = true
	}

	return &FallbackAdapter{
		ttss:           ttss,
		capabilities:   capabilities,
		sampleRate:     sampleRate,
		numChannels:    numChannels,
		maxRetryPerTTS: maxRetryPerTTS,
		attemptTimeout: attemptTimeout,
		retryInterval:  retryInterval,
		status:         status,
	}
}

func (f *FallbackAdapter) Label() string {
	return "tts.FallbackAdapter"
}

func (f *FallbackAdapter) nextInstance() TTS {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, provider := range f.ttss {
		if f.status[i].available {
			return provider
		}
	}
	return f.ttss[0]
}

func (f *FallbackAdapter) Model() string {
	return Model(f.nextInstance())
}

func (f *FallbackAdapter) Provider() string {
	return Provider(f.nextInstance())
}

func (f *FallbackAdapter) Prewarm() {
	Prewarm(f.ttss[0])
}

func (f *FallbackAdapter) Close() error {
	f.mu.Lock()
	f.closed = true
	cancels := make([]context.CancelFunc, 0, len(f.status))
	for i := range f.status {
		if f.status[i].recoveryCancel != nil {
			cancels = append(cancels, f.status[i].recoveryCancel)
			f.status[i].recoveryCancel = nil
		}
		f.status[i].recovering = false
		f.status[i].recoveryID = 0
	}
	metricsUnsubscribes := append([]func(){}, f.metricsUnsubscribes...)
	f.metricsUnsubscribes = nil
	f.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	for _, unsubscribe := range metricsUnsubscribes {
		unsubscribe()
	}
	f.recoveryWG.Wait()
	return nil
}

func (f *FallbackAdapter) OnAvailabilityChanged(handler AvailabilityChangedHandler) func() {
	if handler == nil {
		return func() {}
	}
	f.mu.Lock()
	f.nextAvailabilityID++
	id := f.nextAvailabilityID
	f.availabilityHandlers = append(f.availabilityHandlers, availabilityHandlerSubscription{
		id:      id,
		handler: handler,
	})
	f.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			f.removeAvailabilityChangedHandler(id)
		})
	}
}

func (f *FallbackAdapter) removeAvailabilityChangedHandler(id uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, subscription := range f.availabilityHandlers {
		if subscription.id == id {
			f.availabilityHandlers = append(f.availabilityHandlers[:i], f.availabilityHandlers[i+1:]...)
			return
		}
	}
}

func (f *FallbackAdapter) OnMetricsCollected(handler TTSMetricsHandler) func() {
	if handler == nil {
		return func() {}
	}
	localUnsubscribe := f.MetricsEmitter.OnMetricsCollected(handler)
	providerUnsubscribes := make([]func(), 0, len(f.ttss))
	for _, tts := range f.ttss {
		collector, ok := tts.(metricsCollectorTTS)
		if !ok {
			continue
		}
		providerUnsubscribes = append(providerUnsubscribes, collector.OnMetricsCollected(handler))
	}
	f.mu.Lock()
	f.metricsUnsubscribes = append(f.metricsUnsubscribes, providerUnsubscribes...)
	f.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			localUnsubscribe()
			for _, unsubscribe := range providerUnsubscribes {
				unsubscribe()
			}
		})
	}
}

func (f *FallbackAdapter) OnError(handler TTSErrorHandler) func() {
	if handler == nil {
		return func() {}
	}
	return f.ErrorEmitter.OnError(handler)
}

func (f *FallbackAdapter) Capabilities() TTSCapabilities {
	return f.capabilities
}

func (f *FallbackAdapter) SampleRate() int {
	return f.sampleRate
}

func (f *FallbackAdapter) NumChannels() int {
	return f.numChannels
}

func (f *FallbackAdapter) allUnavailableLocked() bool {
	for _, status := range f.status {
		if status.available {
			return false
		}
	}
	return true
}

func (f *FallbackAdapter) shouldTry(index int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status[index].available || f.allUnavailableLocked()
}

func (f *FallbackAdapter) attemptContext(parent context.Context) (context.Context, context.CancelFunc) {
	if f.attemptTimeout <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, f.attemptTimeout)
}

func (f *FallbackAdapter) waitRetryInterval(ctx context.Context, retryCount int) error {
	interval := f.retryInterval
	if retryCount == 1 {
		interval = firstFallbackRetryInterval
	}
	if interval <= 0 {
		return nil
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *FallbackAdapter) markUnavailable(index int) {
	f.mu.Lock()
	if index < 0 || index >= len(f.status) {
		f.mu.Unlock()
		return
	}
	if !f.status[index].available {
		f.mu.Unlock()
		return
	}
	f.status[index].available = false
	event := AvailabilityChangedEvent{TTS: f.ttss[index], Available: false}
	subscriptions := append([]availabilityHandlerSubscription(nil), f.availabilityHandlers...)
	f.mu.Unlock()

	for _, subscription := range subscriptions {
		callAvailabilityChangedHandler(subscription.handler, event)
	}
}

func (f *FallbackAdapter) markAvailable(index int) {
	f.mu.Lock()
	if index < 0 || index >= len(f.status) {
		f.mu.Unlock()
		return
	}
	alreadyAvailable := f.status[index].available
	f.status[index].available = true
	f.status[index].recovering = false
	if alreadyAvailable {
		f.mu.Unlock()
		return
	}
	event := AvailabilityChangedEvent{TTS: f.ttss[index], Available: true}
	subscriptions := append([]availabilityHandlerSubscription(nil), f.availabilityHandlers...)
	f.mu.Unlock()

	for _, subscription := range subscriptions {
		callAvailabilityChangedHandler(subscription.handler, event)
	}
}

func (f *FallbackAdapter) tryRecoverChunked(index int, text string) {
	f.mu.Lock()
	if f.closed || f.status[index].recovering {
		f.mu.Unlock()
		return
	}
	ctx, cancel := f.attemptContext(context.Background())
	f.nextRecoveryID++
	recoveryID := f.nextRecoveryID
	f.status[index].recovering = true
	f.status[index].recoveryID = recoveryID
	f.status[index].recoveryCancel = cancel
	tts := f.ttss[index]
	f.recoveryWG.Add(1)
	f.mu.Unlock()

	go func() {
		defer f.recoveryWG.Done()
		defer f.finishRecovery(index, recoveryID)

		stream, err := tts.Synthesize(ctx, text)
		if err != nil || isNilChunkedStream(stream) {
			f.mu.Lock()
			f.status[index].recovering = false
			f.mu.Unlock()
			return
		}
		defer stream.Close()

		audioSent := false
		for {
			audio, err := stream.Next()
			if err == nil {
				if _, err := f.normalizeAudio(audio); err != nil {
					f.mu.Lock()
					f.status[index].recovering = false
					f.mu.Unlock()
					return
				}
				audioSent = true
				continue
			}
			if errors.Is(err, io.EOF) {
				if audioSent || strings.TrimSpace(text) == "" {
					f.markAvailable(index)
				} else {
					f.mu.Lock()
					f.status[index].recovering = false
					f.mu.Unlock()
				}
				return
			}
			if isClientClosedStatus(err) {
				f.markAvailable(index)
				return
			}
			f.mu.Lock()
			f.status[index].recovering = false
			f.mu.Unlock()
			return
		}
	}()
}

func (f *FallbackAdapter) tryRecoverStream(index int, inputs []fallbackSynthesizeInput) {
	replay := make([]string, 0, len(inputs))
	for _, input := range inputs {
		if input.flush || input.text == "" {
			continue
		}
		replay = append(replay, input.text)
	}
	if len(replay) == 0 {
		return
	}

	f.mu.Lock()
	if f.closed || f.status[index].recovering {
		f.mu.Unlock()
		return
	}
	ctx, cancel := f.attemptContext(context.Background())
	f.nextRecoveryID++
	recoveryID := f.nextRecoveryID
	f.status[index].recovering = true
	f.status[index].recoveryID = recoveryID
	f.status[index].recoveryCancel = cancel
	tts := f.ttss[index]
	f.recoveryWG.Add(1)
	f.mu.Unlock()

	go func() {
		defer f.recoveryWG.Done()
		defer f.finishRecovery(index, recoveryID)

		stream, err := streamForTTS(ctx, tts)
		if err != nil || isNilSynthesizeStream(stream) {
			f.mu.Lock()
			f.status[index].recovering = false
			f.mu.Unlock()
			return
		}
		defer stream.Close()

		for _, text := range replay {
			if err := stream.PushText(text); err != nil {
				f.mu.Lock()
				f.status[index].recovering = false
				f.mu.Unlock()
				return
			}
		}
		if err := endSynthesizeStreamInput(stream); err != nil {
			f.mu.Lock()
			f.status[index].recovering = false
			f.mu.Unlock()
			return
		}

		audioSent := false
		for {
			audio, err := stream.Next()
			if err == nil {
				if _, err := f.normalizeAudio(audio); err != nil {
					f.mu.Lock()
					f.status[index].recovering = false
					f.mu.Unlock()
					return
				}
				audioSent = true
				continue
			}
			if errors.Is(err, io.EOF) {
				if audioSent || strings.TrimSpace(strings.Join(replay, "")) == "" {
					f.markAvailable(index)
				} else {
					f.mu.Lock()
					f.status[index].recovering = false
					f.mu.Unlock()
				}
				return
			}
			if isClientClosedStatus(err) {
				f.markAvailable(index)
				return
			}
			f.mu.Lock()
			f.status[index].recovering = false
			f.mu.Unlock()
			return
		}
	}()
}

func (f *FallbackAdapter) finishRecovery(index int, recoveryID uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if index < 0 || index >= len(f.status) {
		return
	}
	if f.status[index].recoveryID != recoveryID {
		return
	}
	f.status[index].recovering = false
	f.status[index].recoveryID = 0
	f.status[index].recoveryCancel = nil
}

func streamForTTS(ctx context.Context, tts TTS) (SynthesizeStream, error) {
	if tts.Capabilities().Streaming {
		return tts.Stream(ctx)
	}
	return NewStreamAdapter(tts).Stream(ctx)
}

func (f *FallbackAdapter) normalizeAudio(audio *SynthesizedAudio) (*SynthesizedAudio, error) {
	if audio == nil || audio.Frame == nil || audio.Frame.SampleRate == 0 || audio.Frame.SampleRate == uint32(f.sampleRate) {
		return audio, nil
	}
	frame, err := resampleAudioFrame(audio.Frame, uint32(f.sampleRate))
	if err != nil {
		return nil, err
	}
	normalized := *audio
	normalized.Frame = frame
	return &normalized, nil
}

func resampleAudioFrame(frame *model.AudioFrame, outputRate uint32) (*model.AudioFrame, error) {
	if frame == nil || outputRate == 0 || frame.SampleRate == outputRate {
		return frame, nil
	}
	if frame.SampleRate == 0 {
		return nil, fmt.Errorf("cannot resample audio with zero sample rate")
	}
	if frame.NumChannels == 0 {
		return nil, fmt.Errorf("cannot resample audio with zero channels")
	}
	if len(frame.Data)%2 != 0 {
		return nil, fmt.Errorf("cannot resample non-16-bit PCM audio")
	}
	expectedBytes := int(frame.SamplesPerChannel * frame.NumChannels * 2)
	if len(frame.Data) < expectedBytes {
		return nil, fmt.Errorf("audio frame data is shorter than declared sample count")
	}
	if frame.SamplesPerChannel == 0 {
		return &model.AudioFrame{
			Data:              nil,
			SampleRate:        outputRate,
			NumChannels:       frame.NumChannels,
			SamplesPerChannel: 0,
		}, nil
	}

	inRate := frame.SampleRate
	channels := frame.NumChannels
	outSamples := uint32((uint64(frame.SamplesPerChannel)*uint64(outputRate) + uint64(inRate) - 1) / uint64(inRate))
	if outSamples == 0 && frame.SamplesPerChannel > 0 {
		outSamples = 1
	}
	out := make([]byte, int(outSamples*channels*2))

	inputSamples := int(frame.SamplesPerChannel)
	outputSamples := int(outSamples)
	channelCount := int(channels)
	for outIdx := 0; outIdx < outputSamples; outIdx++ {
		srcIdx := 0
		if outputSamples > 0 {
			srcIdx = int(uint64(outIdx) * uint64(inRate) / uint64(outputRate))
		}
		if srcIdx >= inputSamples {
			srcIdx = inputSamples - 1
		}
		for ch := 0; ch < channelCount; ch++ {
			inOffset := (srcIdx*channelCount + ch) * 2
			outOffset := (outIdx*channelCount + ch) * 2
			copy(out[outOffset:outOffset+2], frame.Data[inOffset:inOffset+2])
		}
	}

	return &model.AudioFrame{
		Data:              out,
		SampleRate:        outputRate,
		NumChannels:       channels,
		SamplesPerChannel: outSamples,
	}, nil
}

type fallbackChunkedStream struct {
	adapter *FallbackAdapter
	ctx     context.Context
	cancel  context.CancelFunc
	text    string

	mu           sync.Mutex
	activeStream ChunkedStream
	activeIndex  int
	retries      map[int]int
	requestID    string
	startedAt    time.Time

	eventCh chan *SynthesizedAudio
	errCh   chan error
	closeCh chan struct{}
	doneCh  chan struct{}
	closed  bool
	done    bool
	err     error
	metrics fallbackMetricsState
}

type fallbackMetricsState struct {
	startedAt time.Time
	ttfb      float64
	ttfbSet   bool
	audioDur  float64
}

func (f *FallbackAdapter) Synthesize(ctx context.Context, text string) (ChunkedStream, error) {
	ctx, cancel := context.WithCancel(ctx)
	startedAt := time.Now()
	s := &fallbackChunkedStream{
		adapter:   f,
		ctx:       ctx,
		cancel:    cancel,
		text:      text,
		eventCh:   make(chan *SynthesizedAudio, 100),
		errCh:     make(chan error, 1),
		closeCh:   make(chan struct{}),
		doneCh:    make(chan struct{}),
		retries:   make(map[int]int),
		requestID: cavosmath.ShortUUID(""),
		startedAt: startedAt,
		metrics:   fallbackMetricsState{startedAt: startedAt},
	}

	go s.monitorStream()

	return s, nil
}

func (s *fallbackChunkedStream) tryStartStream(index int) error {
	for i := index; i < len(s.adapter.ttss); i++ {
		if !s.adapter.shouldTry(i) {
			continue
		}
		for {
			if s.retries[i] > 0 {
				if err := s.adapter.waitRetryInterval(s.ctx, s.retries[i]); err != nil {
					return err
				}
			}
			tts := s.adapter.ttss[i]
			attemptCtx, cancel := s.adapter.attemptContext(s.ctx)
			attemptCtx, attemptSpan := telemetry.StartProviderAttempt(attemptCtx, "tts_request_run", tts, s.retries[i], attribute.String(telemetry.AttrGenAIRequestModel, Model(tts)), attribute.String(telemetry.AttrGenAIProviderName, Provider(tts)))
			stream, err := tts.Synthesize(attemptCtx, s.text)
			if err == nil && isNilChunkedStream(stream) {
				err = fmt.Errorf("TTS returned nil chunked stream")
			}
			if err == nil {
				s.activeStream = &tracedChunkedAttempt{ChunkedStream: stream, attempt: &ttsAttemptTrace{span: attemptSpan, cancel: cancel}}
				s.activeIndex = i
				return nil
			}
			telemetry.RecordAttemptError(attemptSpan, err)
			attemptSpan.End()
			cancel()
			logger.Logger.Errorw("Failed to start TTS synthesize stream", err, "tts", tts.Label())
			if s.canRetryTTS(i) {
				emitTTSError(s.adapter, err, true)
				s.retries[i]++
				continue
			}
			s.adapter.markUnavailable(i)
			s.adapter.tryRecoverChunked(i, s.text)
			break
		}
	}

	return s.adapter.allFailedError(s.startedAt)
}

func (s *fallbackChunkedStream) monitorStream() {
	defer close(s.doneCh)
	defer s.cancel()

	if err := s.tryStartStream(0); err != nil {
		s.markDone(err)
		emitTTSError(s.adapter, err, false)
		s.errCh <- err
		return
	}

	outputSent := false
	var pending *SynthesizedAudio
	pendingTail := false
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		stream := s.activeStream
		s.mu.Unlock()

		ev, err := stream.Next()
		if err != nil {
			clientClosed := isClientClosedStatus(err)
			if clientClosed {
				err = io.EOF
			}
			if errors.Is(err, io.EOF) || outputSent {
				if outputSent && !errors.Is(err, io.EOF) {
					s.adapter.markUnavailable(s.activeIndex)
				}
				_ = stream.Close()
				if errors.Is(err, io.EOF) && !outputSent && pending == nil && strings.TrimSpace(s.text) != "" {
					err := inference.NewAPIError(fmt.Sprintf("no audio frames were pushed for text: %s", s.text), nil, true)
					s.markDone(err)
					emitTTSError(s.adapter, err, false)
					s.errCh <- err
					return
				}
				if pending != nil {
					pending = cloneSynthesizedAudio(pending)
					pending.IsFinal = true
					s.emitMetrics(pending)
					select {
					case s.eventCh <- pending:
						outputSent = true
					case <-s.closeCh:
						return
					}
				}
				s.markDone(nil)
				s.errCh <- io.EOF
				return
			}

			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				return
			}

			logger.Logger.Warnw("TTS synthesize stream failed, attempting fallback", err, "failed_tts", s.adapter.ttss[s.activeIndex].Label())
			stream.Close()
			pending = nil
			pendingTail = false

			nextIndex := s.activeIndex + 1
			if s.canRetryTTS(s.activeIndex) {
				emitTTSError(s.adapter, err, true)
				s.retries[s.activeIndex]++
				nextIndex = s.activeIndex
			} else {
				s.adapter.markUnavailable(s.activeIndex)
				s.adapter.tryRecoverChunked(s.activeIndex, s.text)
			}

			if fbErr := s.tryStartStream(nextIndex); fbErr != nil {
				s.markDoneLocked(fbErr)
				emitTTSError(s.adapter, fbErr, false)
				s.errCh <- fbErr
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			continue
		}

		ev, err = s.adapter.normalizeAudio(ev)
		if err != nil {
			if outputSent {
				_ = stream.Close()
				if pending != nil {
					pending = cloneSynthesizedAudio(pending)
					pending.IsFinal = true
					s.emitMetrics(pending)
					select {
					case s.eventCh <- pending:
					case <-s.closeCh:
						return
					}
				}
				s.markDone(nil)
				s.errCh <- io.EOF
				return
			}
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				return
			}
			logger.Logger.Warnw("TTS synthesize stream produced invalid audio, attempting fallback", err, "failed_tts", s.adapter.ttss[s.activeIndex].Label())
			stream.Close()
			pending = nil
			pendingTail = false

			nextIndex := s.activeIndex + 1
			if s.canRetryTTS(s.activeIndex) {
				emitTTSError(s.adapter, err, true)
				s.retries[s.activeIndex]++
				nextIndex = s.activeIndex
			} else {
				s.adapter.markUnavailable(s.activeIndex)
				s.adapter.tryRecoverChunked(s.activeIndex, s.text)
			}

			if fbErr := s.tryStartStream(nextIndex); fbErr != nil {
				s.markDoneLocked(fbErr)
				emitTTSError(s.adapter, fbErr, false)
				s.errCh <- fbErr
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			continue
		}
		ev = cloneSynthesizedAudio(ev)
		ev.RequestID = s.requestID
		ev.SegmentID = ""
		s.observeAudio(ev)

		if pending != nil {
			combined, combineErr := combineAudioFrames(pending.Frame, ev.Frame)
			if pendingTail && combineErr == nil {
				ev = cloneSynthesizedAudio(ev)
				ev.Frame = combined
			} else {
				pending = cloneSynthesizedAudio(pending)
				pending.IsFinal = false
				select {
				case s.eventCh <- pending:
					outputSent = true
				case <-s.closeCh:
					return
				}
				pendingTail = false
			}
		}
		head, tail, ok := splitSynthesizedAudioTail(ev)
		if ok {
			head.RequestID = s.requestID
			head.SegmentID = ""
			head.IsFinal = false
			select {
			case s.eventCh <- head:
				outputSent = true
			case <-s.closeCh:
				return
			}
			pending = tail
			pendingTail = true
			continue
		}
		pending = tail
		pendingTail = false
	}
}

func (s *fallbackChunkedStream) canRetryTTS(index int) bool {
	if s.adapter.maxRetryPerTTS <= 0 {
		return false
	}
	if s.retries == nil {
		s.retries = make(map[int]int)
	}
	return s.retries[index] < s.adapter.maxRetryPerTTS
}

func (s *fallbackChunkedStream) observeAudio(audio *SynthesizedAudio) {
	if audio == nil || audio.Frame == nil {
		return
	}
	if s.metrics.startedAt.IsZero() {
		s.metrics.startedAt = time.Now()
	}
	if !s.metrics.ttfbSet {
		s.metrics.ttfb = time.Since(s.metrics.startedAt).Seconds()
		s.metrics.ttfbSet = true
	}
	s.metrics.audioDur += audioFrameDurationSeconds(audio.Frame)
}

func (s *fallbackChunkedStream) emitMetrics(audio *SynthesizedAudio) {
	if audio == nil {
		return
	}
	ttfb := -1.0
	if s.metrics.ttfbSet {
		ttfb = s.metrics.ttfb
	}
	startedAt := s.metrics.startedAt
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	s.adapter.EmitMetricsCollected(&telemetry.TTSMetrics{
		Label:           s.adapter.Label(),
		RequestID:       audio.RequestID,
		Timestamp:       time.Now(),
		TTFB:            ttfb,
		Duration:        time.Since(startedAt).Seconds(),
		AudioDuration:   s.metrics.audioDur,
		CharactersCount: len(s.text),
		Streamed:        false,
		Metadata: &telemetry.Metadata{
			ModelName:     s.adapter.Model(),
			ModelProvider: s.adapter.Provider(),
		},
	})
}

func (s *fallbackChunkedStream) Next() (*SynthesizedAudio, error) {
	select {
	case ev := <-s.eventCh:
		return ev, nil
	default:
	}

	select {
	case ev := <-s.eventCh:
		return ev, nil
	case err := <-s.errCh:
		return nil, err
	case <-s.closeCh:
		return nil, io.EOF
	}
}

func (s *fallbackChunkedStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.closeCh)
	s.cancel()
	s.markDoneLocked(nil)
	active := s.activeStream
	s.mu.Unlock()

	var err error
	if !isNilChunkedStream(active) {
		err = active.Close()
	}
	<-s.doneCh
	return err
}

func (s *fallbackChunkedStream) Done() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

func (s *fallbackChunkedStream) Exception() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *fallbackChunkedStream) markDone(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markDoneLocked(err)
}

func (s *fallbackChunkedStream) markDoneLocked(err error) {
	s.done = true
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
	}
}

type fallbackSynthesizeStream struct {
	adapter *FallbackAdapter
	ctx     context.Context
	cancel  context.CancelFunc

	mu           sync.Mutex
	activeStream SynthesizeStream
	activeIndex  int
	retries      map[int]int
	inputBuffer  []fallbackSynthesizeInput
	requestID    string
	segmentID    string
	startedAt    time.Time

	eventCh   chan *SynthesizedAudio
	errCh     chan error
	closeCh   chan struct{}
	doneCh    chan struct{}
	closed    bool
	inputDone bool
	started   bool
	flushed   bool
	done      bool
	err       error
	metrics   fallbackMetricsState
}

type fallbackSynthesizeInput struct {
	text  string
	flush bool
}

func (f *FallbackAdapter) Stream(ctx context.Context) (SynthesizeStream, error) {
	ctx, cancel := context.WithCancel(ctx)
	startedAt := time.Now()
	s := &fallbackSynthesizeStream{
		adapter:   f,
		ctx:       ctx,
		cancel:    cancel,
		eventCh:   make(chan *SynthesizedAudio, 100),
		errCh:     make(chan error, 1),
		closeCh:   make(chan struct{}),
		doneCh:    make(chan struct{}),
		retries:   make(map[int]int),
		requestID: cavosmath.ShortUUID(""),
		segmentID: cavosmath.ShortUUID(""),
		startedAt: startedAt,
		metrics:   fallbackMetricsState{startedAt: startedAt},
	}

	go s.monitorStream()

	return s, nil
}

func (s *fallbackSynthesizeStream) tryStartStream(index int) error {
	return s.tryStartStreamWithActivation(index, false)
}

func (s *fallbackSynthesizeStream) tryStartStreamLocked(index int) error {
	return s.tryStartStreamWithActivation(index, true)
}

func (s *fallbackSynthesizeStream) tryStartStreamWithActivation(index int, activationLocked bool) error {
	var failedStarts []int
	for i := index; i < len(s.adapter.ttss); i++ {
		if !s.adapter.shouldTry(i) {
			continue
		}
		for {
			tts := s.adapter.ttss[i]
			if s.retries[i] > 0 {
				if err := s.adapter.waitRetryInterval(s.ctx, s.retries[i]); err != nil {
					return err
				}
			}
			stream, err := s.startProviderStream(tts, s.retries[i])
			if err != nil {
				logger.Logger.Errorw("Failed to start TTS stream", err, "tts", tts.Label())
				if s.canRetryTTS(i) {
					emitTTSError(s.adapter, err, true)
					s.retries[i]++
					continue
				}
				s.adapter.markUnavailable(i)
				failedStarts = append(failedStarts, i)
				break
			}

			includeFlush := isNilSynthesizeStream(s.activeStream)
			inputs, inputDone := s.activateProviderStream(stream, i, activationLocked)
			// Once a provider accepts the input, earlier failed starts have text to replay.
			for _, failed := range failedStarts {
				s.adapter.tryRecoverStream(failed, inputs)
			}
			failedStarts = nil
			if err := replaySynthesizeInputs(stream, inputs, inputDone, includeFlush); err != nil {
				stream.Close()
				if s.canRetryTTS(i) {
					emitTTSError(s.adapter, err, true)
					s.retries[i]++
					continue
				}
				s.adapter.markUnavailable(i)
				s.adapter.tryRecoverStream(i, s.inputBuffer)
				break
			}

			return nil
		}
	}

	return s.adapter.allFailedError(s.startedAt)
}

func (f *FallbackAdapter) allFailedError(startedAt time.Time) error {
	return inference.NewAPIConnectionError(fmt.Sprintf("all TTSs failed (%v) after %.9g seconds", f.labels(), time.Since(startedAt).Seconds()))
}

func (f *FallbackAdapter) labels() []string {
	labels := make([]string, len(f.ttss))
	for i, tts := range f.ttss {
		labels[i] = tts.Label()
	}
	return labels
}

func (s *fallbackSynthesizeStream) startProviderStream(tts TTS, retry int) (SynthesizeStream, error) {
	attemptCtx, cancel := s.adapter.attemptContext(s.ctx)
	attemptCtx, attemptSpan := telemetry.StartProviderAttempt(attemptCtx, "tts_request_run", tts, retry, attribute.String(telemetry.AttrGenAIRequestModel, Model(tts)), attribute.String(telemetry.AttrGenAIProviderName, Provider(tts)))
	stream, err := streamForTTS(attemptCtx, tts)
	if err == nil && isNilSynthesizeStream(stream) {
		err = fmt.Errorf("TTS returned nil synthesize stream")
	}
	if err != nil {
		telemetry.RecordAttemptError(attemptSpan, err)
		attemptSpan.End()
		cancel()
		return nil, err
	}
	return &tracedSynthesizeAttempt{SynthesizeStream: stream, attempt: &ttsAttemptTrace{span: attemptSpan, cancel: cancel}}, nil
}

func (s *fallbackSynthesizeStream) activateProviderStream(stream SynthesizeStream, index int, locked bool) ([]fallbackSynthesizeInput, bool) {
	if !locked {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	inputs := append([]fallbackSynthesizeInput(nil), s.inputBuffer...)
	inputDone := s.inputDone
	s.activeStream = stream
	s.activeIndex = index
	return inputs, inputDone
}

func replaySynthesizeInputs(stream SynthesizeStream, inputs []fallbackSynthesizeInput, inputDone bool, includeFlush bool) error {
	for _, input := range inputs {
		if input.flush {
			if !includeFlush {
				continue
			}
			if err := stream.Flush(); err != nil {
				return err
			}
			continue
		}
		if input.text == "" {
			continue
		}
		if err := stream.PushText(input.text); err != nil {
			return err
		}
	}
	if inputDone {
		return endSynthesizeStreamInput(stream)
	}
	return nil
}

func (s *fallbackSynthesizeStream) monitorStream() {
	defer close(s.doneCh)
	defer s.cancel()

	if err := s.tryStartStream(0); err != nil {
		s.markDone(err)
		emitTTSError(s.adapter, err, false)
		s.errCh <- err
		return
	}

	outputSent := false
	var pending *SynthesizedAudio
	pendingTail := false
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		stream := s.activeStream
		s.mu.Unlock()

		ev, err := stream.Next()
		if err != nil {
			clientClosed := isClientClosedStatus(err)
			if clientClosed {
				err = io.EOF
			}
			if errors.Is(err, io.EOF) {
				_ = stream.Close()
				if !outputSent && pending == nil && strings.TrimSpace(s.pushedText()) != "" {
					err := inference.NewAPIError(fmt.Sprintf("no audio frames were pushed for text: %s", s.pushedText()), nil, true)
					s.markDone(err)
					emitTTSError(s.adapter, err, false)
					s.errCh <- err
					return
				}
				s.markDone(nil)
				if pending != nil {
					pending = cloneSynthesizedAudio(pending)
					pending.IsFinal = true
					s.emitMetrics(pending)
					select {
					case s.eventCh <- pending:
						outputSent = true
					case <-s.closeCh:
						return
					}
				}
				s.errCh <- io.EOF
				return
			}
			if outputSent {
				s.adapter.markUnavailable(s.activeIndex)
				_ = stream.Close()
				s.markDone(nil)
				if pending != nil {
					pending = cloneSynthesizedAudio(pending)
					pending.IsFinal = true
					s.emitMetrics(pending)
					select {
					case s.eventCh <- pending:
					case <-s.closeCh:
						return
					}
				}
				s.errCh <- io.EOF
				return
			}

			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				return
			}

			logger.Logger.Warnw("TTS stream failed, attempting fallback", err, "failed_tts", s.adapter.ttss[s.activeIndex].Label())
			stream.Close()
			pending = nil
			pendingTail = false

			nextIndex := s.activeIndex + 1
			if s.canRetryTTS(s.activeIndex) {
				emitTTSError(s.adapter, err, true)
				s.retries[s.activeIndex]++
				nextIndex = s.activeIndex
			} else {
				s.adapter.markUnavailable(s.activeIndex)
				s.adapter.tryRecoverStream(s.activeIndex, s.inputBuffer)
			}

			if fbErr := s.tryStartStreamLocked(nextIndex); fbErr != nil {
				s.markDoneLocked(fbErr)
				emitTTSError(s.adapter, fbErr, false)
				s.errCh <- fbErr
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			continue
		}

		ev, err = s.adapter.normalizeAudio(ev)
		if err != nil {
			if outputSent {
				_ = stream.Close()
				s.markDone(nil)
				if pending != nil {
					pending = cloneSynthesizedAudio(pending)
					pending.IsFinal = true
					s.emitMetrics(pending)
					select {
					case s.eventCh <- pending:
					case <-s.closeCh:
						return
					}
				}
				s.errCh <- io.EOF
				return
			}
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				return
			}
			logger.Logger.Warnw("TTS stream produced invalid audio, attempting fallback", err, "failed_tts", s.adapter.ttss[s.activeIndex].Label())
			stream.Close()
			pending = nil
			pendingTail = false

			nextIndex := s.activeIndex + 1
			if s.canRetryTTS(s.activeIndex) {
				emitTTSError(s.adapter, err, true)
				s.retries[s.activeIndex]++
				nextIndex = s.activeIndex
			} else {
				s.adapter.markUnavailable(s.activeIndex)
				s.adapter.tryRecoverStream(s.activeIndex, s.inputBuffer)
			}

			if fbErr := s.tryStartStreamLocked(nextIndex); fbErr != nil {
				s.markDoneLocked(fbErr)
				emitTTSError(s.adapter, fbErr, false)
				s.errCh <- fbErr
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			continue
		}
		ev = cloneSynthesizedAudio(ev)
		ev.RequestID = s.requestID
		ev.SegmentID = s.segmentID
		s.observeAudio(ev)

		providerFinal := ev.IsFinal
		if pending != nil {
			combined, combineErr := combineAudioFrames(pending.Frame, ev.Frame)
			if pendingTail && combineErr == nil {
				ev = cloneSynthesizedAudio(ev)
				ev.Frame = combined
			} else {
				pending = cloneSynthesizedAudio(pending)
				pending.IsFinal = false
				select {
				case s.eventCh <- pending:
					outputSent = true
				case <-s.closeCh:
					return
				}
				pendingTail = false
			}
		}
		if providerFinal {
			head, tail, ok := splitSynthesizedAudioTail(ev)
			if ok {
				head.RequestID = s.requestID
				head.SegmentID = s.segmentID
				head.IsFinal = false
				select {
				case s.eventCh <- head:
					outputSent = true
				case <-s.closeCh:
					return
				}
				ev = tail
			}
			ev = cloneSynthesizedAudio(ev)
			ev.RequestID = s.requestID
			ev.SegmentID = s.segmentID
			ev.IsFinal = true
			s.emitMetrics(ev)
			s.markDone(nil)
			select {
			case s.eventCh <- ev:
				outputSent = true
			case <-s.closeCh:
				return
			}
			_ = stream.Close()
			s.errCh <- io.EOF
			return
		}
		head, tail, ok := splitSynthesizedAudioTail(ev)
		if ok {
			head.RequestID = s.requestID
			head.SegmentID = s.segmentID
			head.IsFinal = false
			select {
			case s.eventCh <- head:
				outputSent = true
			case <-s.closeCh:
				return
			}
			pending = tail
			pendingTail = true
			continue
		}
		pending = tail
		pendingTail = false
	}
}

func (s *fallbackSynthesizeStream) canRetryTTS(index int) bool {
	if s.adapter.maxRetryPerTTS <= 0 {
		return false
	}
	if s.retries == nil {
		s.retries = make(map[int]int)
	}
	return s.retries[index] < s.adapter.maxRetryPerTTS
}

func (s *fallbackSynthesizeStream) observeAudio(audio *SynthesizedAudio) {
	if audio == nil || audio.Frame == nil {
		return
	}
	if s.metrics.startedAt.IsZero() {
		s.metrics.startedAt = time.Now()
	}
	if !s.metrics.ttfbSet {
		s.metrics.ttfb = time.Since(s.metrics.startedAt).Seconds()
		s.metrics.ttfbSet = true
	}
	s.metrics.audioDur += audioFrameDurationSeconds(audio.Frame)
}

func (s *fallbackSynthesizeStream) emitMetrics(audio *SynthesizedAudio) {
	if audio == nil {
		return
	}
	ttfb := -1.0
	if s.metrics.ttfbSet {
		ttfb = s.metrics.ttfb
	}
	startedAt := s.metrics.startedAt
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	s.adapter.EmitMetricsCollected(&telemetry.TTSMetrics{
		Label:           s.adapter.Label(),
		RequestID:       audio.RequestID,
		SegmentID:       audio.SegmentID,
		Timestamp:       time.Now(),
		TTFB:            ttfb,
		Duration:        time.Since(startedAt).Seconds(),
		AudioDuration:   s.metrics.audioDur,
		CharactersCount: len(s.pushedText()),
		Streamed:        true,
		Metadata: &telemetry.Metadata{
			ModelName:     s.adapter.Model(),
			ModelProvider: s.adapter.Provider(),
		},
	})
}

func (s *fallbackSynthesizeStream) pushedText() string {
	texts := make([]string, 0, len(s.inputBuffer))
	for _, input := range s.inputBuffer {
		if !input.flush {
			texts = append(texts, input.text)
		}
	}
	return strings.Join(texts, "")
}

func (s *fallbackSynthesizeStream) PushText(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if s.inputDone {
		return nil
	}
	if text == "" {
		return nil
	}
	s.started = true
	s.inputBuffer = append(s.inputBuffer, fallbackSynthesizeInput{text: text})
	if isNilSynthesizeStream(s.activeStream) {
		return nil
	}
	return s.activeStream.PushText(text)
}

func (s *fallbackSynthesizeStream) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if s.inputDone {
		return nil
	}
	if s.started {
		s.flushed = true
	}
	s.inputBuffer = append(s.inputBuffer, fallbackSynthesizeInput{flush: true})
	if isNilSynthesizeStream(s.activeStream) {
		return nil
	}
	return s.activeStream.Flush()
}

func (s *fallbackSynthesizeStream) EndInput() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if s.inputDone {
		return nil
	}
	s.inputDone = true
	if s.started {
		s.flushed = true
	}
	if isNilSynthesizeStream(s.activeStream) {
		return nil
	}
	return endSynthesizeStreamInput(s.activeStream)
}

func (s *fallbackSynthesizeStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.closeCh)
	s.cancel()
	s.markDoneLocked(nil)
	active := s.activeStream
	s.mu.Unlock()

	var err error
	if !isNilSynthesizeStream(active) {
		err = active.Close()
	}
	<-s.doneCh
	return err
}

func (s *fallbackSynthesizeStream) Next() (*SynthesizedAudio, error) {
	select {
	case ev := <-s.eventCh:
		return ev, nil
	default:
	}

	select {
	case ev := <-s.eventCh:
		return ev, nil
	case err := <-s.errCh:
		return nil, err
	case <-s.closeCh:
		return nil, io.EOF
	}
}

func (s *fallbackSynthesizeStream) Done() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

func (s *fallbackSynthesizeStream) Exception() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *fallbackSynthesizeStream) markDone(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markDoneLocked(err)
}

func (s *fallbackSynthesizeStream) markDoneLocked(err error) {
	s.done = true
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
	}
}
