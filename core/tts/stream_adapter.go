package tts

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
	cavosmath "github.com/cavos-io/rtp-agent/library/math"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"github.com/cavos-io/rtp-agent/library/tokenize"
)

type StreamAdapter struct {
	MetricsEmitter
	ErrorEmitter
	mu               sync.Mutex
	forwardMu        sync.Mutex
	tts              TTS
	innerUnsubscribe func()
	innerGeneration  uint64
	subscribers      int
	active           []*streamAdapterWrapper
	utterance        bool
}

type StreamAdapterOption func(*StreamAdapter)

// WithUtteranceChunking sends each utterance (all text up to Flush or
// EndInput) to the provider as one Synthesize call instead of one per
// sentence. Providers that sample each request independently (Gemini TTS)
// can drift in voice between requests; one request per utterance removes
// those boundaries at the cost of waiting for the whole utterance's text.
func WithUtteranceChunking() StreamAdapterOption {
	return func(a *StreamAdapter) { a.utterance = true }
}

func NewStreamAdapter(t TTS, opts ...StreamAdapterOption) *StreamAdapter {
	adapter := &StreamAdapter{
		tts: t,
	}
	for _, opt := range opts {
		opt(adapter)
	}
	return adapter
}

func (a *StreamAdapter) Label() string {
	return "tts.StreamAdapter"
}

func (a *StreamAdapter) Model() string {
	return Model(a.tts)
}

func (a *StreamAdapter) Provider() string {
	return Provider(a.tts)
}

func (a *StreamAdapter) Prewarm() {
	Prewarm(a.tts)
}

func (a *StreamAdapter) Close() error {
	a.mu.Lock()
	unsubscribe := a.innerUnsubscribe
	a.innerUnsubscribe = nil
	a.mu.Unlock()

	if unsubscribe != nil {
		unsubscribe()
	}
	return nil
}

// OnMetricsCollected also delivers the inner provider's metrics, re-keyed to
// the stream that is synthesizing. The forwarded token counts are the running
// total of that stream, not a delta, so a subscriber must keep the last value
// per request id and must not add them up.
//
// The adapter listens to the inner provider only while it has a subscriber:
// the first subscriber starts it and the last one to unsubscribe stops it, so a
// short-lived adapter leaves nothing behind on a long-lived provider.
func (a *StreamAdapter) OnMetricsCollected(handler TTSMetricsHandler) func() {
	a.acquireInner()
	unsubscribe := a.MetricsEmitter.OnMetricsCollected(handler)
	var once sync.Once
	return func() {
		once.Do(func() {
			unsubscribe()
			a.releaseInner()
		})
	}
}

// acquireInner counts a subscriber and subscribes to the inner provider if no
// other subscriber has, so a provider metric is attributed once however many
// subscribers the adapter has.
func (a *StreamAdapter) acquireInner() {
	collector, ok := a.tts.(metricsCollectorTTS)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.subscribers++
	if !ok || a.innerUnsubscribe != nil {
		return
	}
	// Each provider subscription has its own generation. The provider hands a
	// callback to an emit that is already running even after it was removed, and
	// a new subscription can start before the old one is removed, so a callback
	// that is not of the current generation must not attribute anything.
	a.innerGeneration++
	generation := a.innerGeneration
	a.innerUnsubscribe = collector.OnMetricsCollected(func(m *telemetry.TTSMetrics) {
		// Attribute and emit under one lock, so two provider metrics for the same
		// stream reach subscribers in the order their running totals were made.
		a.forwardMu.Lock()
		defer a.forwardMu.Unlock()
		if forwarded := a.attributeToWrapper(generation, m); forwarded != nil {
			a.EmitMetricsCollected(forwarded)
		}
	})
}

func (a *StreamAdapter) releaseInner() {
	a.mu.Lock()
	a.subscribers--
	var unsubscribe func()
	if a.subscribers == 0 {
		unsubscribe = a.innerUnsubscribe
		a.innerUnsubscribe = nil
	}
	a.mu.Unlock()

	if unsubscribe != nil {
		unsubscribe()
	}
}

