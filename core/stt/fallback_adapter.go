package stt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/vad"
	"github.com/cavos-io/rtp-agent/library/logger"
)

type FallbackAdapter struct {
	MetricsEmitter
	ErrorEmitter
	stts                 []STT
	capabilities         STTCapabilities
	maxRetryPerSTT       int
	attemptTimeout       time.Duration
	retryInterval        time.Duration
	mu                   sync.Mutex
	available            []bool
	recovering           []bool
	recoveryCancels      []context.CancelFunc
	recoveringStream     []bool
	recoveryStreams      []RecognizeStream
	metricsUnsubscribes  []func()
	availabilityHandlers []availabilityHandlerSubscription
	nextAvailabilityID   uint64
}

const (
	defaultFallbackAttemptTimeout = 10 * time.Second
	defaultFallbackRetryInterval  = 5 * time.Second
)

type FallbackAdapterOptions struct {
	MaxRetryPerSTT int
	DisableRetries bool
	AttemptTimeout time.Duration
	RetryInterval  time.Duration
}

func DefaultFallbackAdapterOptions() FallbackAdapterOptions {
	return FallbackAdapterOptions{
		MaxRetryPerSTT: 1,
		AttemptTimeout: defaultFallbackAttemptTimeout,
		RetryInterval:  defaultFallbackRetryInterval,
	}
}

type AvailabilityChangedEvent struct {
	STT       STT
	Available bool
}

type AvailabilityChangedHandler func(AvailabilityChangedEvent)

type availabilityHandlerSubscription struct {
	id      uint64
	handler AvailabilityChangedHandler
}

type FallbackAllFailedError struct {
	Count    int
	Labels   []string
	Duration time.Duration
	Err      error
}

func (e *FallbackAllFailedError) Error() string {
	return fallbackAllFailedMessage(e.Labels, e.Duration)
}

func (e *FallbackAllFailedError) Unwrap() error {
	return e.Err
}

func fallbackAllFailedMessage(labels []string, duration time.Duration) string {
	return fmt.Sprintf("all STTs failed (%v) after %.9g seconds", labels, duration.Seconds())
}

func NewFallbackAdapter(stts []STT) *FallbackAdapter {
	return NewFallbackAdapterWithOptions(stts, DefaultFallbackAdapterOptions())
}

func NewFallbackAdapterWithOptions(stts []STT, options FallbackAdapterOptions) *FallbackAdapter {
	return newFallbackAdapter(stts, nil, options)
}

func NewFallbackAdapterWithVAD(stts []STT, vad vad.VAD) *FallbackAdapter {
	return NewFallbackAdapterWithVADAndOptions(stts, vad, DefaultFallbackAdapterOptions())
}

func NewFallbackAdapterWithVADAndOptions(stts []STT, vad vad.VAD, options FallbackAdapterOptions) *FallbackAdapter {
	return newFallbackAdapter(stts, vad, options)
}