func (a *StreamAdapter) OnError(handler TTSErrorHandler) func() {
	return a.ErrorEmitter.OnError(handler)
}

func (a *StreamAdapter) Capabilities() TTSCapabilities {
	return TTSCapabilities{Streaming: true, AlignedTranscript: true}
}

func (a *StreamAdapter) SampleRate() int {
	return a.tts.SampleRate()
}

func (a *StreamAdapter) NumChannels() int {
	return a.tts.NumChannels()
}

func (a *StreamAdapter) Synthesize(ctx context.Context, text string) (ChunkedStream, error) {
	return a.tts.Synthesize(ctx, text)
}

// setActiveWrapper marks w as synthesizing. Several wrappers can synthesize at
// once when replies overlap, so they are kept in a list rather than one slot.
func (a *StreamAdapter) setActiveWrapper(w *streamAdapterWrapper) {
	a.mu.Lock()
	a.active = append(a.active, w)
	a.mu.Unlock()
}

// clearActiveWrapper removes one entry for w, so a wrapper that finishes
// does not hide another that is still synthesizing.
func (a *StreamAdapter) clearActiveWrapper(w *streamAdapterWrapper) {
	a.mu.Lock()
	for i := len(a.active) - 1; i >= 0; i-- {
		if a.active[i] == w {
			a.active = append(a.active[:i], a.active[i+1:]...)
			break
		}
	}
	a.mu.Unlock()
}

// attributeToWrapper re-keys an inner provider metric to the request id of the
// wrapper stream that is synthesizing. The wrapper rewrites the request id on
// every audio frame, so the inner id never matches the inference's. Each
// sentence is a separate provider request, so token counts are accumulated per
// wrapper and every forwarded metric carries the running total of the stream.
// Providers emit their metric before their stream ends, inside the window in
// which the wrapper is active. A metric that arrives when no wrapper is
// synthesizing, for example from a cancelled request, keeps the inner request
// id and is dropped by the merge. When two wrappers synthesize at the same
// time, the metric goes to the one that started last, which may not be the one
// that made the request; each wrapper's total can then be off, but every metric
// is counted once, so the sum over all wrappers is the provider's total.
func (a *StreamAdapter) attributeToWrapper(generation uint64, m *telemetry.TTSMetrics) *telemetry.TTSMetrics {
	if m == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.innerUnsubscribe == nil || generation != a.innerGeneration {
		return nil
	}
	if len(a.active) == 0 {
		return m
	}
	w := a.active[len(a.active)-1]
	w.inputTokens += m.InputTokens
	w.outputTokens += m.OutputTokens
	w.totalTokens += m.TotalTokens
	forwarded := *m
	forwarded.RequestID = w.requestID
	forwarded.InputTokens = w.inputTokens
	forwarded.OutputTokens = w.outputTokens
	forwarded.TotalTokens = w.totalTokens
	return &forwarded
}

func (a *StreamAdapter) innerSelfReports() bool {
	_, ok := a.tts.(metricsCollectorTTS)
	return ok
}

type streamAdapterWrapper struct {
	adapter   *StreamAdapter
	ctx       context.Context
	cancel    context.CancelFunc
	requestID string
	segmentID string
	eventCh   chan *SynthesizedAudio
	errCh     chan error
	inputCh   chan streamAdapterInput
	flushCh   chan struct{}
	doneCh    chan struct{}
	mu        sync.Mutex
	active    ChunkedStream
	closed    bool
	inputDone bool
	started   bool
	done      bool
	exception error

	inputTokens, outputTokens, totalTokens int // guarded by adapter.mu

	segmentPending *SynthesizedAudio
	metrics        map[string]*streamAdapterSegmentMetrics
	audioCursor    float64
}

type streamAdapterInput struct {
	text  string
	flush bool
}

type streamAdapterSegmentMetrics struct {
	text      string
	startedAt time.Time
	ttfb      float64
	ttfbSet   bool
	audioDur  float64
}

func (a *StreamAdapter) Stream(ctx context.Context) (SynthesizeStream, error) {
	ctx, cancel := context.WithCancel(ctx)
	w := &streamAdapterWrapper{
		adapter:   a,
		ctx:       ctx,
		cancel:    cancel,
		requestID: cavosmath.ShortUUID(""),
		segmentID: cavosmath.ShortUUID(""),
		eventCh:   make(chan *SynthesizedAudio, 100),
		errCh:     make(chan error, 1),
		inputCh:   make(chan streamAdapterInput, 100),
		flushCh:   make(chan struct{}, 100),
		doneCh:    make(chan struct{}),
		metrics:   make(map[string]*streamAdapterSegmentMetrics),
	}

	go w.run()
	return w, nil
}

func (w *streamAdapterWrapper) run() {
	tokenizer := newRetainFormatSentenceStream("en")
	if w.adapter.utterance {
		// One token for the whole buffer: nothing is emitted until Flush or EndInput.
		// ponytail: no length cap, so a very long reply is one request; split at a
		// sentence boundary past ~1,500 chars if providers drift on long inputs.
		tokenizer = tokenize.NewBufferedTokenStream(func(s string) []string { return []string{s} }, 0, 0)
	}
	var helpers sync.WaitGroup
	defer func() {
		w.cancel()
		helpers.Wait()
		close(w.eventCh)
		close(w.doneCh)
	}()

	// Stream text to tokenizer
	helpers.Add(1)
	go func() {
		defer helpers.Done()
		for {
			select {
			case <-w.ctx.Done():
				tokenizer.AClose()
				return
			case input, ok := <-w.inputCh:
				if !ok {
					if w.isClosed() {
						tokenizer.AClose()
						return
					}
					tokenizer.Flush()
					tokenizer.Close()
					return
				}
				if input.flush {
					select {
					case w.flushCh <- struct{}{}:
					default:
					}
					tokenizer.Flush()
					continue
				}
				tokenizer.PushText(input.text)
			}
		}
	}()

	// Read sentences and synthesize
	for {
		tok, err := tokenizer.Next()
		if err != nil {
			break
		}
		if tok.Token != "" {
			if err := w.synthesize(tok.Token, w.segmentID); err != nil {
				if w.isClosed() {
					w.markDone(nil)
					return
				}
				w.markDone(err)
				w.sendErr(err)
				return
			}
		}
		w.flushCompletedSegments()
	}
	w.flushSegmentPending(true)
	w.markDone(nil)
}

func (w *streamAdapterWrapper) emitAudio(audio *SynthesizedAudio) {
	select {
	case w.eventCh <- audio:
	case <-w.ctx.Done():
	}
}

func (w *streamAdapterWrapper) flushCompletedSegments() {
	for {
		select {
		case <-w.flushCh:
			w.flushSegmentPending(false)
		default:
			return
		}
	}
}

func (w *streamAdapterWrapper) synthesize(text string, segmentID string) error {
	synthText := strings.TrimSpace(text)
	if synthText == "" {
		return nil
	}

	w.flushSegmentPending(false)
	w.markSegmentStart(segmentID)

	synthesisStartedAt := time.Now()
	w.adapter.setActiveWrapper(w)
	defer w.adapter.clearActiveWrapper(w)
	stream, err := w.adapter.tts.Synthesize(w.ctx, synthText)
	if err != nil {
		return err
	}
	if isNilChunkedStream(stream) {
		return fmt.Errorf("TTS returned nil chunked stream")
	}
	w.setActiveStream(stream)
	defer func() {
		w.clearActiveStream(stream)
		stream.Close()
	}()

	var pending *SynthesizedAudio
	pendingTail := false
	transcriptPending := true
	for {
		audio, err := stream.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if pending != nil {
					w.setSegmentPending(pending, text, segmentID, transcriptPending)
				} else {
					return fmt.Errorf("no audio frames were pushed for text: %s", synthText)
				}
				return nil
			}
			return err
		}
		if audio == nil || audio.Frame == nil {
			continue
		}
		if audio.SynthesisStartedAt.IsZero() {
			audio = cloneSynthesizedAudio(audio)
			audio.SynthesisStartedAt = synthesisStartedAt
		}

		if pending != nil {
			combined, combineErr := combineAudioFrames(pending.Frame, audio.Frame)
			if pendingTail && combineErr == nil {
				audio = cloneSynthesizedAudio(audio)
				audio.Frame = combined
			} else {
				w.sendSynthesizedAudio(pending, text, segmentID, false, transcriptPending)
				transcriptPending = false
				pendingTail = false
			}
		}

		head, tail, ok := splitSynthesizedAudioTail(audio)
		if ok {
			w.sendSynthesizedAudio(head, text, segmentID, false, transcriptPending)
			transcriptPending = false
			pending = tail
			pendingTail = true
			continue
		}
		pending = tail
		pendingTail = false
	}
}