func newFallbackAdapter(stts []STT, vad vad.VAD, options FallbackAdapterOptions) *FallbackAdapter {
	if len(stts) == 0 {
		panic("At least one STT instance must be provided.")
	}
	if options.DisableRetries {
		options.MaxRetryPerSTT = 0
	} else if options.MaxRetryPerSTT == 0 {
		options.MaxRetryPerSTT = 1
	}
	if options.AttemptTimeout <= 0 {
		options.AttemptTimeout = defaultFallbackAttemptTimeout
	}
	if options.RetryInterval <= 0 {
		options.RetryInterval = defaultFallbackRetryInterval
	}

	if vad == nil {
		nonStreamingLabels := make([]string, 0)
		for _, stt := range stts {
			if !stt.Capabilities().Streaming {
				nonStreamingLabels = append(nonStreamingLabels, stt.Label())
			}
		}
		if len(nonStreamingLabels) > 0 {
			panic(fmt.Sprintf(
				"STTs do not support streaming: %s. Provide a VAD to enable stt.StreamAdapter automatically or wrap them with stt.StreamAdapter before using this adapter.",
				strings.Join(nonStreamingLabels, ", "),
			))
		}
	}

	wrapped := make([]STT, len(stts))
	for i, stt := range stts {
		if !stt.Capabilities().Streaming {
			wrapped[i] = NewStreamAdapter(stt, vad)
			continue
		}
		wrapped[i] = stt
	}

	capabilities := STTCapabilities{
		Streaming:           true,
		InterimResults:      true,
		Diarization:         true,
		OfflineRecognize:    true,
		ProviderEndpointing: true,
		VoiceActivity:       true,
	}
	if len(wrapped) > 0 {
		capabilities.AlignedTranscript = wrapped[0].Capabilities().AlignedTranscript
	}
	for _, stt := range wrapped {
		sttCapabilities := stt.Capabilities()
		capabilities.Streaming = capabilities.Streaming && sttCapabilities.Streaming
		capabilities.InterimResults = capabilities.InterimResults && sttCapabilities.InterimResults
		capabilities.Diarization = capabilities.Diarization && sttCapabilities.Diarization
		capabilities.ProviderEndpointing = capabilities.ProviderEndpointing && sttCapabilities.ProviderEndpointing
		capabilities.VoiceActivity = capabilities.VoiceActivity && sttCapabilities.VoiceActivity
		if sttCapabilities.AlignedTranscript == "" {
			capabilities.AlignedTranscript = ""
		}
	}

	return &FallbackAdapter{
		stts:             wrapped,
		capabilities:     capabilities,
		maxRetryPerSTT:   options.MaxRetryPerSTT,
		attemptTimeout:   options.AttemptTimeout,
		retryInterval:    options.RetryInterval,
		available:        initialAvailability(len(wrapped)),
		recovering:       make([]bool, len(wrapped)),
		recoveryCancels:  make([]context.CancelFunc, len(wrapped)),
		recoveringStream: make([]bool, len(wrapped)),
		recoveryStreams:  make([]RecognizeStream, len(wrapped)),
	}
}

func initialAvailability(size int) []bool {
	available := make([]bool, size)
	for i := range available {
		available[i] = true
	}
	return available
}

func (f *FallbackAdapter) Label() string {
	return "stt.FallbackAdapter"
}

func (f *FallbackAdapter) nextInstance() STT {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, provider := range f.stts {
		if f.available[i] {
			return provider
		}
	}
	return f.stts[0]
}

func (f *FallbackAdapter) Model() string {
	return Model(f.nextInstance())
}

func (f *FallbackAdapter) Provider() string {
	return Provider(f.nextInstance())
}

func (f *FallbackAdapter) Prewarm() {
}

func (f *FallbackAdapter) Capabilities() STTCapabilities {
	caps := f.capabilities
	caps.ManualFlush = len(f.stts) > 0
	for _, provider := range f.stts {
		if !provider.Capabilities().ManualFlush {
			caps.ManualFlush = false
			break
		}
	}
	return caps
}

func (f *FallbackAdapter) Close() error {
	f.mu.Lock()
	cancels := append([]context.CancelFunc(nil), f.recoveryCancels...)
	for i := range f.recoveryCancels {
		f.recoveryCancels[i] = nil
	}
	streams := append([]RecognizeStream(nil), f.recoveryStreams...)
	for i := range f.recoveryStreams {
		f.recoveryStreams[i] = nil
	}
	metricsUnsubscribes := append([]func(){}, f.metricsUnsubscribes...)
	f.metricsUnsubscribes = nil
	f.mu.Unlock()

	for _, cancel := range cancels {
		if cancel != nil {
			cancel()
		}
	}
	for _, unsubscribe := range metricsUnsubscribes {
		unsubscribe()
	}
	closeStreams(streams)
	return nil
}

func (f *FallbackAdapter) OnMetricsCollected(handler STTMetricsHandler) func() {
	localUnsubscribe := f.MetricsEmitter.OnMetricsCollected(handler)
	providerUnsubscribes := make([]func(), 0, len(f.stts))
	for _, stt := range f.stts {
		if collector, ok := stt.(metricsCollectorSTT); ok {
			providerUnsubscribes = append(providerUnsubscribes, collector.OnMetricsCollected(handler))
		}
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

func (f *FallbackAdapter) OnError(handler STTErrorHandler) func() {
	return f.ErrorEmitter.OnError(handler)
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

func (f *FallbackAdapter) Recognize(ctx context.Context, frames []*model.AudioFrame, language string) (*SpeechEvent, error) {
	startedAt := time.Now()
	var lastErr error
	allFailed := f.allUnavailable()
	for i, stt := range f.stts {
		if !allFailed && !f.isAvailable(i) {
			continue
		}
		if i > 0 {
			logger.Logger.Infow("Falling back to next STT", "stt", stt.Label(), "previous_error", lastErr)
		}
		for attempt := 0; attempt <= f.maxRetryPerSTT; attempt++ {
			res, err := f.recognizeAttempt(ctx, stt, frames, language)
			if err == nil {
				f.setAvailable(i, true)
				return res, nil
			}
			lastErr = err
			if attempt < f.maxRetryPerSTT {
				logger.Logger.Warnw("Retrying STT recognize", err, "stt", stt.Label(), "attempt", attempt+1)
				if err := f.waitRetryInterval(ctx); err != nil {
					lastErr = err
					break
				}
			}
		}
		f.setAvailable(i, false)
		f.tryRecover(ctx, i, frames, language)
	}
	return nil, &FallbackAllFailedError{
		Count:    len(f.stts),
		Labels:   f.labels(),
		Duration: time.Since(startedAt),
		Err:      lastErr,
	}
}

func (f *FallbackAdapter) labels() []string {
	labels := make([]string, len(f.stts))
	for i, stt := range f.stts {
		labels[i] = stt.Label()
	}
	return labels
}

func (f *FallbackAdapter) tryRecover(ctx context.Context, index int, frames []*model.AudioFrame, language string) {
	if !f.markRecovering(index) {
		return
	}
	recoveryCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f.setRecoveryCancel(index, cancel)

	go func() {
		defer cancel()
		defer f.setRecoveryCancel(index, nil)
		defer f.clearRecovering(index)

		stt := f.stts[index]
		for attempt := 0; attempt <= f.maxRetryPerSTT; attempt++ {
			if _, err := f.recognizeAttempt(recoveryCtx, stt, frames, language); err == nil {
				f.setAvailable(index, true)
				logger.Logger.Infow("Recovered STT provider", "stt", stt.Label())
				return
			}
			if attempt < f.maxRetryPerSTT {
				if err := f.waitRetryInterval(recoveryCtx); err != nil {
					return
				}
			}
		}
	}()
}

func (f *FallbackAdapter) setRecoveryCancel(index int, cancel context.CancelFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if index < 0 || index >= len(f.recoveryCancels) {
		return
	}
	f.recoveryCancels[index] = cancel
}

func (f *FallbackAdapter) waitRetryInterval(ctx context.Context) error {
	if f.retryInterval <= 0 {
		return nil
	}
	timer := time.NewTimer(f.retryInterval)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *FallbackAdapter) recognizeAttempt(ctx context.Context, stt STT, frames []*model.AudioFrame, language string) (*SpeechEvent, error) {
	attemptCtx := ctx
	var cancel context.CancelFunc
	if f.attemptTimeout > 0 {
		attemptCtx, cancel = context.WithTimeout(ctx, f.attemptTimeout)
		defer cancel()
	}
	return stt.Recognize(attemptCtx, frames, language)
}

func (f *FallbackAdapter) allUnavailable() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, available := range f.available {
		if available {
			return false
		}
	}
	return true
}

func (f *FallbackAdapter) isAvailable(index int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if index < 0 || index >= len(f.available) {
		return false
	}
	return f.available[index]
}

func (f *FallbackAdapter) setAvailable(index int, available bool) {
	f.mu.Lock()
	if index < 0 || index >= len(f.available) {
		f.mu.Unlock()
		return
	}
	if f.available[index] == available {
		f.mu.Unlock()
		return
	}
	f.available[index] = available
	event := AvailabilityChangedEvent{STT: f.stts[index], Available: available}
	subscriptions := append([]availabilityHandlerSubscription(nil), f.availabilityHandlers...)
	f.mu.Unlock()

	for _, subscription := range subscriptions {
		callAvailabilityChangedHandler(subscription.handler, event)
	}
}

func (f *FallbackAdapter) markRecovering(index int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if index < 0 || index >= len(f.recovering) {
		return false
	}
	if f.recovering[index] {
		return false
	}
	f.recovering[index] = true
	return true
}

func (f *FallbackAdapter) clearRecovering(index int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if index < 0 || index >= len(f.recovering) {
		return
	}
	f.recovering[index] = false
}

func (f *FallbackAdapter) markRecoveringStream(index int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if index < 0 || index >= len(f.recoveringStream) {
		return false
	}
	if f.recoveringStream[index] {
		return false
	}
	f.recoveringStream[index] = true
	return true
}

func (f *FallbackAdapter) clearRecoveringStream(index int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if index < 0 || index >= len(f.recoveringStream) {
		return
	}
	f.recoveringStream[index] = false
}

type fallbackRecognizeStream struct {
	adapter  *FallbackAdapter
	ctx      context.Context
	language string

	mu           sync.Mutex
	activeStream RecognizeStream
	activeCancel context.CancelFunc
	activeIndex  int
	retries      map[int]int
	inputBuffer  []fallbackRecognizeInput
	rateGuard    SampleRateGuard
	inputEnded   bool
	startOffset  float64
	startTime    float64
	recoveries   []fallbackRecoveryStream
	startedAt    time.Time
	lastErr      error

	eventCh     chan *SpeechEvent
	errCh       chan error
	closeCh     chan struct{}
	closed      bool
	terminalErr error
}

type fallbackRecoveryStream struct {
	provider STT
	stream   RecognizeStream
}

type fallbackRecognizeInput struct {
	frame *model.AudioFrame
	flush flushKind
	end   bool
}

func (f *FallbackAdapter) Stream(ctx context.Context, language string) (RecognizeStream, error) {
	s := &fallbackRecognizeStream{
		adapter:     f,
		ctx:         ctx,
		language:    language,
		eventCh:     make(chan *SpeechEvent, 100),
		errCh:       make(chan error, 1),
		closeCh:     make(chan struct{}),
		inputBuffer: make([]fallbackRecognizeInput, 0),
		retries:     make(map[int]int),
		startedAt:   time.Now(),
		startTime:   streamStartTimeNow(),
	}

	go s.monitorStream()

	return s, nil
}

func (s *fallbackRecognizeStream) tryStartStream(index int) error {
	var lastErr error
	allFailed := s.adapter.allUnavailable()
	for i := index; i < len(s.adapter.stts); i++ {
		if !allFailed && !s.adapter.isAvailable(i) {
			s.tryRecoverStream(i)
			continue
		}
		for {
			stt := s.adapter.stts[i]
			stream, streamCancel, err := s.startProviderStream(s.ctx, stt)
			if err == nil && isNilRecognizeStream(stream) {
				if streamCancel != nil {
					streamCancel()
				}
				err = errors.New("STT returned nil stream")
			}
			if err != nil {
				logger.Logger.Errorw("Failed to start STT stream", err, "stt", stt.Label())
				lastErr = err
				if s.canRetrySTT(i) {
					s.retries[i]++
					if err := s.adapter.waitRetryInterval(s.ctx); err != nil {
						lastErr = err
						break
					}
					continue
				}
				s.adapter.setAvailable(i, false)
				s.tryRecoverStream(i)
				break
			}

			if err := s.installActiveStream(stream, streamCancel, i); err != nil {
				stream.Close()
				if streamCancel != nil {
					streamCancel()
				}
				if errors.Is(err, context.Canceled) {
					return err
				}
				lastErr = err
				if s.canRetrySTT(i) {
					s.retries[i]++
					if err := s.adapter.waitRetryInterval(s.ctx); err != nil {
						lastErr = err
						break
					}
					continue
				}
				s.adapter.setAvailable(i, false)
				s.tryRecoverStream(i)
				break
			}

			s.adapter.setAvailable(i, true)
			return nil
		}
	}

	if lastErr != nil {
		return s.allFailedError(lastErr)
	}
	return s.allFailedError(s.lastErr)
}

func (s *fallbackRecognizeStream) installActiveStream(stream RecognizeStream, cancel context.CancelFunc, index int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return context.Canceled
	}
	// Keep replay and activation atomic with input accepted during failover.
	if err := replayFallbackInputs(s.adapter.stts[index], stream, s.inputBuffer); err != nil {
		return err
	}
	s.applyTiming(stream)
	s.activeStream = stream
	s.activeCancel = cancel
	s.activeIndex = index
	return nil
}

func (s *fallbackRecognizeStream) startProviderStream(ctx context.Context, stt STT) (RecognizeStream, context.CancelFunc, error) {
	startCtx, cancel := context.WithCancel(ctx)
	type streamResult struct {
		stream RecognizeStream
		err    error
	}
	resultCh := make(chan streamResult, 1)
	go func() {
		stream, err := stt.Stream(startCtx, s.language)
		resultCh <- streamResult{stream: stream, err: err}
	}()

	if s.adapter.attemptTimeout <= 0 {
		result := <-resultCh
		if result.err != nil {
			cancel()
			return nil, nil, result.err
		}
		return result.stream, cancel, nil
	}

	timer := time.NewTimer(s.adapter.attemptTimeout)
	defer timer.Stop()
	select {
	case result := <-resultCh:
		if result.err != nil {
			cancel()
			return nil, nil, result.err
		}
		return result.stream, cancel, nil
	case <-timer.C:
		cancel()
		return nil, nil, context.DeadlineExceeded
	case <-ctx.Done():
		cancel()
		return nil, nil, ctx.Err()
	}
}

func (s *fallbackRecognizeStream) allFailedError(err error) error {
	return &FallbackAllFailedError{
		Count:    len(s.adapter.stts),
		Labels:   s.adapter.labels(),
		Duration: time.Since(s.startedAt),
		Err:      err,
	}
}

func (s *fallbackRecognizeStream) StartTimeOffset() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startOffset
}