func isNilChunkedStream(stream ChunkedStream) bool {
	if stream == nil {
		return true
	}
	value := reflect.ValueOf(stream)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func (w *streamAdapterWrapper) setSegmentPending(audio *SynthesizedAudio, text string, segmentID string, includeTranscript bool) {
	audio = cloneSynthesizedAudio(audio)
	audio.SegmentID = segmentID
	audio.RequestID = w.requestID
	audio.IsFinal = false
	if includeTranscript {
		audio.DeltaText = text
		audio.TimedTranscript = []TimedString{{Text: text, StartTime: w.audioCursor}}
	}
	w.segmentPending = audio
}

func (w *streamAdapterWrapper) flushSegmentPending(isFinal bool) {
	if w.segmentPending == nil {
		if isFinal {
			w.sendFinalMarker(w.segmentID)
		}
		return
	}
	audio := cloneSynthesizedAudio(w.segmentPending)
	audio.IsFinal = isFinal
	w.segmentPending = nil
	w.observeSegmentAudio(audio, audio.DeltaText)
	if isFinal {
		w.emitSegmentMetrics(audio)
	}
	w.emitAudio(audio)
}

func (w *streamAdapterWrapper) sendFinalMarker(segmentID string) {
	if _, ok := w.metrics[segmentID]; !ok {
		return
	}
	sampleRate := uint32(w.adapter.SampleRate())
	numChannels := uint32(w.adapter.NumChannels())
	if sampleRate == 0 {
		sampleRate = 24000
	}
	if numChannels == 0 {
		numChannels = 1
	}
	samples := sampleRate * finalTailMillis / 1000
	if samples == 0 {
		samples = 1
	}
	frame := &model.AudioFrame{
		Data:              make([]byte, samples*numChannels*2),
		SampleRate:        sampleRate,
		NumChannels:       numChannels,
		SamplesPerChannel: samples,
	}
	audio := &SynthesizedAudio{
		Frame:     frame,
		RequestID: w.requestID,
		SegmentID: segmentID,
		IsFinal:   true,
	}
	w.emitSegmentMetrics(audio)
	w.emitAudio(audio)
}

func (w *streamAdapterWrapper) sendSynthesizedAudio(audio *SynthesizedAudio, text string, segmentID string, isFinal bool, includeTranscript bool) {
	audio = cloneSynthesizedAudio(audio)
	audio.SegmentID = segmentID
	audio.RequestID = w.requestID
	audio.IsFinal = isFinal
	if includeTranscript {
		audio.DeltaText = text
		audio.TimedTranscript = []TimedString{{Text: text, StartTime: w.audioCursor}}
	}
	w.observeSegmentAudio(audio, text)
	if isFinal {
		w.emitSegmentMetrics(audio)
	}
	w.emitAudio(audio)
}

func (w *streamAdapterWrapper) markSegmentStart(segmentID string) {
	if _, ok := w.metrics[segmentID]; !ok {
		w.metrics[segmentID] = &streamAdapterSegmentMetrics{startedAt: time.Now()}
	}
}

func (w *streamAdapterWrapper) observeSegmentAudio(audio *SynthesizedAudio, text string) {
	if audio == nil || audio.Frame == nil {
		return
	}
	key := audio.SegmentID
	metrics := w.metrics[key]
	if metrics == nil {
		metrics = &streamAdapterSegmentMetrics{startedAt: time.Now()}
		w.metrics[key] = metrics
	}
	if metrics.text == "" && text != "" {
		metrics.text = text
	}
	if !metrics.ttfbSet {
		metrics.ttfb = time.Since(metrics.startedAt).Seconds()
		metrics.ttfbSet = true
	}
	duration := audioFrameDurationSeconds(audio.Frame)
	metrics.audioDur += duration
	w.audioCursor += duration
}

func (w *streamAdapterWrapper) emitSegmentMetrics(audio *SynthesizedAudio) {
	if audio == nil {
		return
	}
	key := audio.SegmentID
	metrics := w.metrics[key]
	if metrics == nil {
		return
	}
	delete(w.metrics, key)

	if w.adapter.innerSelfReports() {
		return
	}

	ttfb := -1.0
	if metrics.ttfbSet {
		ttfb = metrics.ttfb
	}
	w.adapter.EmitMetricsCollected(&telemetry.TTSMetrics{
		Label:           w.adapter.Label(),
		RequestID:       audio.RequestID,
		SegmentID:       audio.SegmentID,
		Timestamp:       time.Now(),
		TTFB:            ttfb,
		Duration:        time.Since(metrics.startedAt).Seconds(),
		AudioDuration:   metrics.audioDur,
		CharactersCount: len(metrics.text),
		Streamed:        true,
		Metadata: &telemetry.Metadata{
			ModelName:     w.adapter.Model(),
			ModelProvider: w.adapter.Provider(),
		},
	})
}

func newRetainFormatSentenceStream(language string) tokenize.SentenceStream {
	return tokenize.NewBufferedTokenStream(func(s string) []string {
		res := tokenize.SplitSentences(s, 20, true)
		tokens := make([]string, len(res))
		for i, r := range res {
			tokens[i] = r.Token
		}
		return tokens
	}, 20, 10)
}

func (w *streamAdapterWrapper) sendErr(err error) {
	emitTTSError(w.adapter, err, false)
	select {
	case w.errCh <- err:
	default:
	}
}

func (w *streamAdapterWrapper) setActiveStream(stream ChunkedStream) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.active = stream
}