func (s *fallbackRecognizeStream) SetStartTimeOffset(offset float64) {
	if offset < 0 {
		panic("start_time_offset must be non-negative")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startOffset = offset
	s.applyTiming(s.activeStream)
}

func (s *fallbackRecognizeStream) StartTime() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startTime
}

func (s *fallbackRecognizeStream) SetStartTime(startTime float64) {
	if startTime < 0 {
		panic("start_time must be non-negative")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startTime = startTime
	s.applyTiming(s.activeStream)
}

func (s *fallbackRecognizeStream) applyTiming(stream RecognizeStream) {
	timing, ok := stream.(StreamTiming)
	if !ok {
		return
	}
	SetStreamStartTimeOffset(timing, s.startOffset)
	SetStreamStartTime(timing, s.startTime)
}

func replayFallbackInputs(provider STT, stream RecognizeStream, inputs []fallbackRecognizeInput) error {
	for _, input := range inputs {
		if input.end {
			if ending, ok := stream.(InputEnding); ok {
				if err := ending.EndInput(); err != nil {
					return err
				}
			} else if err := stream.Flush(); err != nil {
				return err
			}
			continue
		}
		if input.flush != noFlush {
			if err := input.flush.forward(provider, stream); err != nil {
				return err
			}
			continue
		}
		if err := stream.PushFrame(input.frame); err != nil {
			return err
		}
	}
	return nil
}

func (s *fallbackRecognizeStream) monitorStream() {
	if err := s.tryStartStream(0); err != nil {
		s.closeRecoveries()
		s.finish(err)
		return
	}

	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		stream := s.activeStream
		s.mu.Unlock()

		ev, err := s.nextActiveStreamEvent(stream)
		if err != nil {
			if errors.Is(err, io.EOF) {
				_ = stream.Close()
				s.mu.Lock()
				if s.activeCancel != nil {
					s.activeCancel()
					s.activeCancel = nil
				}
				s.mu.Unlock()
				s.finish(io.EOF)
				return
			}

			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				return
			}

			// Try fallback
			logger.Logger.Warnw("STT stream failed, attempting fallback", err, "failed_stt", s.adapter.stts[s.activeIndex].Label())
			stream.Close()
			s.activeStream = nil
			if s.activeCancel != nil {
				s.activeCancel()
				s.activeCancel = nil
			}
			s.lastErr = err

			nextIndex := s.activeIndex + 1
			if s.canRetrySTT(s.activeIndex) {
				s.retries[s.activeIndex]++
				nextIndex = s.activeIndex
				if retryErr := s.adapter.waitRetryInterval(s.ctx); retryErr != nil {
					recoveries := s.detachRecoveriesLocked()
					s.closed = true
					s.terminalErr = retryErr
					close(s.closeCh)
					s.mu.Unlock()
					closeStreams(recoveries)
					return
				}
			} else {
				s.adapter.setAvailable(s.activeIndex, false)
			}
			failedIndex := s.activeIndex
			s.mu.Unlock()
			if nextIndex != failedIndex {
				s.tryRecoverStream(failedIndex)
			}

			if fbErr := s.tryStartStream(nextIndex); fbErr != nil {
				s.mu.Lock()
				if s.closed {
					s.mu.Unlock()
					return
				}
				recoveries := s.detachRecoveriesLocked()
				s.closed = true
				s.terminalErr = fbErr
				close(s.closeCh)
				s.mu.Unlock()
				closeStreams(recoveries)
				return
			}
			continue
		}

		// Success, forward event
		if ev.Type == SpeechEventFinalTranscript {
			// Clear buffered input on final transcript since we don't need to replay previous turns.
			s.mu.Lock()
			s.inputBuffer = make([]fallbackRecognizeInput, 0)
			s.mu.Unlock()
		}

		select {
		case s.eventCh <- ev:
		case <-s.closeCh:
			return
		}
	}
}

func (s *fallbackRecognizeStream) nextActiveStreamEvent(stream RecognizeStream) (*SpeechEvent, error) {
	if s.adapter.attemptTimeout <= 0 {
		return stream.Next()
	}

	type nextResult struct {
		event *SpeechEvent
		err   error
	}
	resultCh := make(chan nextResult, 1)
	go func() {
		event, err := stream.Next()
		resultCh <- nextResult{event: event, err: err}
	}()

	timer := time.NewTimer(s.adapter.attemptTimeout)
	defer timer.Stop()

	select {
	case result := <-resultCh:
		return result.event, result.err
	case <-timer.C:
		_ = stream.Close()
		return nil, context.DeadlineExceeded
	case <-s.closeCh:
		return nil, context.Canceled
	}
}

func (s *fallbackRecognizeStream) finish(err error) {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.terminalErr = err
		close(s.closeCh)
	}
	s.mu.Unlock()
}

func (s *fallbackRecognizeStream) canRetrySTT(index int) bool {
	if s.adapter.maxRetryPerSTT <= 0 {
		return false
	}
	if s.retries == nil {
		s.retries = make(map[int]int)
	}
	return s.retries[index] < s.adapter.maxRetryPerSTT
}

func (s *fallbackRecognizeStream) tryRecoverStream(index int) {
	if !s.adapter.markRecoveringStream(index) {
		return
	}
	recoveryCtx := context.WithoutCancel(s.ctx)
	stt := s.adapter.stts[index]
	stream, streamCancel, err := s.startProviderStream(recoveryCtx, stt)
	if err != nil || isNilRecognizeStream(stream) {
		if streamCancel != nil {
			streamCancel()
		}
		s.adapter.clearRecoveringStream(index)
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		streamCancel()
		_ = stream.Close()
		s.adapter.clearRecoveringStream(index)
		return
	}
	s.applyTiming(stream)
	s.adapter.setRecoveryStream(index, stream)
	s.recoveries = append(s.recoveries, fallbackRecoveryStream{provider: stt, stream: stream})
	s.mu.Unlock()

	go func() {
		defer stream.Close()
		defer streamCancel()
		defer s.removeRecovery(stream)
		defer s.adapter.setRecoveryStream(index, nil)
		defer s.adapter.clearRecoveringStream(index)

		for {
			ev, err := s.nextRecoveryStreamEvent(stream)
			if err != nil {
				return
			}
			if ev.Type != SpeechEventFinalTranscript || len(ev.Alternatives) == 0 || ev.Alternatives[0].Text == "" {
				continue
			}
			s.adapter.setAvailable(index, true)
			logger.Logger.Infow("Recovered STT stream provider", "stt", stt.Label())
			return
		}
	}()
}