func (w *streamAdapterWrapper) clearActiveStream(stream ChunkedStream) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active == stream {
		w.active = nil
	}
}

func (w *streamAdapterWrapper) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

func (w *streamAdapterWrapper) PushText(text string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	if w.inputDone {
		return nil
	}
	if text == "" {
		return nil
	}
	w.started = true
	select {
	case w.inputCh <- streamAdapterInput{text: text}:
	case <-w.ctx.Done():
	}
	return nil
}

func (w *streamAdapterWrapper) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	if w.inputDone {
		return nil
	}
	select {
	case w.inputCh <- streamAdapterInput{flush: true}:
	case <-w.ctx.Done():
	}
	return nil
}

func (w *streamAdapterWrapper) EndInput() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	if w.inputDone {
		return nil
	}
	w.inputDone = true
	close(w.inputCh)
	return nil
}

func (w *streamAdapterWrapper) Close() error {
	w.cancel()
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	active := w.active
	if !w.inputDone {
		w.inputDone = true
		close(w.inputCh)
	}
	w.mu.Unlock()
	w.markDone(nil)
	var err error
	if active != nil {
		err = active.Close()
	}
	<-w.doneCh
	return err
}

func (w *streamAdapterWrapper) Next() (*SynthesizedAudio, error) {
	ev, ok := <-w.eventCh
	if ok {
		return ev, nil
	}
	select {
	case err := <-w.errCh:
		if err != nil {
			return nil, err
		}
	default:
	}
	return nil, io.EOF
}

func (w *streamAdapterWrapper) Done() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.done
}

func (w *streamAdapterWrapper) Exception() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.exception
}

func (w *streamAdapterWrapper) markDone(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.done = true
	if err != nil && !errors.Is(err, io.EOF) {
		w.exception = err
	}
}