func (s *fallbackRecognizeStream) nextRecoveryStreamEvent(stream RecognizeStream) (*SpeechEvent, error) {
	if s.adapter.attemptTimeout <= 0 {
		return stream.Next()
	}

	type nextResult struct {
		event *SpeechEvent
		err   error
	}
	resultCh := make(chan nextResult, 1)
	go func() {
		event, err := stream.Next()
		resultCh <- nextResult{event: event, err: err}
	}()

	timer := time.NewTimer(s.adapter.attemptTimeout)
	defer timer.Stop()

	select {
	case result := <-resultCh:
		return result.event, result.err
	case <-timer.C:
		_ = stream.Close()
		return nil, context.DeadlineExceeded
	}
}

func (f *FallbackAdapter) setRecoveryStream(index int, stream RecognizeStream) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if index < 0 || index >= len(f.recoveryStreams) {
		return
	}
	f.recoveryStreams[index] = stream
}

func (s *fallbackRecognizeStream) removeRecovery(stream RecognizeStream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, recovery := range s.recoveries {
		if recovery.stream == stream {
			s.recoveries = append(s.recoveries[:i], s.recoveries[i+1:]...)
			return
		}
	}
}

func (s *fallbackRecognizeStream) PushFrame(frame *model.AudioFrame) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.inputEnded {
		return fmt.Errorf("stream input ended")
	}
	if s.closed {
		return fmt.Errorf("stream closed")
	}
	if err := s.rateGuard.Check(frame); err != nil {
		return err
	}

	s.inputBuffer = append(s.inputBuffer, fallbackRecognizeInput{frame: frame})

	// Keep buffer reasonable (e.g., last 30 seconds at 100 frames/sec)
	if len(s.inputBuffer) > 3000 {
		s.inputBuffer = s.inputBuffer[len(s.inputBuffer)-3000:]
	}

	for _, recovery := range s.recoveries {
		_ = recovery.stream.PushFrame(frame)
	}
	if isNilRecognizeStream(s.activeStream) {
		return nil
	}
	return s.activeStream.PushFrame(frame)
}

func (s *fallbackRecognizeStream) ManualFlush() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if isNilRecognizeStream(s.activeStream) {
		return s.adapter.Capabilities().ManualFlush
	}
	return SupportsManualFlush(s.adapter.stts[s.activeIndex], s.activeStream)
}

func (s *fallbackRecognizeStream) Flush() error { return s.flush(ordinaryFlush) }

func (s *fallbackRecognizeStream) flushTurnBoundary() error { return s.flush(turnBoundaryFlush) }

func (s *fallbackRecognizeStream) flush(kind flushKind) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inputEnded {
		return fmt.Errorf("stream input ended")
	}
	if s.closed {
		return fmt.Errorf("stream closed")
	}
	s.inputBuffer = append(s.inputBuffer, fallbackRecognizeInput{flush: kind})
	for _, recovery := range s.recoveries {
		_ = kind.forward(recovery.provider, recovery.stream)
	}
	if isNilRecognizeStream(s.activeStream) {
		return nil
	}
	return kind.forward(s.adapter.stts[s.activeIndex], s.activeStream)
}

func (s *fallbackRecognizeStream) EndInput() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inputEnded {
		return fmt.Errorf("stream input ended")
	}
	if s.closed {
		return fmt.Errorf("stream closed")
	}
	s.inputEnded = true
	s.inputBuffer = append(s.inputBuffer, fallbackRecognizeInput{flush: ordinaryFlush}, fallbackRecognizeInput{end: true})
	for _, recovery := range s.recoveries {
		_ = recovery.stream.Flush()
		if ending, ok := recovery.stream.(InputEnding); ok {
			_ = ending.EndInput()
		} else {
			continue
		}
	}
	if isNilRecognizeStream(s.activeStream) {
		return nil
	}
	if err := s.activeStream.Flush(); err != nil {
		return err
	}
	if ending, ok := s.activeStream.(InputEnding); ok {
		return ending.EndInput()
	}
	return nil
}

func (s *fallbackRecognizeStream) Close() error {
	s.mu.Lock()
	// Close always ends input, even if the monitor already marked the stream closed
	// (e.g. provider EOF). Callers expect post-Close input ops to report "input ended".
	s.inputEnded = true
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	activeStream := s.activeStream
	activeCancel := s.activeCancel
	s.activeCancel = nil
	recoveries := s.detachRecoveriesLocked()
	close(s.closeCh)
	s.mu.Unlock()

	closeStreams(recoveries)
	if activeCancel != nil {
		activeCancel()
	}
	if isNilRecognizeStream(activeStream) {
		return nil
	}
	return activeStream.Close()
}

func (s *fallbackRecognizeStream) closeRecoveries() {
	s.mu.Lock()
	recoveries := s.detachRecoveriesLocked()
	s.mu.Unlock()
	closeStreams(recoveries)
}

func (s *fallbackRecognizeStream) detachRecoveriesLocked() []RecognizeStream {
	recoveries := make([]RecognizeStream, 0, len(s.recoveries))
	for _, recovery := range s.recoveries {
		recoveries = append(recoveries, recovery.stream)
	}
	s.recoveries = nil
	return recoveries
}

func closeStreams(streams []RecognizeStream) {
	for _, stream := range streams {
		if isNilRecognizeStream(stream) {
			continue
		}
		_ = stream.Close()
	}
}

func isNilRecognizeStream(stream RecognizeStream) bool {
	if stream == nil {
		return true
	}
	value := reflect.ValueOf(stream)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func (s *fallbackRecognizeStream) Next() (*SpeechEvent, error) {
	select {
	case ev := <-s.eventCh:
		return ev, nil
	case err := <-s.errCh:
		return nil, err
	case <-s.closeCh:
		select {
		case ev := <-s.eventCh:
			return ev, nil
		default:
		}
		s.mu.Lock()
		err := s.terminalErr
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return nil, io.EOF
	}
}
