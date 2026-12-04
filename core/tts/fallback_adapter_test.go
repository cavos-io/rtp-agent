package tts

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cavos-io/rtp-agent/core/audio/model"
	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/library/telemetry"
)

func TestFallbackAdapterAggregatesProviderMetadata(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{label: "low", sampleRate: 16000, numChannels: 1, capabilities: TTSCapabilities{}},
		&metadataTTS{label: "high", sampleRate: 24000, numChannels: 1, capabilities: TTSCapabilities{Streaming: true}},
	})

	if got := adapter.SampleRate(); got != 24000 {
		t.Fatalf("SampleRate = %d, want max provider sample rate", got)
	}
	if got := adapter.NumChannels(); got != 1 {
		t.Fatalf("NumChannels = %d, want provider channel count", got)
	}
	if !adapter.Capabilities().Streaming {
		t.Fatal("Capabilities().Streaming = false, want true when any provider streams")
	}
}

func TestFallbackAdapterRequiresAtLeastOneTTS(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("NewFallbackAdapter() did not panic, want empty TTS list rejection")
		}
		if got, want := r, "at least one TTS instance must be provided."; got != want {
			t.Fatalf("NewFallbackAdapter() panic = %q, want %q", got, want)
		}
	}()

	_ = NewFallbackAdapter(nil)
}

func TestFallbackAdapterReportsModelProvider(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1},
	})

	if got := adapter.Label(); got != "tts.FallbackAdapter" {
		t.Fatalf("Label = %q, want adapter label", got)
	}
	if got := adapter.Model(); got != "unknown" {
		t.Fatalf("Model = %q, want primary metadata default unknown", got)
	}
	if got := adapter.Provider(); got != "unknown" {
		t.Fatalf("Provider = %q, want primary metadata default unknown", got)
	}
}

func TestFallbackAdapterPrewarmsPrimaryProviderOnly(t *testing.T) {
	primary := &metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1}
	secondary := &metadataTTS{label: "secondary", sampleRate: 24000, numChannels: 1}
	adapter := NewFallbackAdapter([]TTS{primary, secondary})

	adapter.Prewarm()

	if primary.prewarmCalls != 1 {
		t.Fatalf("primary prewarm calls = %d, want 1", primary.prewarmCalls)
	}
	if secondary.prewarmCalls != 0 {
		t.Fatalf("secondary prewarm calls = %d, want 0", secondary.prewarmCalls)
	}
}

func TestFallbackAdapterClosePreservesProviderOwnership(t *testing.T) {
	primary := &metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1}
	secondary := &metadataTTS{label: "secondary", sampleRate: 24000, numChannels: 1}
	adapter := NewFallbackAdapter([]TTS{primary, secondary})

	if err := adapter.Close(); err != nil {
		t.Fatalf("Close error = %v", err)
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("second Close error = %v", err)
	}
	if primary.closed {
		t.Fatal("Close closed primary provider, want fallback adapter to preserve provider ownership")
	}
	if secondary.closed {
		t.Fatal("Close closed secondary provider, want fallback adapter to preserve provider ownership")
	}
}

func TestFallbackAdapterCloseCancelsChunkedRecovery(t *testing.T) {
	provider := &contextAwareRecoveryTTS{
		metadataTTS: metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1},
		started:     make(chan struct{}, 1),
		cancelled:   make(chan struct{}, 1),
		release:     make(chan struct{}),
	}
	adapter := NewFallbackAdapter([]TTS{provider})

	adapter.tryRecoverChunked(0, "hello")
	receiveSignal(t, provider.started, "chunked recovery start")

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- adapter.Close()
	}()

	receiveSignal(t, provider.cancelled, "chunked recovery cancellation")

	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before recovery exited: %v", err)
	default:
	}

	close(provider.release)
	if err := receiveCloseResult(t, closeDone); err != nil {
		t.Fatalf("Close error = %v", err)
	}
}

func TestFallbackSynthesizeStreamIgnoresInputAfterCloseLikeReference(t *testing.T) {
	providerStream := &metadataSynthesizeStream{}
	adapter := NewFallbackAdapter([]TTS{&metadataTTS{
		label:        "primary",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream:       providerStream,
	}})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream error = %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close error = %v", err)
	}

	if err := stream.PushText("late"); err != nil {
		t.Fatalf("PushText after close error = %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush after close error = %v", err)
	}
	ending, ok := stream.(inputEndingSynthesizeStream)
	if !ok {
		t.Fatal("fallback synthesize stream does not implement EndInput")
	}
	if err := ending.EndInput(); err != nil {
		t.Fatalf("EndInput after close error = %v", err)
	}
	if got := providerStream.calls; len(got) != 0 {
		t.Fatalf("provider stream calls after close = %#v, want none", got)
	}
}

func TestFallbackChunkedStreamNextAfterCloseReturnsEOF(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{&metadataTTS{
		label:       "primary",
		sampleRate:  24000,
		numChannels: 1,
		chunked:     &metadataChunkedStream{},
	}})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize error = %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close error = %v", err)
	}

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next after Close audio = %#v, want nil", audio)
	}
	if !errors.Is(err, io.EOF) {
		t.Fatalf("Next after Close error = %v, want EOF", err)
	}
}

func TestFallbackSynthesizeStreamNextAfterCloseReturnsEOF(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{&metadataTTS{
		label:        "primary",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream:       &metadataSynthesizeStream{},
	}})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream error = %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close error = %v", err)
	}

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next after Close audio = %#v, want nil", audio)
	}
	if !errors.Is(err, io.EOF) {
		t.Fatalf("Next after Close error = %v, want EOF", err)
	}
}

func TestFallbackAdapterEmitsAvailabilityChanges(t *testing.T) {
	streamErr := errors.New("primary unavailable")
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  24000,
		numChannels: 1,
		chunkedStreams: []ChunkedStream{
			&metadataChunkedStream{err: streamErr},
			&metadataChunkedStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{Data: []byte("primary recovery probe")},
			}}},
		},
	}
	fallback := &metadataTTS{
		label:       "fallback",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{events: []*SynthesizedAudio{{
			Frame: &model.AudioFrame{Data: []byte("fallback")},
		}}},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		DisableRetries: true,
	})
	changes := make(chan AvailabilityChangedEvent, 2)
	adapter.OnAvailabilityChanged(func(event AvailabilityChangedEvent) {
		changes <- event
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "fallback" {
		t.Fatalf("audio data = %q, want fallback", got)
	}

	unavailable := receiveTTSAvailabilityChange(t, changes)
	if unavailable.TTS != primary {
		t.Fatalf("unavailable TTS = %v, want primary", unavailable.TTS.Label())
	}
	if unavailable.Available {
		t.Fatal("unavailable event Available = true, want false")
	}

	available := receiveTTSAvailabilityChange(t, changes)
	if available.TTS != primary {
		t.Fatalf("available TTS = %v, want primary", available.TTS.Label())
	}
	if !available.Available {
		t.Fatal("available event Available = false, want true")
	}
}

func TestFallbackAdapterAvailabilityHandlerPanicDoesNotBlockOtherHandlers(t *testing.T) {
	streamErr := errors.New("primary unavailable")
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  24000,
		numChannels: 1,
		chunked:     &metadataChunkedStream{err: streamErr},
	}
	fallback := &metadataTTS{
		label:       "fallback",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{events: []*SynthesizedAudio{{
			Frame: &model.AudioFrame{Data: []byte("fallback")},
		}}},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		DisableRetries: true,
	})
	changes := make(chan AvailabilityChangedEvent, 1)
	adapter.OnAvailabilityChanged(func(AvailabilityChangedEvent) {
		panic("availability handler failed")
	})
	adapter.OnAvailabilityChanged(func(event AvailabilityChangedEvent) {
		changes <- event
	})

	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Fatalf("availability handler panic escaped: %v", recovered)
			}
		}()

		stream, err := adapter.Synthesize(context.Background(), "hello")
		if err != nil {
			t.Fatalf("Synthesize returned error: %v", err)
		}
		defer stream.Close()

		audio, err := stream.Next()
		if err != nil {
			t.Fatalf("Next returned error: %v", err)
		}
		if got := string(audio.Frame.Data); got != "fallback" {
			t.Fatalf("audio data = %q, want fallback", got)
		}
	}()

	unavailable := receiveTTSAvailabilityChange(t, changes)
	if unavailable.TTS != primary {
		t.Fatalf("unavailable TTS = %v, want primary", unavailable.TTS.Label())
	}
	if unavailable.Available {
		t.Fatal("unavailable event Available = true, want false")
	}
}

func TestFallbackAdapterCanUnsubscribeAvailabilityChanges(t *testing.T) {
	streamErr := errors.New("primary unavailable")
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  24000,
		numChannels: 1,
		chunked:     &metadataChunkedStream{err: streamErr},
	}
	fallback := &metadataTTS{
		label:       "fallback",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{events: []*SynthesizedAudio{{
			Frame: &model.AudioFrame{Data: []byte("fallback")},
		}}},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		DisableRetries: true,
	})
	changes := make(chan AvailabilityChangedEvent, 2)
	unsubscribe := adapter.OnAvailabilityChanged(func(event AvailabilityChangedEvent) {
		changes <- event
	})
	unsubscribe()

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	if _, err := stream.Next(); err != nil {
		t.Fatalf("Next returned error: %v", err)
	}

	select {
	case event := <-changes:
		t.Fatalf("received availability change after unsubscribe: %#v", event)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestFallbackAdapterForwardsMetricsCollected(t *testing.T) {
	primary := &metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1}
	secondary := &metadataTTS{label: "secondary", sampleRate: 24000, numChannels: 1}
	adapter := NewFallbackAdapter([]TTS{primary, secondary})
	metricsCh := make(chan string, 2)

	unsubscribe := adapter.OnMetricsCollected(func(metrics *telemetry.TTSMetrics) {
		metricsCh <- metrics.RequestID
	})
	defer unsubscribe()

	primary.EmitMetricsCollected(&telemetry.TTSMetrics{RequestID: "primary-req"})
	secondary.EmitMetricsCollected(&telemetry.TTSMetrics{RequestID: "secondary-req"})

	first := receiveTTSMetricRequestID(t, metricsCh)
	second := receiveTTSMetricRequestID(t, metricsCh)
	if strings.Join([]string{first, second}, ",") != "primary-req,secondary-req" {
		t.Fatalf("metric request IDs = %q, %q; want primary then secondary", first, second)
	}
}

func TestFallbackAdapterCanUnsubscribeMetricsCollected(t *testing.T) {
	primary := &metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1}
	adapter := NewFallbackAdapter([]TTS{primary})
	metricsCh := make(chan string, 1)
	unsubscribe := adapter.OnMetricsCollected(func(metrics *telemetry.TTSMetrics) {
		metricsCh <- metrics.RequestID
	})
	unsubscribe()
	unsubscribe()

	primary.EmitMetricsCollected(&telemetry.TTSMetrics{RequestID: "primary-req"})
	adapter.EmitMetricsCollected(&telemetry.TTSMetrics{RequestID: "adapter-req"})

	select {
	case requestID := <-metricsCh:
		t.Fatalf("received metrics after unsubscribe: %q", requestID)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestFallbackAdapterCloseUnsubscribesProviderMetrics(t *testing.T) {
	primary := &metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1}
	adapter := NewFallbackAdapter([]TTS{primary})
	metricsCh := make(chan string, 2)

	unsubscribe := adapter.OnMetricsCollected(func(metrics *telemetry.TTSMetrics) {
		metricsCh <- metrics.RequestID
	})
	defer unsubscribe()

	primary.EmitMetricsCollected(&telemetry.TTSMetrics{RequestID: "before"})
	if got := receiveTTSMetricRequestID(t, metricsCh); got != "before" {
		t.Fatalf("metric before Close = %q, want before", got)
	}

	if err := adapter.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	primary.EmitMetricsCollected(&telemetry.TTSMetrics{RequestID: "after"})
	adapter.EmitMetricsCollected(&telemetry.TTSMetrics{RequestID: "local"})

	if got := receiveTTSMetricRequestID(t, metricsCh); got != "local" {
		t.Fatalf("metric after Close = %q, want adapter-local metric only", got)
	}
	select {
	case requestID := <-metricsCh:
		t.Fatalf("received provider metric after Close(): %q", requestID)
	default:
	}
}

func TestFallbackAdapterEmitsChunkedMetricsAfterFinalAudio(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunked: &metadataChunkedStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{Data: []byte{1, 0, 2, 0}, SampleRate: 24000, NumChannels: 1, SamplesPerChannel: 2},
			}}},
		},
	})
	metricsCh := make(chan *telemetry.TTSMetrics, 1)
	adapter.OnMetricsCollected(func(metrics *telemetry.TTSMetrics) {
		if !metrics.Streamed {
			metricsCh <- metrics
		}
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if !audio.IsFinal {
		t.Fatal("audio IsFinal = false, want final")
	}

	select {
	case got := <-metricsCh:
		if got.Label != adapter.Label() {
			t.Fatalf("metrics Label = %q, want %q", got.Label, adapter.Label())
		}
		if got.RequestID != audio.RequestID {
			t.Fatalf("metrics RequestID = %q, want %q", got.RequestID, audio.RequestID)
		}
		if got.CharactersCount != len("hello") {
			t.Fatalf("metrics CharactersCount = %d, want %d", got.CharactersCount, len("hello"))
		}
		if got.AudioDuration <= 0 {
			t.Fatalf("metrics AudioDuration = %f, want > 0", got.AudioDuration)
		}
		if got.Metadata == nil || got.Metadata.ModelName != "unknown" || got.Metadata.ModelProvider != "unknown" {
			t.Fatalf("metrics Metadata = %#v, want fallback metadata", got.Metadata)
		}
	default:
		t.Fatal("fallback adapter did not emit chunked metrics")
	}
}

func TestFallbackAdapterEmitsStreamedMetricsAfterFinalAudio(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream: &metadataSynthesizeStream{events: []*SynthesizedAudio{{
				Frame:   &model.AudioFrame{Data: []byte{1, 0, 2, 0}, SampleRate: 24000, NumChannels: 1, SamplesPerChannel: 2},
				IsFinal: true,
			}}},
		},
	})
	metricsCh := make(chan *telemetry.TTSMetrics, 1)
	adapter.OnMetricsCollected(func(metrics *telemetry.TTSMetrics) {
		if metrics.Streamed {
			metricsCh <- metrics
		}
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	if err := EndSynthesizeStreamInput(stream); err != nil {
		t.Fatalf("EndSynthesizeStreamInput returned error: %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if !audio.IsFinal {
		t.Fatal("audio IsFinal = false, want final")
	}

	select {
	case got := <-metricsCh:
		if got.Label != adapter.Label() {
			t.Fatalf("metrics Label = %q, want %q", got.Label, adapter.Label())
		}
		if got.RequestID != audio.RequestID {
			t.Fatalf("metrics RequestID = %q, want %q", got.RequestID, audio.RequestID)
		}
		if got.SegmentID != audio.SegmentID {
			t.Fatalf("metrics SegmentID = %q, want %q", got.SegmentID, audio.SegmentID)
		}
		if got.CharactersCount != len("hello") {
			t.Fatalf("metrics CharactersCount = %d, want %d", got.CharactersCount, len("hello"))
		}
		if got.AudioDuration <= 0 {
			t.Fatalf("metrics AudioDuration = %f, want > 0", got.AudioDuration)
		}
	default:
		t.Fatal("fallback adapter did not emit streamed metrics")
	}
}

func TestFallbackAdapterDoesNotForwardProviderErrorEvents(t *testing.T) {
	primary := &metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1}
	secondary := &metadataTTS{label: "secondary", sampleRate: 24000, numChannels: 1}
	adapter := NewFallbackAdapter([]TTS{primary, secondary})
	errCh := make(chan string, 3)

	unsubscribe := adapter.OnError(func(err TTSError) {
		errCh <- err.Label
	})
	defer unsubscribe()

	primary.EmitError(TTSError{Label: "primary", Err: errors.New("primary failed")})
	secondary.EmitError(TTSError{Label: "secondary", Err: errors.New("secondary failed")})
	adapter.EmitError(TTSError{Label: "adapter", Err: errors.New("adapter failed")})

	select {
	case label := <-errCh:
		if label != "adapter" {
			t.Fatalf("error label = %q, want adapter-local error only", label)
		}
	default:
		t.Fatal("error handler was not called")
	}
	select {
	case label := <-errCh:
		t.Fatalf("unexpected forwarded provider error label %q", label)
	default:
	}

	primary.EmitError(TTSError{Label: "primary-after", Err: errors.New("primary failed again")})
	secondary.EmitError(TTSError{Label: "secondary-after", Err: errors.New("secondary failed again")})

	select {
	case label := <-errCh:
		t.Fatalf("unexpected late forwarded provider error label %q", label)
	default:
	}
}

func TestFallbackAdapterCanUnsubscribeErrorEvents(t *testing.T) {
	primary := &metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1}
	adapter := NewFallbackAdapter([]TTS{primary})
	errCh := make(chan string, 1)
	unsubscribe := adapter.OnError(func(err TTSError) {
		errCh <- err.Label
	})
	unsubscribe()
	unsubscribe()

	primary.EmitError(TTSError{Label: "primary", Err: errors.New("primary failed")})

	select {
	case label := <-errCh:
		t.Fatalf("received error after unsubscribe: %q", label)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestFallbackAdapterEmitsErrorOnChunkedFailure(t *testing.T) {
	providerErr := errors.New("provider failed")
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1, chunked: &metadataChunkedStream{err: providerErr}},
	})
	errCh := make(chan TTSError, 4)
	adapter.OnError(func(err TTSError) {
		errCh <- err
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want terminal fallback error")
	}
	wantErr := err

	got := receiveTerminalTTSError(t, errCh)
	if got.Type != TTSErrorType {
		t.Fatalf("error Type = %q, want %q", got.Type, TTSErrorType)
	}
	if got.Label != adapter.Label() {
		t.Fatalf("error Label = %q, want %q", got.Label, adapter.Label())
	}
	if !errors.Is(got.Err, wantErr) {
		t.Fatalf("emitted error = %v, want %v", got.Err, wantErr)
	}
}

func TestFallbackChunkedStreamReportsNoAudioForAPIStatus499BeforeAudio(t *testing.T) {
	fallback := &metadataTTS{
		label:       "fallback",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{events: []*SynthesizedAudio{
			{Frame: &model.AudioFrame{Data: []byte("fallback")}},
		}},
	}
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunked:     &metadataChunkedStream{err: llm.NewAPIStatusError("client closed", 499, "req_499", nil)},
		},
		fallback,
	})
	errCh := make(chan TTSError, 1)
	adapter.OnError(func(err TTSError) {
		errCh <- err
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next audio = %#v, want nil when provider returned client closed", audio)
	}
	if err == nil {
		t.Fatal("Next error = nil, want no-audio APIError for APIStatusError 499 before audio")
	}
	var apiErr *llm.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("Next error = %T %v, want APIError", err, err)
	}
	if !strings.Contains(err.Error(), "no audio frames were pushed") {
		t.Fatalf("Next error = %q, want no-audio message", err)
	}
	if fallback.synthesizeCalls != 0 {
		t.Fatal("fallback TTS was called for client-closed status, want terminal no-audio error")
	}
	select {
	case got := <-errCh:
		if got.Label != adapter.Label() {
			t.Fatalf("error label = %q, want %q", got.Label, adapter.Label())
		}
		if !errors.Is(got.Err, err) {
			t.Fatalf("emitted error = %v, want %v", got.Err, err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timed out waiting for no-audio TTS error")
	}
}

func TestFallbackChunkedStreamMarksProviderUnavailableAfterAudioError(t *testing.T) {
	providerErr := errors.New("provider failed after audio")
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{events: []*SynthesizedAudio{
			{Frame: &model.AudioFrame{Data: []byte("primary-a")}},
			{Frame: &model.AudioFrame{Data: []byte("primary-b")}},
		}, err: providerErr},
	}
	fallback := &metadataTTS{
		label:       "fallback",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{events: []*SynthesizedAudio{
			{Frame: &model.AudioFrame{Data: []byte("fallback")}},
		}},
	}
	adapter := NewFallbackAdapter([]TTS{primary, fallback})
	changes := make(chan AvailabilityChangedEvent, 1)
	adapter.OnAvailabilityChanged(func(event AvailabilityChangedEvent) {
		changes <- event
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "primary-a" {
		t.Fatalf("first audio data = %q, want primary-a", got)
	}
	audio, err = stream.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "primary-b" {
		t.Fatalf("second audio data = %q, want primary-b", got)
	}
	if !audio.IsFinal {
		t.Fatal("second audio IsFinal = false, want true")
	}
	audio, err = stream.Next()
	if audio != nil {
		t.Fatalf("third Next audio = %#v, want nil", audio)
	}
	if !errors.Is(err, io.EOF) {
		t.Fatalf("third Next error = %v, want io.EOF", err)
	}
	if fallback.synthesizeCalls != 0 {
		t.Fatal("fallback TTS was called after primary emitted audio")
	}

	unavailable := receiveTTSAvailabilityChange(t, changes)
	if unavailable.TTS != primary {
		t.Fatalf("availability change TTS = %p, want primary %p", unavailable.TTS, primary)
	}
	if unavailable.Available {
		t.Fatal("availability change Available = true, want false")
	}
}

func TestFallbackAdapterEmitsRecoverableErrorOnChunkedRetry(t *testing.T) {
	providerErr := errors.New("retryable provider failure")
	adapter := NewFallbackAdapterWithOptions([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunkedStreams: []ChunkedStream{
				&metadataChunkedStream{err: providerErr},
				&metadataChunkedStream{events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte("retry success")}}}},
			},
		},
	}, FallbackAdapterOptions{MaxRetryPerTTS: 1})
	errCh := make(chan TTSError, 4)
	adapter.OnError(func(err TTSError) {
		errCh <- err
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "retry success" {
		t.Fatalf("audio data = %q, want retry success", got)
	}

	select {
	case got := <-errCh:
		if got.Type != TTSErrorType {
			t.Fatalf("error Type = %q, want %q", got.Type, TTSErrorType)
		}
		if got.Label != adapter.Label() {
			t.Fatalf("error Label = %q, want %q", got.Label, adapter.Label())
		}
		if !errors.Is(got.Err, providerErr) {
			t.Fatalf("emitted error = %v, want %v", got.Err, providerErr)
		}
		if !got.Recoverable {
			t.Fatal("Recoverable = false, want true")
		}
	default:
		t.Fatal("fallback adapter did not emit recoverable chunked TTS error")
	}
}

func TestFallbackChunkedStreamWaitsRetryIntervalBeforeSameTTSRetry(t *testing.T) {
	providerErr := errors.New("retryable provider failure")
	adapter := NewFallbackAdapterWithOptions([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunkedStreams: []ChunkedStream{
				&metadataChunkedStream{err: providerErr},
				&metadataChunkedStream{err: providerErr},
				&metadataChunkedStream{events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte("retry success")}}}},
			},
		},
	}, FallbackAdapterOptions{
		MaxRetryPerTTS: 2,
		RetryInterval:  30 * time.Millisecond,
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	startedAt := time.Now()
	audio, err := stream.Next()
	elapsed := time.Since(startedAt)
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "retry success" {
		t.Fatalf("audio data = %q, want retry success", got)
	}
	if elapsed < 120*time.Millisecond {
		t.Fatalf("Next elapsed = %s, want retry interval delay", elapsed)
	}
}

func TestFallbackChunkedStreamTimesOutBlockedSynthesizeAttempt(t *testing.T) {
	primary := &blockingSynthesizeTTS{
		metadataTTS: metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1},
		started:     make(chan struct{}, 1),
	}
	fallback := &metadataTTS{
		label:       "fallback",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{
			events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte("fallback")}}},
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		DisableRetries: true,
		AttemptTimeout: 20 * time.Millisecond,
	})

	type synthesizeResult struct {
		stream ChunkedStream
		err    error
	}
	done := make(chan synthesizeResult, 1)
	go func() {
		stream, err := adapter.Synthesize(context.Background(), "hello")
		done <- synthesizeResult{stream: stream, err: err}
	}()

	select {
	case <-primary.started:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("primary synthesize was not attempted")
	}

	var result synthesizeResult
	select {
	case result = <-done:
	case <-time.After(150 * time.Millisecond):
		t.Fatal("Synthesize did not return after attempt timeout")
	}
	if result.err != nil {
		t.Fatalf("Synthesize returned error: %v", result.err)
	}
	defer result.stream.Close()

	audio, err := result.stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "fallback" {
		t.Fatalf("audio data = %q, want fallback", got)
	}
}

func TestFallbackAdapterFallsBackFromTypedNilChunkedStream(t *testing.T) {
	var typedNil *metadataChunkedStream
	adapter := NewFallbackAdapterWithOptions([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunkedStreams: []ChunkedStream{
				typedNil,
			},
		},
		&metadataTTS{
			label:       "fallback",
			sampleRate:  24000,
			numChannels: 1,
			chunked: &metadataChunkedStream{events: []*SynthesizedAudio{{Frame: &model.AudioFrame{
				Data: []byte("fallback"),
			}}}},
		},
	}, FallbackAdapterOptions{DisableRetries: true})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "fallback" {
		t.Fatalf("audio data = %q, want fallback", got)
	}
}

func TestFallbackAdapterEmitsErrorOnStreamFailure(t *testing.T) {
	providerErr := errors.New("provider failed")
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream:       &metadataSynthesizeStream{err: providerErr},
		},
	})
	errCh := make(chan TTSError, 4)
	adapter.OnError(func(err TTSError) {
		errCh <- err
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	if err := EndSynthesizeStreamInput(stream); err != nil {
		t.Fatalf("EndSynthesizeStreamInput returned error: %v", err)
	}
	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want terminal fallback error")
	}
	wantErr := err

	got := receiveTerminalTTSError(t, errCh)
	if got.Label != adapter.Label() {
		t.Fatalf("error Label = %q, want %q", got.Label, adapter.Label())
	}
	if !errors.Is(got.Err, wantErr) {
		t.Fatalf("emitted error = %v, want %v", got.Err, wantErr)
	}
}

func TestFallbackSynthesizeStreamReportsNoAudioForAPIStatus499BeforeAudio(t *testing.T) {
	fallback := &metadataTTS{
		label:        "fallback",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream: &metadataSynthesizeStream{events: []*SynthesizedAudio{
			{Frame: &model.AudioFrame{Data: []byte("fallback")}},
		}},
	}
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream:       &metadataSynthesizeStream{err: llm.NewAPIStatusError("client closed", 499, "req_499", nil)},
		},
		fallback,
	})
	errCh := make(chan TTSError, 1)
	adapter.OnError(func(err TTSError) {
		errCh <- err
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	if err := EndSynthesizeStreamInput(stream); err != nil {
		t.Fatalf("EndSynthesizeStreamInput returned error: %v", err)
	}

	audio, err := stream.Next()
	if audio != nil {
		t.Fatalf("Next audio = %#v, want nil when provider returned client closed", audio)
	}
	if err == nil {
		t.Fatal("Next error = nil, want no-audio APIError for APIStatusError 499 before audio")
	}
	var apiErr *llm.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("Next error = %T %v, want APIError", err, err)
	}
	if !strings.Contains(err.Error(), "no audio frames were pushed") {
		t.Fatalf("Next error = %q, want no-audio message", err)
	}
	if fallback.streamCalls != 0 {
		t.Fatal("fallback TTS was called for client-closed status, want terminal no-audio error")
	}
	select {
	case got := <-errCh:
		if got.Label != adapter.Label() {
			t.Fatalf("error label = %q, want %q", got.Label, adapter.Label())
		}
		if !errors.Is(got.Err, err) {
			t.Fatalf("emitted error = %v, want %v", got.Err, err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timed out waiting for no-audio TTS error")
	}
}

func TestFallbackSynthesizeStreamMarksProviderUnavailableAfterAudioError(t *testing.T) {
	providerErr := errors.New("provider failed after audio")
	primary := &metadataTTS{
		label:        "primary",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream: &metadataSynthesizeStream{events: []*SynthesizedAudio{
			{Frame: &model.AudioFrame{Data: []byte("primary-a")}},
			{Frame: &model.AudioFrame{Data: []byte("primary-b")}},
		}, err: providerErr},
	}
	fallback := &metadataTTS{
		label:        "fallback",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream: &metadataSynthesizeStream{events: []*SynthesizedAudio{
			{Frame: &model.AudioFrame{Data: []byte("fallback")}},
		}},
	}
	adapter := NewFallbackAdapter([]TTS{primary, fallback})
	changes := make(chan AvailabilityChangedEvent, 1)
	adapter.OnAvailabilityChanged(func(event AvailabilityChangedEvent) {
		changes <- event
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	if err := EndSynthesizeStreamInput(stream); err != nil {
		t.Fatalf("EndSynthesizeStreamInput returned error: %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "primary-a" {
		t.Fatalf("first audio data = %q, want primary-a", got)
	}
	audio, err = stream.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "primary-b" {
		t.Fatalf("second audio data = %q, want primary-b", got)
	}
	if !audio.IsFinal {
		t.Fatal("second audio IsFinal = false, want true")
	}
	audio, err = stream.Next()
	if audio != nil {
		t.Fatalf("third Next audio = %#v, want nil", audio)
	}
	if !errors.Is(err, io.EOF) {
		t.Fatalf("third Next error = %v, want io.EOF", err)
	}
	if fallback.streamCalls != 0 {
		t.Fatal("fallback TTS was called after primary emitted audio")
	}

	unavailable := receiveTTSAvailabilityChange(t, changes)
	if unavailable.TTS != primary {
		t.Fatalf("availability change TTS = %p, want primary %p", unavailable.TTS, primary)
	}
	if unavailable.Available {
		t.Fatal("availability change Available = true, want false")
	}
}

func TestFallbackAdapterEmitsRecoverableErrorOnStreamRetry(t *testing.T) {
	providerErr := errors.New("retryable stream failure")
	adapter := NewFallbackAdapterWithOptions([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			streams: []SynthesizeStream{
				&metadataSynthesizeStream{err: providerErr},
				&metadataSynthesizeStream{events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte("retry success")}}}},
			},
		},
	}, FallbackAdapterOptions{MaxRetryPerTTS: 1})
	errCh := make(chan TTSError, 4)
	adapter.OnError(func(err TTSError) {
		errCh <- err
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	if err := EndSynthesizeStreamInput(stream); err != nil {
		t.Fatalf("EndSynthesizeStreamInput returned error: %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "retry success" {
		t.Fatalf("audio data = %q, want retry success", got)
	}

	select {
	case got := <-errCh:
		if got.Type != TTSErrorType {
			t.Fatalf("error Type = %q, want %q", got.Type, TTSErrorType)
		}
		if got.Label != adapter.Label() {
			t.Fatalf("error Label = %q, want %q", got.Label, adapter.Label())
		}
		if !errors.Is(got.Err, providerErr) {
			t.Fatalf("emitted error = %v, want %v", got.Err, providerErr)
		}
		if !got.Recoverable {
			t.Fatal("Recoverable = false, want true")
		}
	default:
		t.Fatal("fallback adapter did not emit recoverable streamed TTS error")
	}
}

func TestFallbackAdapterFallsBackFromTypedNilSynthesizeStream(t *testing.T) {
	var typedNil *metadataSynthesizeStream
	adapter := NewFallbackAdapterWithOptions([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			streams: []SynthesizeStream{
				typedNil,
			},
		},
		&metadataTTS{
			label:        "fallback",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream: &metadataSynthesizeStream{events: []*SynthesizedAudio{{Frame: &model.AudioFrame{
				Data: []byte("fallback"),
			}}}},
		},
	}, FallbackAdapterOptions{DisableRetries: true})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	if err := EndSynthesizeStreamInput(stream); err != nil {
		t.Fatalf("EndSynthesizeStreamInput returned error: %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "fallback" {
		t.Fatalf("audio data = %q, want fallback", got)
	}
}

func TestFallbackAdapterErrorUnsubscribeRemovesLocalHandler(t *testing.T) {
	primary := &metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1}
	adapter := NewFallbackAdapter([]TTS{primary})
	errCh := make(chan TTSError, 2)
	unsubscribe := adapter.OnError(func(err TTSError) {
		errCh <- err
	})
	unsubscribe()
	unsubscribe()

	primary.EmitError(TTSError{Label: "primary", Err: errors.New("primary failed")})
	adapter.EmitError(TTSError{Label: "adapter", Err: errors.New("adapter failed")})

	select {
	case got := <-errCh:
		t.Fatalf("received error after unsubscribe: %#v", got)
	default:
	}
}

func TestFallbackAdapterUsesConfiguredSampleRate(t *testing.T) {
	adapter := NewFallbackAdapterWithOptions([]TTS{
		&metadataTTS{label: "low", sampleRate: 16000, numChannels: 1, capabilities: TTSCapabilities{}},
		&metadataTTS{label: "high", sampleRate: 48000, numChannels: 1, capabilities: TTSCapabilities{}},
	}, FallbackAdapterOptions{SampleRate: 24000})

	if got := adapter.SampleRate(); got != 24000 {
		t.Fatalf("SampleRate = %d, want configured sample rate", got)
	}
}

func TestFallbackAdapterKeepsDefaultRetriesWithConfiguredSampleRate(t *testing.T) {
	streamErr := errors.New("primary synthesize failed")
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  16000,
		numChannels: 1,
		chunkedStreams: []ChunkedStream{
			&metadataChunkedStream{err: streamErr},
			&metadataChunkedStream{err: streamErr},
			&metadataChunkedStream{events: []*SynthesizedAudio{{
				Frame: fallbackTestFrame(16000, 1, 2),
			}}},
		},
	}
	fallback := &metadataTTS{
		label:       "fallback",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{events: []*SynthesizedAudio{{
			Frame: fallbackTestFrame(24000, 1, 2),
		}}},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{SampleRate: 24000})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if audio.Frame.SampleRate != 24000 {
		t.Fatalf("SampleRate = %d, want configured sample rate", audio.Frame.SampleRate)
	}
	if primary.synthesizeCalls != 3 {
		t.Fatalf("primary synthesize calls = %d, want 3 with default retries", primary.synthesizeCalls)
	}
	if fallback.synthesizeCalls != 0 {
		t.Fatalf("fallback synthesize calls = %d, want 0", fallback.synthesizeCalls)
	}
}

func TestFallbackAdapterRejectsMixedChannelCounts(t *testing.T) {
	defer func() {
		recovered := recover()
		if recovered == nil {
			t.Fatal("NewFallbackAdapter did not panic")
		}
		message, ok := recovered.(string)
		if !ok {
			t.Fatalf("panic = %T(%v), want string", recovered, recovered)
		}
		if got, want := message, "all TTS must have the same number of channels"; got != want {
			t.Fatalf("panic = %q, want %q", got, want)
		}
	}()

	NewFallbackAdapter([]TTS{
		&metadataTTS{label: "mono", sampleRate: 24000, numChannels: 1},
		&metadataTTS{label: "stereo", sampleRate: 24000, numChannels: 2},
	})
}

func TestFallbackChunkedStreamResamplesProviderAudioToAdapterSampleRate(t *testing.T) {
	adapter := NewFallbackAdapterWithOptions([]TTS{
		&metadataTTS{
			label:       "low",
			sampleRate:  16000,
			numChannels: 1,
			chunked: &metadataChunkedStream{
				events: []*SynthesizedAudio{{Frame: fallbackTestFrame(16000, 1, 2)}},
			},
		},
	}, FallbackAdapterOptions{SampleRate: 32000})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if audio.Frame.SampleRate != 32000 {
		t.Fatalf("SampleRate = %d, want resampled adapter rate", audio.Frame.SampleRate)
	}
	if audio.Frame.SamplesPerChannel != 4 {
		t.Fatalf("SamplesPerChannel = %d, want duration-preserving sample count", audio.Frame.SamplesPerChannel)
	}
	if len(audio.Frame.Data) != 8 {
		t.Fatalf("data bytes = %d, want 16-bit mono data for four samples", len(audio.Frame.Data))
	}
}

func TestFallbackChunkedStreamFallsBackWhenNormalizationFailsBeforeAudio(t *testing.T) {
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  16000,
		numChannels: 1,
		chunkedStreams: []ChunkedStream{
			&metadataChunkedStream{
				events: []*SynthesizedAudio{{Frame: &model.AudioFrame{
					Data:              []byte{1, 2},
					SampleRate:        16000,
					NumChannels:       1,
					SamplesPerChannel: 2,
				}}},
			},
			&metadataChunkedStream{},
		},
	}
	fallback := &metadataTTS{
		label:       "fallback",
		sampleRate:  32000,
		numChannels: 1,
		chunked: &metadataChunkedStream{
			events: []*SynthesizedAudio{{Frame: fallbackTestFrame(32000, 1, 2)}},
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		DisableRetries: true,
		SampleRate:     32000,
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if audio.Frame.SampleRate != 32000 {
		t.Fatalf("SampleRate = %d, want fallback adapter rate", audio.Frame.SampleRate)
	}
	if fallback.synthesizeCalls != 1 {
		t.Fatalf("fallback synthesize calls = %d, want 1", fallback.synthesizeCalls)
	}
	waitForFallbackCondition(t, func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return !adapter.status[0].recovering && primary.synthesizeCalls >= 2
	})
	if primary.synthesizeCalls != 2 {
		t.Fatalf("primary synthesize calls = %d, want initial failure plus recovery probe", primary.synthesizeCalls)
	}
	if adapter.status[0].available {
		t.Fatal("primary availability = true, want false after normalization failure")
	}
}

func TestFallbackChunkedStreamFinishesWhenNormalizationFailsAfterAudio(t *testing.T) {
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  16000,
		numChannels: 1,
		chunked: &metadataChunkedStream{
			events: []*SynthesizedAudio{
				{Frame: fallbackTestFrame(16000, 1, 320)},
				{Frame: &model.AudioFrame{
					Data:              []byte{1, 2},
					SampleRate:        16000,
					NumChannels:       1,
					SamplesPerChannel: 2,
				}},
			},
		},
	}
	fallback := &metadataTTS{
		label:       "fallback",
		sampleRate:  32000,
		numChannels: 1,
		chunked: &metadataChunkedStream{
			events: []*SynthesizedAudio{{Frame: fallbackTestFrame(32000, 1, 2)}},
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		DisableRetries: true,
		SampleRate:     32000,
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	first, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if first.IsFinal {
		t.Fatal("first audio IsFinal = true, want non-final head")
	}
	second, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if !second.IsFinal {
		t.Fatal("second audio IsFinal = false, want final pending tail")
	}
	if _, err = stream.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("third Next error = %v, want io.EOF", err)
	}
	if fallback.synthesizeCalls != 0 {
		t.Fatalf("fallback synthesize calls = %d, want 0 after partial output", fallback.synthesizeCalls)
	}
}

func TestFallbackChunkedStreamSetsStableRequestID(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunked: &metadataChunkedStream{
				events: []*SynthesizedAudio{
					{RequestID: "provider-a", Frame: &model.AudioFrame{Data: []byte{1}}},
					{RequestID: "provider-b", Frame: &model.AudioFrame{Data: []byte{2}}},
				},
			},
		},
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	first, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	second, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if first.RequestID == "" {
		t.Fatal("first RequestID is empty")
	}
	if second.RequestID != first.RequestID {
		t.Fatalf("second RequestID = %q, want stable request id %q", second.RequestID, first.RequestID)
	}
	if first.RequestID == "provider-a" || second.RequestID == "provider-b" {
		t.Fatalf("RequestID forwarded provider ids: first=%q second=%q", first.RequestID, second.RequestID)
	}
}

func TestFallbackChunkedStreamClearsProviderSegmentID(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunked: &metadataChunkedStream{
				events: []*SynthesizedAudio{
					{SegmentID: "provider-a", Frame: &model.AudioFrame{Data: []byte{1}}},
					{SegmentID: "provider-b", Frame: &model.AudioFrame{Data: []byte{2}}},
				},
			},
		},
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	first, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	second, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if first.SegmentID != "" || second.SegmentID != "" {
		t.Fatalf("SegmentID forwarded provider ids: first=%q second=%q", first.SegmentID, second.SegmentID)
	}
}

func TestFallbackChunkedStreamErrorsWhenNonEmptyTextProducesNoAudio(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunked:     &metadataChunkedStream{},
		},
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want no-audio error")
	}
	if !strings.Contains(err.Error(), "no audio frames") {
		t.Fatalf("Next error = %v, want no-audio error", err)
	}
}

func TestFallbackChunkedStreamDoesNotFallbackWhenProviderProducesNoAudio(t *testing.T) {
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  24000,
		numChannels: 1,
		chunked:     &metadataChunkedStream{},
	}
	fallback := &metadataTTS{
		label:       "fallback",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{
			events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte("fallback")}}},
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		DisableRetries: true,
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want no-audio error")
	}
	if !strings.Contains(err.Error(), "no audio frames") {
		t.Fatalf("Next error = %v, want no-audio error", err)
	}
	if primary.synthesizeCalls != 1 {
		t.Fatalf("primary synthesize calls = %d, want 1", primary.synthesizeCalls)
	}
	if fallback.synthesizeCalls != 0 {
		t.Fatalf("fallback synthesize calls = %d, want 0", fallback.synthesizeCalls)
	}
	if !adapter.status[0].available {
		t.Fatal("primary availability = false, want unchanged after no-audio completion")
	}
}

func TestFallbackChunkedStreamReturnsEOFWhenWhitespaceTextProducesNoAudio(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunked:     &metadataChunkedStream{},
		},
	})

	stream, err := adapter.Synthesize(context.Background(), "   ")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	_, err = stream.Next()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("Next error = %v, want io.EOF", err)
	}
}

func TestFallbackSynthesizeStreamResamplesProviderAudioToAdapterSampleRate(t *testing.T) {
	adapter := NewFallbackAdapterWithOptions([]TTS{
		&metadataTTS{
			label:        "low",
			sampleRate:   16000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream: &metadataSynthesizeStream{
				events: []*SynthesizedAudio{{Frame: fallbackTestFrame(16000, 1, 2)}},
			},
		},
	}, FallbackAdapterOptions{SampleRate: 32000})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if audio.Frame.SampleRate != 32000 {
		t.Fatalf("SampleRate = %d, want resampled adapter rate", audio.Frame.SampleRate)
	}
	if audio.Frame.SamplesPerChannel != 4 {
		t.Fatalf("SamplesPerChannel = %d, want duration-preserving sample count", audio.Frame.SamplesPerChannel)
	}
	if len(audio.Frame.Data) != 8 {
		t.Fatalf("data bytes = %d, want 16-bit mono data for four samples", len(audio.Frame.Data))
	}
}

func TestFallbackSynthesizeStreamFallsBackWhenNormalizationFailsBeforeAudio(t *testing.T) {
	primary := &metadataTTS{
		label:        "primary",
		sampleRate:   16000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream: &metadataSynthesizeStream{
			events: []*SynthesizedAudio{{Frame: &model.AudioFrame{
				Data:              []byte{1, 2},
				SampleRate:        16000,
				NumChannels:       1,
				SamplesPerChannel: 2,
			}}},
		},
	}
	fallback := &metadataTTS{
		label:        "fallback",
		sampleRate:   32000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream: &metadataSynthesizeStream{
			events: []*SynthesizedAudio{{Frame: fallbackTestFrame(32000, 1, 2)}},
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		DisableRetries: true,
		SampleRate:     32000,
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if audio.Frame.SampleRate != 32000 {
		t.Fatalf("SampleRate = %d, want fallback adapter rate", audio.Frame.SampleRate)
	}
	adapter.recoveryWG.Wait()
	if primary.streamCalls != 2 {
		t.Fatalf("primary stream calls = %d, want initial failure plus recovery probe", primary.streamCalls)
	}
	if fallback.streamCalls != 1 {
		t.Fatalf("fallback stream calls = %d, want 1", fallback.streamCalls)
	}
	if adapter.status[0].available {
		t.Fatal("primary availability = true, want false after normalization failure")
	}
}

func TestFallbackSynthesizeStreamIgnoresNormalizationErrorAfterAudio(t *testing.T) {
	primary := &metadataTTS{
		label:        "primary",
		sampleRate:   16000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream: &metadataSynthesizeStream{
			events: []*SynthesizedAudio{
				{Frame: fallbackTestFrame(16000, 1, 320)},
				{Frame: &model.AudioFrame{
					Data:              []byte{1, 2},
					SampleRate:        16000,
					NumChannels:       1,
					SamplesPerChannel: 2,
				}},
			},
		},
	}
	fallback := &metadataTTS{
		label:        "fallback",
		sampleRate:   32000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream: &metadataSynthesizeStream{
			events: []*SynthesizedAudio{{Frame: fallbackTestFrame(32000, 1, 2)}},
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		DisableRetries: true,
		SampleRate:     32000,
	})
	errCh := make(chan TTSError, 2)
	adapter.OnError(func(err TTSError) {
		errCh <- err
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}

	first, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if first.IsFinal {
		t.Fatal("first audio IsFinal = true, want non-final head")
	}
	second, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next error = %v, want final tail after partial output", err)
	}
	if !second.IsFinal {
		t.Fatal("second audio IsFinal = false, want final tail after partial output")
	}
	_, err = stream.Next()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("third Next error = %v, want io.EOF after partial output", err)
	}
	if fallback.streamCalls != 0 {
		t.Fatalf("fallback stream calls = %d, want 0 after partial output", fallback.streamCalls)
	}
	if !adapter.status[0].available {
		t.Fatal("primary availability = false, want unchanged after ignored post-output normalization error")
	}
	select {
	case got := <-errCh:
		t.Fatalf("emitted TTS error after partial output: %#v", got)
	default:
	}
}

func TestFallbackSynthesizeStreamSetsStableRequestID(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream: &metadataSynthesizeStream{
				events: []*SynthesizedAudio{
					{RequestID: "provider-a", Frame: &model.AudioFrame{Data: []byte{1}}},
					{RequestID: "provider-b", Frame: &model.AudioFrame{Data: []byte{2}}},
				},
			},
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}

	first, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	second, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if first.RequestID == "" {
		t.Fatal("first RequestID is empty")
	}
	if second.RequestID != first.RequestID {
		t.Fatalf("second RequestID = %q, want stable request id %q", second.RequestID, first.RequestID)
	}
	if first.RequestID == "provider-a" || second.RequestID == "provider-b" {
		t.Fatalf("RequestID forwarded provider ids: first=%q second=%q", first.RequestID, second.RequestID)
	}
}

func TestFallbackSynthesizeStreamSetsStableSegmentID(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream: &metadataSynthesizeStream{
				events: []*SynthesizedAudio{
					{SegmentID: "provider-a", Frame: &model.AudioFrame{Data: []byte{1}}},
					{SegmentID: "provider-b", Frame: &model.AudioFrame{Data: []byte{2}}},
				},
			},
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}

	first, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	second, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if first.SegmentID == "" {
		t.Fatal("first SegmentID is empty")
	}
	if second.SegmentID != first.SegmentID {
		t.Fatalf("second SegmentID = %q, want stable segment id %q", second.SegmentID, first.SegmentID)
	}
	if first.SegmentID == "provider-a" || second.SegmentID == "provider-b" {
		t.Fatalf("SegmentID forwarded provider ids: first=%q second=%q", first.SegmentID, second.SegmentID)
	}
}

func TestFallbackSynthesizeStreamForwardsPushAfterFlush(t *testing.T) {
	providerStream := &metadataSynthesizeStream{
		events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte{1}}}},
	}
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream:       providerStream,
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("first segment"); err != nil {
		t.Fatalf("PushText(first) returned error: %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush(first) returned error: %v", err)
	}
	if _, err := stream.Next(); err != nil {
		t.Fatalf("Next returned error: %v", err)
	}

	if err := stream.PushText("second segment"); err != nil {
		t.Fatalf("PushText(second) returned error: %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush(second) returned error: %v", err)
	}
	time.Sleep(25 * time.Millisecond)

	wantCalls := []string{"push:first segment", "flush", "push:second segment", "flush"}
	if strings.Join(providerStream.calls, ",") != strings.Join(wantCalls, ",") {
		t.Fatalf("provider stream calls = %#v, want %#v", providerStream.calls, wantCalls)
	}
	if stream.(*fallbackSynthesizeStream).inputBuffer[2].text != "second segment" {
		t.Fatalf("input buffer = %#v, want second segment buffered after flush", stream.(*fallbackSynthesizeStream).inputBuffer)
	}
}

func TestFallbackSynthesizeStreamIgnoresEmptyText(t *testing.T) {
	providerStream := &metadataSynthesizeStream{}
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream:       providerStream,
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText(""); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	if len(providerStream.calls) != 0 {
		t.Fatalf("provider stream calls = %#v, want no empty push", providerStream.calls)
	}
	buffer := stream.(*fallbackSynthesizeStream).inputBuffer
	if len(buffer) != 0 {
		t.Fatalf("input buffer = %#v, want no buffered empty text", buffer)
	}
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText(hello) returned error: %v", err)
	}
	waitForSynthesizeStreamCalls(t, providerStream, 1)
	if len(providerStream.calls) != 1 || providerStream.calls[0] != "push:hello" {
		t.Fatalf("provider stream calls = %#v, want later non-empty push", providerStream.calls)
	}
}

func TestFallbackSynthesizeStreamEndsInputWhenSupported(t *testing.T) {
	providerStream := &blockingEndInputSynthesizeStream{
		events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte{1}}}},
		ended:  make(chan struct{}),
	}
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream:       providerStream,
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	ending, ok := stream.(inputEndingSynthesizeStream)
	if !ok {
		t.Fatal("FallbackAdapter stream does not implement EndInput")
	}
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	if err := ending.EndInput(); err != nil {
		t.Fatalf("EndInput returned error: %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if audio.Frame == nil {
		t.Fatal("audio frame is nil")
	}
	wantCalls := []string{"push:hello", "end_input"}
	if strings.Join(providerStream.calls, ",") != strings.Join(wantCalls, ",") {
		t.Fatalf("provider stream calls = %#v, want %#v", providerStream.calls, wantCalls)
	}
}

func TestFallbackStreamsDoNotMutateProviderAudioMetadata(t *testing.T) {
	chunkedAudio := &SynthesizedAudio{RequestID: "chunked-provider", Frame: &model.AudioFrame{Data: []byte{1}}}
	chunkedAdapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "chunked",
			sampleRate:  24000,
			numChannels: 1,
			chunked:     &metadataChunkedStream{events: []*SynthesizedAudio{chunkedAudio}},
		},
	})
	chunked, err := chunkedAdapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer chunked.Close()
	gotChunked, err := chunked.Next()
	if err != nil {
		t.Fatalf("chunked Next returned error: %v", err)
	}
	if gotChunked == chunkedAudio {
		t.Fatal("chunked returned provider audio pointer, want wrapper-owned event")
	}
	if gotChunked.RequestID == "" || gotChunked.RequestID == chunkedAudio.RequestID {
		t.Fatalf("chunked RequestID = %q, want wrapper request id", gotChunked.RequestID)
	}
	if chunkedAudio.RequestID != "chunked-provider" {
		t.Fatalf("chunked provider RequestID = %q, want unchanged", chunkedAudio.RequestID)
	}

	streamAudio := &SynthesizedAudio{RequestID: "stream-provider", Frame: &model.AudioFrame{Data: []byte{2}}}
	streamAdapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "stream",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream:       &metadataSynthesizeStream{events: []*SynthesizedAudio{streamAudio}},
		},
	})
	stream, err := streamAdapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	gotStream, err := stream.Next()
	if err != nil {
		t.Fatalf("stream Next returned error: %v", err)
	}
	if gotStream == streamAudio {
		t.Fatal("stream returned provider audio pointer, want wrapper-owned event")
	}
	if gotStream.RequestID == "" || gotStream.RequestID == streamAudio.RequestID {
		t.Fatalf("stream RequestID = %q, want wrapper request id", gotStream.RequestID)
	}
	if streamAudio.RequestID != "stream-provider" {
		t.Fatalf("stream provider RequestID = %q, want unchanged", streamAudio.RequestID)
	}
}

func TestFallbackStreamsPreserveTimedTranscript(t *testing.T) {
	timed := []TimedString{{Text: "hello", StartTime: 0.25, EndTime: 0.5}}
	chunkedAdapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "chunked",
			sampleRate:  24000,
			numChannels: 1,
			chunked: &metadataChunkedStream{events: []*SynthesizedAudio{{
				Frame:           &model.AudioFrame{Data: []byte{1}},
				TimedTranscript: timed,
			}}},
		},
	})
	chunked, err := chunkedAdapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer chunked.Close()
	gotChunked, err := chunked.Next()
	if err != nil {
		t.Fatalf("chunked Next returned error: %v", err)
	}
	if len(gotChunked.TimedTranscript) != 1 || gotChunked.TimedTranscript[0] != timed[0] {
		t.Fatalf("chunked TimedTranscript = %#v, want provider transcript", gotChunked.TimedTranscript)
	}

	streamAdapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "stream",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream: &metadataSynthesizeStream{events: []*SynthesizedAudio{{
				Frame:           &model.AudioFrame{Data: []byte{2}},
				TimedTranscript: timed,
			}}},
		},
	})
	stream, err := streamAdapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	gotStream, err := stream.Next()
	if err != nil {
		t.Fatalf("stream Next returned error: %v", err)
	}
	if len(gotStream.TimedTranscript) != 1 || gotStream.TimedTranscript[0] != timed[0] {
		t.Fatalf("stream TimedTranscript = %#v, want provider transcript", gotStream.TimedTranscript)
	}
}

func TestFallbackChunkedStreamDoesNotDuplicateTimedTranscriptOnFinalTail(t *testing.T) {
	timed := []TimedString{{Text: "hello", StartTime: 0.25, EndTime: 0.5}}
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "chunked",
			sampleRate:  24000,
			numChannels: 1,
			chunked: &metadataChunkedStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{
					Data:              make([]byte, 960),
					SampleRate:        24000,
					NumChannels:       1,
					SamplesPerChannel: 480,
				},
				TimedTranscript: timed,
			}}},
		},
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	first, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if len(first.TimedTranscript) != 1 || first.TimedTranscript[0] != timed[0] {
		t.Fatalf("first TimedTranscript = %#v, want provider transcript", first.TimedTranscript)
	}
	second, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if len(second.TimedTranscript) != 0 {
		t.Fatalf("second TimedTranscript = %#v, want no duplicate transcript on final tail", second.TimedTranscript)
	}
}

func TestFallbackSynthesizeStreamErrorsWhenNonEmptyTextProducesNoAudio(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream:       &metadataSynthesizeStream{},
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}

	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want no-audio error")
	}
	if !strings.Contains(err.Error(), "no audio frames") {
		t.Fatalf("Next error = %v, want no-audio error", err)
	}
}

func TestFallbackSynthesizeStreamReturnsEOFWhenWhitespaceTextProducesNoAudio(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream:       &metadataSynthesizeStream{},
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("   "); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}

	_, err = stream.Next()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("Next error = %v, want io.EOF", err)
	}
}

func TestFallbackChunkedStreamReturnsEOFWhenProviderCompletes(t *testing.T) {
	firstStream := &metadataChunkedStream{
		events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte{1}}}},
	}
	second := &metadataTTS{
		label:       "second",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{
			events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte{2}}}},
		},
	}
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "first",
			sampleRate:  24000,
			numChannels: 1,
			chunked:     firstStream,
		},
		second,
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if string(audio.Frame.Data) != "\x01" {
		t.Fatalf("audio data = %v, want first provider audio", audio.Frame.Data)
	}

	_, err = stream.Next()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("second Next error = %v, want io.EOF", err)
	}
	if second.synthesizeCalls != 0 {
		t.Fatalf("fallback synthesize calls = %d, want 0", second.synthesizeCalls)
	}
	if !firstStream.closed {
		t.Fatal("provider chunked stream closed = false, want true after EOF")
	}
}

func TestFallbackChunkedStreamMarksLastFrameFinal(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunked: &metadataChunkedStream{
				events: []*SynthesizedAudio{
					{Frame: &model.AudioFrame{Data: []byte{1}}},
					{Frame: &model.AudioFrame{Data: []byte{2}}},
				},
			},
		},
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	first, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if first.IsFinal {
		t.Fatal("first audio IsFinal = true, want false")
	}
	second, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if !second.IsFinal {
		t.Fatal("second audio IsFinal = false, want true")
	}
}

func TestFallbackChunkedStreamEmitsLongFrameHeadBeforeProviderEOF(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunked:     newOneFrameThenBlockingChunkedStream(fallbackTestFrame(24000, 1, 24000)),
		},
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	audio, err := nextChunkedAudioWithTimeout(stream)
	if err != nil {
		t.Fatalf("Next error = %v", err)
	}
	if audio.IsFinal {
		t.Fatal("first audio IsFinal = true, want non-final head before provider EOF")
	}
	if got, want := audio.Frame.SamplesPerChannel, uint32(23760); got != want {
		t.Fatalf("head SamplesPerChannel = %d, want %d", got, want)
	}
}

func TestFallbackChunkedStreamClearsProviderFinalBeforeLastFrame(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunked: &metadataChunkedStream{
				events: []*SynthesizedAudio{
					{IsFinal: true, Frame: &model.AudioFrame{Data: []byte{1}}},
					{Frame: &model.AudioFrame{Data: []byte{2}}},
				},
			},
		},
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	first, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if first.IsFinal {
		t.Fatal("first audio IsFinal = true, want fallback wrapper to clear provider final before last frame")
	}
	second, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if !second.IsFinal {
		t.Fatal("second audio IsFinal = false, want wrapper-owned final marker")
	}
}

func TestFallbackChunkedStreamDoesNotFallbackAfterAudio(t *testing.T) {
	streamErr := errors.New("stream failed after audio")
	second := &metadataTTS{
		label:       "second",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{
			events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte{2}}}},
		},
	}
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "first",
			sampleRate:  24000,
			numChannels: 1,
			chunked: &metadataChunkedStream{
				events: []*SynthesizedAudio{{Frame: fallbackTestFrame(24000, 1, 24000)}},
				err:    streamErr,
			},
		},
		second,
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	if _, err := stream.Next(); err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	secondAudio, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if !secondAudio.IsFinal {
		t.Fatal("second audio IsFinal = false, want final tail before EOF")
	}
	_, err = stream.Next()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("third Next error = %v, want io.EOF", err)
	}
	if second.synthesizeCalls != 0 {
		t.Fatalf("fallback synthesize calls = %d, want 0", second.synthesizeCalls)
	}
}

func TestFallbackChunkedStreamCloseCancelsProviderContext(t *testing.T) {
	provider := &contextCapturingTTS{
		metadataTTS: metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1},
	}
	adapter := NewFallbackAdapter([]TTS{provider})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}

	receiveContextCancellation(t, provider.ctx, "provider context")
}

func TestFallbackChunkedStreamCloseWaitsForProviderReadLoop(t *testing.T) {
	provider := &contextCapturingTTS{
		metadataTTS: metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1},
		started:     make(chan struct{}, 1),
		cancelled:   make(chan struct{}, 1),
		release:     make(chan struct{}),
	}
	adapter := NewFallbackAdapter([]TTS{provider})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	receiveSignal(t, provider.started, "provider read loop start")

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- stream.Close()
	}()

	receiveSignal(t, provider.cancelled, "provider context cancellation")

	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before provider read loop exited: %v", err)
	default:
	}

	close(provider.release)
	if err := receiveCloseResult(t, closeDone); err != nil {
		t.Fatalf("Close returned error = %v", err)
	}
}

func TestFallbackChunkedStreamFallsBackWhenProviderErrorsBeforeEmittingAudio(t *testing.T) {
	streamErr := errors.New("stream failed before emitted audio")
	second := &metadataTTS{
		label:       "second",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{
			events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte("fallback")}}},
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{
		&metadataTTS{
			label:       "first",
			sampleRate:  24000,
			numChannels: 1,
			chunked: &metadataChunkedStream{
				events: []*SynthesizedAudio{{Frame: fallbackTestFrame(24000, 1, 1)}},
				err:    streamErr,
			},
		},
		second,
	}, FallbackAdapterOptions{DisableRetries: true})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "fallback" {
		t.Fatalf("audio data = %q, want fallback audio", got)
	}
	if second.synthesizeCalls != 1 {
		t.Fatalf("fallback synthesize calls = %d, want 1", second.synthesizeCalls)
	}
}

func TestFallbackChunkedStreamSkipsUnavailablePrimaryOnLaterRequests(t *testing.T) {
	streamErr := errors.New("primary unavailable")
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  24000,
		numChannels: 1,
		chunkedStreams: []ChunkedStream{
			&metadataChunkedStream{err: streamErr},
			&metadataChunkedStream{err: streamErr},
		},
	}
	fallback := &metadataTTS{
		label:       "fallback",
		sampleRate:  24000,
		numChannels: 1,
		chunkedStreams: []ChunkedStream{
			&metadataChunkedStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{Data: []byte("fallback first")},
			}}},
			&metadataChunkedStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{Data: []byte("fallback second")},
			}}},
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		DisableRetries: true,
	})

	first, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("first Synthesize returned error: %v", err)
	}
	defer first.Close()

	audio, err := first.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "fallback first" {
		t.Fatalf("first audio data = %q, want fallback first", got)
	}

	waitForFallbackCondition(t, func() bool {
		return primary.synthesizeCalls >= 2
	})
	primaryCallsBeforeSecondRequest := primary.synthesizeCalls

	second, err := adapter.Synthesize(context.Background(), "again")
	if err != nil {
		t.Fatalf("second Synthesize returned error: %v", err)
	}
	defer second.Close()

	audio, err = second.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "fallback second" {
		t.Fatalf("second audio data = %q, want fallback second", got)
	}
	if primary.synthesizeCalls != primaryCallsBeforeSecondRequest {
		t.Fatalf("primary synthesize calls = %d, want unchanged after second request", primary.synthesizeCalls)
	}
}

func TestFallbackChunkedStreamRestoresPrimaryAfterRecovery(t *testing.T) {
	streamErr := errors.New("primary unavailable")
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  24000,
		numChannels: 1,
		chunkedStreams: []ChunkedStream{
			&metadataChunkedStream{err: streamErr},
			&metadataChunkedStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{Data: []byte("primary recovery probe")},
			}}},
			&metadataChunkedStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{Data: []byte("primary restored")},
			}}},
		},
	}
	fallback := &metadataTTS{
		label:       "fallback",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{events: []*SynthesizedAudio{{
			Frame: &model.AudioFrame{Data: []byte("fallback")},
		}}},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		DisableRetries: true,
	})

	first, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("first Synthesize returned error: %v", err)
	}
	defer first.Close()

	audio, err := first.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "fallback" {
		t.Fatalf("first audio data = %q, want fallback", got)
	}

	waitForFallbackCondition(t, func() bool {
		return primary.synthesizeCalls >= 2
	})

	second, err := adapter.Synthesize(context.Background(), "again")
	if err != nil {
		t.Fatalf("second Synthesize returned error: %v", err)
	}
	defer second.Close()

	audio, err = second.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "primary restored" {
		t.Fatalf("second audio data = %q, want primary restored", got)
	}
}

func TestFallbackChunkedRecoveryKeepsProviderUnavailableWhenReplayProducesNoAudio(t *testing.T) {
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  24000,
		numChannels: 1,
		chunked:     &metadataChunkedStream{},
	}
	adapter := NewFallbackAdapter([]TTS{primary})
	adapter.status[0].available = false

	adapter.tryRecoverChunked(0, "hello")

	waitForFallbackCondition(t, func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return !adapter.status[0].recovering
	})

	if adapter.status[0].available {
		t.Fatal("provider available = true after no-audio recovery probe, want false")
	}
}

func TestFallbackChunkedRecoveryMarksClientClosedProviderAvailable(t *testing.T) {
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  24000,
		numChannels: 1,
		chunked:     &metadataChunkedStream{err: llm.NewAPIStatusError("client closed", 499, "req_499", nil)},
	}
	adapter := NewFallbackAdapter([]TTS{primary})
	adapter.status[0].available = false
	changes := make(chan AvailabilityChangedEvent, 1)
	adapter.OnAvailabilityChanged(func(ev AvailabilityChangedEvent) {
		changes <- ev
	})

	adapter.tryRecoverChunked(0, "hello")

	waitForFallbackCondition(t, func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return !adapter.status[0].recovering
	})

	if !adapter.status[0].available {
		t.Fatal("provider available = false after client-closed recovery probe, want true")
	}
	available := receiveTTSAvailabilityChange(t, changes)
	if available.TTS != primary || !available.Available {
		t.Fatalf("availability event = %#v, want primary available", available)
	}
}

func TestFallbackChunkedRecoveryKeepsProviderUnavailableWhenReplayAudioInvalid(t *testing.T) {
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  16000,
		numChannels: 1,
		chunked: &metadataChunkedStream{
			events: []*SynthesizedAudio{{Frame: &model.AudioFrame{
				Data:              []byte{1, 2},
				SampleRate:        16000,
				NumChannels:       1,
				SamplesPerChannel: 2,
			}}},
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary}, FallbackAdapterOptions{
		SampleRate: 32000,
	})
	adapter.status[0].available = false

	adapter.tryRecoverChunked(0, "hello")

	waitForFallbackCondition(t, func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return !adapter.status[0].recovering
	})

	if adapter.status[0].available {
		t.Fatal("provider available = true after invalid-audio recovery probe, want false")
	}
}

func TestFallbackChunkedRecoveryTimesOutBlockedProvider(t *testing.T) {
	primary := &contextAwareRecoveryTTS{
		metadataTTS: metadataTTS{label: "primary", sampleRate: 24000, numChannels: 1},
		started:     make(chan struct{}, 1),
		cancelled:   make(chan struct{}, 1),
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary}, FallbackAdapterOptions{
		AttemptTimeout: 20 * time.Millisecond,
	})
	adapter.status[0].available = false

	adapter.tryRecoverChunked(0, "hello")

	select {
	case <-primary.started:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("recovery synthesize was not attempted")
	}
	select {
	case <-primary.cancelled:
	case <-time.After(150 * time.Millisecond):
		t.Fatal("recovery synthesize context was not cancelled after attempt timeout")
	}
	waitForFallbackCondition(t, func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return !adapter.status[0].recovering
	})
	if adapter.status[0].available {
		t.Fatal("provider available = true after blocked recovery probe, want false")
	}
}

func TestFallbackSynthesizeStreamReturnsEOFWhenProviderCompletes(t *testing.T) {
	firstStream := &metadataSynthesizeStream{
		events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte{1}}}},
	}
	second := &metadataTTS{
		label:        "second",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream: &metadataSynthesizeStream{
			events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte{2}}}},
		},
	}
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "first",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream:       firstStream,
		},
		second,
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if string(audio.Frame.Data) != "\x01" {
		t.Fatalf("audio data = %v, want first provider audio", audio.Frame.Data)
	}

	_, err = stream.Next()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("second Next error = %v, want io.EOF", err)
	}
	if second.streamCalls != 0 {
		t.Fatalf("fallback stream calls = %d, want 0", second.streamCalls)
	}
	if !firstStream.closed {
		t.Fatal("provider synthesize stream closed = false, want true after EOF")
	}
}

func TestFallbackSynthesizeStreamDoesNotPushEmptyTextToActiveProvider(t *testing.T) {
	providerStream := &metadataSynthesizeStream{}
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream:       providerStream,
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText(""); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}

	if len(providerStream.calls) != 0 {
		t.Fatalf("provider calls = %#v, want no empty PushText forwarded", providerStream.calls)
	}
}

func TestFallbackSynthesizeStreamMarksLastFrameFinal(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream: &metadataSynthesizeStream{
				events: []*SynthesizedAudio{
					{Frame: &model.AudioFrame{Data: []byte{1}}},
					{Frame: &model.AudioFrame{Data: []byte{2}}},
				},
			},
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}

	first, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if first.IsFinal {
		t.Fatal("first audio IsFinal = true, want false")
	}
	second, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if !second.IsFinal {
		t.Fatal("second audio IsFinal = false, want true")
	}
}

func TestFallbackSynthesizeStreamReturnsEOFAfterProviderFinal(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream:       newFinalFrameThenBlockingSynthesizeStream(&model.AudioFrame{Data: []byte{1}}),
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}

	first, err := stream.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if !first.IsFinal {
		t.Fatal("first audio IsFinal = false, want provider final marker preserved")
	}
	if err := nextStreamAdapterError(stream); !errors.Is(err, io.EOF) {
		t.Fatalf("second Next error = %v, want io.EOF after provider final", err)
	}
}

func TestFallbackSynthesizeStreamEmitsLongFrameHeadBeforeProviderEOF(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream:       newOneFrameThenBlockingSynthesizeStream(fallbackTestFrame(24000, 1, 24000)),
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}

	audio := nextStreamAdapterAudio(t, stream)
	if audio.IsFinal {
		t.Fatal("first audio IsFinal = true, want non-final head before provider EOF")
	}
	if got, want := audio.Frame.SamplesPerChannel, uint32(23760); got != want {
		t.Fatalf("head SamplesPerChannel = %d, want %d", got, want)
	}
}

func TestFallbackSynthesizeStreamDoesNotFallbackAfterAudio(t *testing.T) {
	streamErr := errors.New("stream failed after audio")
	second := &metadataTTS{
		label:        "second",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream: &metadataSynthesizeStream{
			events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte{2}}}},
		},
	}
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "first",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream: &metadataSynthesizeStream{
				events: []*SynthesizedAudio{{Frame: fallbackTestFrame(24000, 1, 24000)}},
				err:    streamErr,
			},
		},
		second,
	})
	errCh := make(chan TTSError, 2)
	adapter.OnError(func(err TTSError) {
		errCh <- err
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	if _, err := stream.Next(); err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	secondAudio, err := stream.Next()
	if err != nil {
		t.Fatalf("second Next error = %v, want final tail after partial audio", err)
	}
	if !secondAudio.IsFinal {
		t.Fatal("second audio IsFinal = false, want final tail after partial audio")
	}
	_, err = stream.Next()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("third Next error = %v, want io.EOF after partial audio", err)
	}
	if second.streamCalls != 0 {
		t.Fatalf("fallback stream calls = %d, want 0", second.streamCalls)
	}
	if adapter.status[0].available {
		t.Fatal("first availability = true after post-output stream error, want false")
	}
	select {
	case got := <-errCh:
		t.Fatalf("emitted TTS error after partial audio: %#v", got)
	default:
	}
}

func TestFallbackSynthesizeStreamFallsBackWhenProviderErrorsBeforeEmittingAudio(t *testing.T) {
	streamErr := errors.New("stream failed before emitted audio")
	second := &metadataTTS{
		label:        "second",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream: &metadataSynthesizeStream{
			events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte("fallback")}}},
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{
		&metadataTTS{
			label:        "first",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream: &metadataSynthesizeStream{
				events: []*SynthesizedAudio{{Frame: fallbackTestFrame(24000, 1, 1)}},
				err:    streamErr,
			},
		},
		second,
	}, FallbackAdapterOptions{DisableRetries: true})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "fallback" {
		t.Fatalf("audio data = %q, want fallback audio", got)
	}
	if second.streamCalls != 1 {
		t.Fatalf("fallback stream calls = %d, want 1", second.streamCalls)
	}
}

func TestFallbackSynthesizeStreamSkipsUnavailablePrimaryOnLaterRequests(t *testing.T) {
	streamErr := errors.New("primary unavailable")
	primary := &metadataTTS{
		label:        "primary",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		streams: []SynthesizeStream{
			&metadataSynthesizeStream{err: streamErr},
			&metadataSynthesizeStream{err: streamErr},
		},
	}
	fallback := &metadataTTS{
		label:        "fallback",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		streams: []SynthesizeStream{
			&metadataSynthesizeStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{Data: []byte("fallback first")},
			}}},
			&metadataSynthesizeStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{Data: []byte("fallback second")},
			}}},
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		DisableRetries: true,
	})

	first, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("first Stream returned error: %v", err)
	}
	defer first.Close()
	if err := first.PushText("hello"); err != nil {
		t.Fatalf("first PushText returned error: %v", err)
	}

	audio, err := first.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "fallback first" {
		t.Fatalf("first audio data = %q, want fallback first", got)
	}

	waitForTTSSynthesizeStreamCalls(t, primary, 2)
	primaryCallsBeforeSecondRequest := primary.streamCalls

	second, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("second Stream returned error: %v", err)
	}
	defer second.Close()
	if err := second.PushText("again"); err != nil {
		t.Fatalf("second PushText returned error: %v", err)
	}

	audio, err = second.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "fallback second" {
		t.Fatalf("second audio data = %q, want fallback second", got)
	}
	if primary.streamCalls != primaryCallsBeforeSecondRequest {
		t.Fatalf("primary stream calls = %d, want unchanged after second request", primary.streamCalls)
	}
}

func TestFallbackSynthesizeStreamRestoresPrimaryAfterRecovery(t *testing.T) {
	streamErr := errors.New("primary unavailable")
	recovery := &metadataSynthesizeStream{events: []*SynthesizedAudio{{
		Frame: &model.AudioFrame{Data: []byte("primary recovery probe")},
	}}}
	primary := &metadataTTS{
		label:        "primary",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		streams: []SynthesizeStream{
			&metadataSynthesizeStream{err: streamErr},
			recovery,
			&metadataSynthesizeStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{Data: []byte("primary restored")},
			}}},
		},
	}
	fallback := &metadataTTS{
		label:        "fallback",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream: &metadataSynthesizeStream{events: []*SynthesizedAudio{{
			Frame: &model.AudioFrame{Data: []byte("fallback")},
		}}},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		DisableRetries: true,
	})

	first, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("first Stream returned error: %v", err)
	}
	defer first.Close()
	if err := first.PushText("hello"); err != nil {
		t.Fatalf("first PushText returned error: %v", err)
	}

	audio, err := first.Next()
	if err != nil {
		t.Fatalf("first Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "fallback" {
		t.Fatalf("first audio data = %q, want fallback", got)
	}

	wantRecoveryCalls := []string{"push:hello", "flush"}
	wantRecoveryCallLog := strings.Join(wantRecoveryCalls, ",")
	waitForFallbackCondition(t, func() bool {
		return strings.Join(recovery.calls, ",") == wantRecoveryCallLog
	})
	if strings.Join(recovery.calls, ",") != strings.Join(wantRecoveryCalls, ",") {
		t.Fatalf("recovery stream calls = %#v, want %#v", recovery.calls, wantRecoveryCalls)
	}

	second, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("second Stream returned error: %v", err)
	}
	defer second.Close()
	if err := second.PushText("again"); err != nil {
		t.Fatalf("second PushText returned error: %v", err)
	}

	audio, err = second.Next()
	if err != nil {
		t.Fatalf("second Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "primary restored" {
		t.Fatalf("second audio data = %q, want primary restored", got)
	}
}

func TestFallbackSynthesizeRecoveryEndsInputWhenSupported(t *testing.T) {
	recovery := &endInputSynthesizeStream{events: []*SynthesizedAudio{{
		Frame: &model.AudioFrame{Data: []byte("primary recovery probe")},
	}}}
	primary := &metadataTTS{
		label:        "primary",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream:       recovery,
	}
	adapter := NewFallbackAdapter([]TTS{primary})
	adapter.status[0].available = false

	adapter.tryRecoverStream(0, []fallbackSynthesizeInput{{text: "hello"}})

	waitForFallbackCondition(t, func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return !adapter.status[0].recovering
	})

	wantCalls := []string{"push:hello", "end_input"}
	if strings.Join(recovery.calls, ",") != strings.Join(wantCalls, ",") {
		t.Fatalf("recovery stream calls = %#v, want %#v", recovery.calls, wantCalls)
	}
	if !adapter.status[0].available {
		t.Fatal("provider available = false after audio recovery probe, want true")
	}
}

func TestFallbackSynthesizeStreamWrapsNonStreamingProvider(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "chunked",
			sampleRate:  24000,
			numChannels: 1,
			chunked: &metadataChunkedStream{
				events: []*SynthesizedAudio{{Frame: &model.AudioFrame{Data: []byte{1}}}},
			},
			streamErr: errors.New("stream unsupported"),
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if string(audio.Frame.Data) != "\x01" {
		t.Fatalf("audio data = %v, want wrapped chunked provider audio", audio.Frame.Data)
	}
}

func TestFallbackChunkedStreamRetriesSameTTSBeforeFallback(t *testing.T) {
	streamErr := errors.New("primary synthesize failed")
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  24000,
		numChannels: 1,
		chunkedStreams: []ChunkedStream{
			&metadataChunkedStream{err: streamErr},
			&metadataChunkedStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{Data: []byte("primary recovered")},
			}}},
		},
	}
	fallback := &metadataTTS{
		label:       "fallback",
		sampleRate:  24000,
		numChannels: 1,
		chunked: &metadataChunkedStream{events: []*SynthesizedAudio{{
			Frame: &model.AudioFrame{Data: []byte("fallback")},
		}}},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		MaxRetryPerTTS: 1,
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "primary recovered" {
		t.Fatalf("audio data = %q, want primary recovered", got)
	}
	if primary.synthesizeCalls != 2 {
		t.Fatalf("primary synthesize calls = %d, want 2", primary.synthesizeCalls)
	}
	if fallback.synthesizeCalls != 0 {
		t.Fatalf("fallback synthesize calls = %d, want 0", fallback.synthesizeCalls)
	}
}

func TestFallbackSynthesizeStreamRetriesSameTTSBeforeFallback(t *testing.T) {
	streamErr := errors.New("primary stream failed")
	primary := &metadataTTS{
		label:        "primary",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		streams: []SynthesizeStream{
			&metadataSynthesizeStream{err: streamErr},
			&metadataSynthesizeStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{Data: []byte("primary recovered")},
			}}},
		},
	}
	fallback := &metadataTTS{
		label:        "fallback",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream: &metadataSynthesizeStream{events: []*SynthesizedAudio{{
			Frame: &model.AudioFrame{Data: []byte("fallback")},
		}}},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary, fallback}, FallbackAdapterOptions{
		MaxRetryPerTTS: 1,
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "primary recovered" {
		t.Fatalf("audio data = %q, want primary recovered", got)
	}
	if primary.streamCalls != 2 {
		t.Fatalf("primary stream calls = %d, want 2", primary.streamCalls)
	}
	if fallback.streamCalls != 0 {
		t.Fatalf("fallback stream calls = %d, want 0", fallback.streamCalls)
	}
}

func TestFallbackSynthesizeStreamEndsInputOnRetryAfterEndInput(t *testing.T) {
	streamErr := errors.New("primary stream failed")
	recovered := &blockingEndInputSynthesizeStream{events: []*SynthesizedAudio{{
		Frame: &model.AudioFrame{Data: []byte("primary recovered")},
	}}, ended: make(chan struct{})}
	primary := &metadataTTS{
		label:        "primary",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		streams: []SynthesizeStream{
			&failingEndInputSynthesizeStream{err: streamErr},
			recovered,
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary}, FallbackAdapterOptions{
		MaxRetryPerTTS: 1,
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	ending, ok := stream.(inputEndingSynthesizeStream)
	if !ok {
		t.Fatal("FallbackAdapter stream does not implement EndInput")
	}
	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	if err := ending.EndInput(); err != nil {
		t.Fatalf("EndInput returned error: %v", err)
	}

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "primary recovered" {
		t.Fatalf("audio data = %q, want primary recovered", got)
	}
	wantCalls := []string{"push:hello", "end_input"}
	if strings.Join(recovered.calls, ",") != strings.Join(wantCalls, ",") {
		t.Fatalf("replayed stream calls = %#v, want EndInput without extra flush: %#v", recovered.calls, wantCalls)
	}
	if strings.Contains(strings.Join(recovered.calls, ","), "flush") {
		t.Fatalf("replayed stream calls = %#v, want no flush generated by EndInput", recovered.calls)
	}
}

func TestFallbackSynthesizeStreamReplaysPostFlushInputOnRetry(t *testing.T) {
	primaryFailure := &blockingFailSynthesizeStream{
		err:     errors.New("primary stream failed"),
		release: make(chan struct{}),
	}
	recovered := &metadataSynthesizeStream{events: []*SynthesizedAudio{{
		Frame: &model.AudioFrame{Data: []byte("primary recovered")},
	}}}
	primary := &metadataTTS{
		label:        "primary",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		streams: []SynthesizeStream{
			primaryFailure,
			recovered,
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary}, FallbackAdapterOptions{
		MaxRetryPerTTS: 1,
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText(hello) returned error: %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}
	if err := stream.PushText("world"); err != nil {
		t.Fatalf("PushText(world) returned error: %v", err)
	}

	close(primaryFailure.release)

	audio, err := stream.Next()
	if err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	if got := string(audio.Frame.Data); got != "primary recovered" {
		t.Fatalf("audio data = %q, want primary recovered", got)
	}

	wantCalls := []string{"push:hello", "push:world"}
	if len(recovered.calls) != len(wantCalls) {
		t.Fatalf("replayed stream call count = %d, want %d", len(recovered.calls), len(wantCalls))
	}
	if strings.Join(recovered.calls, ",") != strings.Join(wantCalls, ",") {
		t.Fatalf("replayed stream calls = %#v, want text replay without flush: %#v", recovered.calls, wantCalls)
	}
	if strings.Contains(strings.Join(recovered.calls, ","), "flush") {
		t.Fatalf("replayed stream calls = %#v, want no replayed flush", recovered.calls)
	}
}

func TestFallbackSynthesizeStreamSkipsFlushReplayOnRetry(t *testing.T) {
	primaryFailure := &blockingFailSynthesizeStream{
		err:     errors.New("primary stream failed"),
		release: make(chan struct{}),
	}
	recovered := &metadataSynthesizeStream{events: []*SynthesizedAudio{{
		Frame: &model.AudioFrame{Data: []byte("primary recovered")},
	}}}
	primary := &metadataTTS{
		label:        "primary",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		streams: []SynthesizeStream{
			primaryFailure,
			recovered,
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary}, FallbackAdapterOptions{
		MaxRetryPerTTS: 1,
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText returned error: %v", err)
	}
	if err := stream.Flush(); err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}
	close(primaryFailure.release)

	audio := nextStreamAdapterAudio(t, stream)
	if got := string(audio.Frame.Data); got != "primary recovered" {
		t.Fatalf("audio data = %q, want primary recovered", got)
	}
	wantCalls := []string{"push:hello"}
	if strings.Join(recovered.calls, ",") != strings.Join(wantCalls, ",") {
		t.Fatalf("replayed stream calls = %#v, want text replay without flush: %#v", recovered.calls, wantCalls)
	}
	if strings.Contains(strings.Join(recovered.calls, ","), "flush") {
		t.Fatalf("replayed stream calls = %#v, want no replayed flush", recovered.calls)
	}
}

func TestFallbackSynthesizeRecoveryIgnoresFlushOnlyInput(t *testing.T) {
	primary := &notifyStreamTTS{
		metadataTTS: metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream:       &metadataSynthesizeStream{},
		},
		streamCalled: make(chan struct{}, 1),
	}
	adapter := NewFallbackAdapter([]TTS{primary})

	adapter.tryRecoverStream(0, []fallbackSynthesizeInput{{flush: true}})

	select {
	case <-primary.streamCalled:
		t.Fatal("recovery stream started for flush-only input, want no recovery")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestFallbackSynthesizeRecoveryKeepsProviderUnavailableWhenReplayProducesNoAudio(t *testing.T) {
	primary := &metadataTTS{
		label:        "primary",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream:       &metadataSynthesizeStream{},
	}
	adapter := NewFallbackAdapter([]TTS{primary})
	adapter.status[0].available = false

	adapter.tryRecoverStream(0, []fallbackSynthesizeInput{{text: "hello"}})

	waitForFallbackCondition(t, func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return !adapter.status[0].recovering
	})

	if adapter.status[0].available {
		t.Fatal("provider available = true after no-audio recovery probe, want false")
	}
}

func TestFallbackSynthesizeRecoveryMarksClientClosedProviderAvailable(t *testing.T) {
	primary := &metadataTTS{
		label:        "primary",
		sampleRate:   24000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream:       &metadataSynthesizeStream{err: llm.NewAPIStatusError("client closed", 499, "req_499", nil)},
	}
	adapter := NewFallbackAdapter([]TTS{primary})
	adapter.status[0].available = false
	changes := make(chan AvailabilityChangedEvent, 1)
	adapter.OnAvailabilityChanged(func(ev AvailabilityChangedEvent) {
		changes <- ev
	})

	adapter.tryRecoverStream(0, []fallbackSynthesizeInput{{text: "hello"}})

	waitForFallbackCondition(t, func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return !adapter.status[0].recovering
	})

	if !adapter.status[0].available {
		t.Fatal("provider available = false after client-closed recovery probe, want true")
	}
	available := receiveTTSAvailabilityChange(t, changes)
	if available.TTS != primary || !available.Available {
		t.Fatalf("availability event = %#v, want primary available", available)
	}
}

func TestFallbackSynthesizeRecoveryKeepsProviderUnavailableWhenReplayAudioInvalid(t *testing.T) {
	primary := &metadataTTS{
		label:        "primary",
		sampleRate:   16000,
		numChannels:  1,
		capabilities: TTSCapabilities{Streaming: true},
		stream: &metadataSynthesizeStream{
			events: []*SynthesizedAudio{{Frame: &model.AudioFrame{
				Data:              []byte{1, 2},
				SampleRate:        16000,
				NumChannels:       1,
				SamplesPerChannel: 2,
			}}},
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary}, FallbackAdapterOptions{
		SampleRate: 32000,
	})
	adapter.status[0].available = false

	adapter.tryRecoverStream(0, []fallbackSynthesizeInput{{text: "hello"}})

	waitForFallbackCondition(t, func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return !adapter.status[0].recovering
	})

	if adapter.status[0].available {
		t.Fatal("provider available = true after invalid-audio recovery probe, want false")
	}
}

func TestFallbackSynthesizeRecoveryTimesOutBlockedProvider(t *testing.T) {
	stream := &contextAwareRecoverySynthesizeStream{
		started:   make(chan struct{}, 1),
		cancelled: make(chan struct{}, 1),
	}
	primary := &contextAwareRecoveryStreamTTS{
		metadataTTS: metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
		},
		stream: stream,
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary}, FallbackAdapterOptions{
		AttemptTimeout: 20 * time.Millisecond,
	})
	adapter.status[0].available = false

	adapter.tryRecoverStream(0, []fallbackSynthesizeInput{{text: "hello"}})

	select {
	case <-stream.started:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("recovery stream was not attempted")
	}
	select {
	case <-stream.cancelled:
	case <-time.After(150 * time.Millisecond):
		t.Fatal("recovery stream context was not cancelled after attempt timeout")
	}
	waitForFallbackCondition(t, func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return !adapter.status[0].recovering
	})
	if adapter.status[0].available {
		t.Fatal("provider available = true after blocked recovery probe, want false")
	}
}

func waitForFallbackCondition(t *testing.T, condition func() bool) {
	t.Helper()

	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !condition() {
		t.Fatal("condition was not met before deadline")
	}
}

func receiveTTSAvailabilityChange(t *testing.T, changes <-chan AvailabilityChangedEvent) AvailabilityChangedEvent {
	t.Helper()
	select {
	case event := <-changes:
		return event
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timed out waiting for availability change")
		return AvailabilityChangedEvent{}
	}
}

func receiveTTSMetricRequestID(t *testing.T, metrics <-chan string) string {
	t.Helper()
	select {
	case requestID := <-metrics:
		return requestID
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timed out waiting for TTS metrics")
		return ""
	}
}

func TestFallbackChunkedStreamReportsDoneAndExceptionAfterFailure(t *testing.T) {
	providerErr := errors.New("provider failed")
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunked:     &metadataChunkedStream{err: providerErr},
		},
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	doneStream, ok := stream.(DoneStream)
	if !ok {
		t.Fatal("chunked stream does not implement DoneStream")
	}
	exceptionStream, ok := stream.(ExceptionStream)
	if !ok {
		t.Fatal("chunked stream does not implement ExceptionStream")
	}
	if doneStream.Done() {
		t.Fatal("Done() = true before failure")
	}

	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want terminal fallback error")
	}
	wantErr := err
	if !doneStream.Done() {
		t.Fatal("Done() = false after failure")
	}
	if err := exceptionStream.Exception(); !errors.Is(err, wantErr) {
		t.Fatalf("Exception() = %v, want %v", err, wantErr)
	}
}

func TestFallbackChunkedStreamReportsAllFailedWhenFinalStreamFailsBeforeAudio(t *testing.T) {
	providerErr := errors.New("provider failed")
	adapter := NewFallbackAdapterWithOptions([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunked:     &metadataChunkedStream{err: providerErr},
		},
	}, FallbackAdapterOptions{DisableRetries: true})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want all-failed connection error")
	}
	var connectionErr *llm.APIConnectionError
	if !errors.As(err, &connectionErr) {
		t.Fatalf("Next error type = %T %v, want APIConnectionError", err, err)
	}
	if !connectionErr.Retryable {
		t.Fatal("APIConnectionError retryable = false, want true")
	}
	if !strings.Contains(err.Error(), "all TTSs failed") || !strings.Contains(err.Error(), "primary") {
		t.Fatalf("Next error = %q, want all-failed message with provider label", err)
	}
	if !strings.Contains(err.Error(), "after ") {
		t.Fatalf("Next error = %q, want elapsed all-failed duration", err)
	}
	if !strings.Contains(err.Error(), " seconds") || strings.Contains(err.Error(), "µs") || strings.Contains(err.Error(), "ms") || strings.Contains(err.Error(), "ns") {
		t.Fatalf("Next error = %q, want reference seconds duration", err)
	}
	if errors.Is(err, providerErr) {
		t.Fatalf("Next error wraps raw provider error %v, want reference all-failed connection error", providerErr)
	}
}

func TestFallbackChunkedStreamStartReportsAllFailedWhenProviderCannotStart(t *testing.T) {
	providerErr := errors.New("provider unavailable")
	adapter := NewFallbackAdapterWithOptions([]TTS{
		&metadataTTS{
			label:         "primary",
			sampleRate:    24000,
			numChannels:   1,
			synthesizeErr: providerErr,
		},
	}, FallbackAdapterOptions{DisableRetries: true})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error = %v, want stream creation to succeed like reference", err)
	}
	defer stream.Close()

	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want all-failed connection error")
	}
	var connectionErr *llm.APIConnectionError
	if !errors.As(err, &connectionErr) {
		t.Fatalf("Next error type = %T %v, want APIConnectionError", err, err)
	}
	if !connectionErr.Retryable {
		t.Fatal("APIConnectionError retryable = false, want true")
	}
	if !strings.Contains(err.Error(), "all TTSs failed") || !strings.Contains(err.Error(), "primary") {
		t.Fatalf("Next error = %q, want all-failed message with provider label", err)
	}
	if !strings.Contains(err.Error(), " seconds") || strings.Contains(err.Error(), "µs") || strings.Contains(err.Error(), "ms") || strings.Contains(err.Error(), "ns") {
		t.Fatalf("Next error = %q, want reference seconds duration", err)
	}
	if errors.Is(err, providerErr) {
		t.Fatalf("Next error wraps raw provider error %v, want reference all-failed connection error", providerErr)
	}
}

func TestFallbackChunkedStreamReportsDoneAfterEOF(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			chunked: &metadataChunkedStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{Data: []byte{1}, SampleRate: 24000, NumChannels: 1, SamplesPerChannel: 1},
			}}},
		},
	})

	stream, err := adapter.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize returned error: %v", err)
	}
	defer stream.Close()

	doneStream, ok := stream.(DoneStream)
	if !ok {
		t.Fatal("chunked stream does not implement DoneStream")
	}
	exceptionStream, ok := stream.(ExceptionStream)
	if !ok {
		t.Fatal("chunked stream does not implement ExceptionStream")
	}

	if _, err := stream.Next(); err != nil {
		t.Fatalf("first Next error = %v", err)
	}
	if !doneStream.Done() {
		t.Fatal("Done() = false after final audio")
	}
	if err := exceptionStream.Exception(); err != nil {
		t.Fatalf("Exception() = %v, want nil", err)
	}
}

func TestFallbackSynthesizeStreamReportsDoneAndExceptionAfterFailure(t *testing.T) {
	providerErr := errors.New("provider failed")
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			capabilities: TTSCapabilities{
				Streaming: true,
			},
			stream: &metadataSynthesizeStream{err: providerErr},
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	doneStream, ok := stream.(DoneStream)
	if !ok {
		t.Fatal("synthesize stream does not implement DoneStream")
	}
	exceptionStream, ok := stream.(ExceptionStream)
	if !ok {
		t.Fatal("synthesize stream does not implement ExceptionStream")
	}

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}
	if err := EndSynthesizeStreamInput(stream); err != nil {
		t.Fatalf("EndSynthesizeStreamInput error = %v", err)
	}
	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want terminal fallback error")
	}
	wantErr := err
	if !doneStream.Done() {
		t.Fatal("Done() = false after failure")
	}
	if err := exceptionStream.Exception(); !errors.Is(err, wantErr) {
		t.Fatalf("Exception() = %v, want %v", err, wantErr)
	}
}

func TestFallbackSynthesizeStreamReportsAllFailedWhenFinalStreamFailsBeforeAudio(t *testing.T) {
	providerErr := errors.New("provider failed")
	adapter := NewFallbackAdapterWithOptions([]TTS{
		&metadataTTS{
			label:       "primary",
			sampleRate:  24000,
			numChannels: 1,
			capabilities: TTSCapabilities{
				Streaming: true,
			},
			stream: &metadataSynthesizeStream{err: providerErr},
		},
	}, FallbackAdapterOptions{DisableRetries: true})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}
	if err := EndSynthesizeStreamInput(stream); err != nil {
		t.Fatalf("EndSynthesizeStreamInput error = %v", err)
	}
	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want all-failed connection error")
	}
	var connectionErr *llm.APIConnectionError
	if !errors.As(err, &connectionErr) {
		t.Fatalf("Next error type = %T %v, want APIConnectionError", err, err)
	}
	if !connectionErr.Retryable {
		t.Fatal("APIConnectionError retryable = false, want true")
	}
	if !strings.Contains(err.Error(), "all TTSs failed") || !strings.Contains(err.Error(), "primary") {
		t.Fatalf("Next error = %q, want all-failed message with provider label", err)
	}
	if !strings.Contains(err.Error(), " seconds") || strings.Contains(err.Error(), "µs") || strings.Contains(err.Error(), "ms") || strings.Contains(err.Error(), "ns") {
		t.Fatalf("Next error = %q, want reference seconds duration", err)
	}
	if errors.Is(err, providerErr) {
		t.Fatalf("Next error wraps raw provider error %v, want reference all-failed connection error", providerErr)
	}
}

func TestFallbackSynthesizeStreamStartReportsAllFailedWhenProviderCannotStart(t *testing.T) {
	providerErr := errors.New("provider unavailable")
	primary := &metadataTTS{
		label:       "primary",
		sampleRate:  24000,
		numChannels: 1,
		capabilities: TTSCapabilities{
			Streaming: true,
		},
		streamErrs: []error{providerErr},
		streams: []SynthesizeStream{
			&metadataSynthesizeStream{events: []*SynthesizedAudio{{
				Frame: &model.AudioFrame{Data: []byte{1}, SampleRate: 24000, NumChannels: 1, SamplesPerChannel: 1},
			}}},
		},
	}
	adapter := NewFallbackAdapterWithOptions([]TTS{primary}, FallbackAdapterOptions{DisableRetries: true})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error = %v, want stream creation to succeed like reference", err)
	}
	defer stream.Close()

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}
	if err := EndSynthesizeStreamInput(stream); err != nil {
		t.Fatalf("EndSynthesizeStreamInput error = %v", err)
	}
	_, err = stream.Next()
	if err == nil {
		t.Fatal("Next error = nil, want all-failed connection error")
	}
	var connectionErr *llm.APIConnectionError
	if !errors.As(err, &connectionErr) {
		t.Fatalf("Next error type = %T %v, want APIConnectionError", err, err)
	}
	if !connectionErr.Retryable {
		t.Fatal("APIConnectionError retryable = false, want true")
	}
	if !strings.Contains(err.Error(), "all TTSs failed") || !strings.Contains(err.Error(), "primary") {
		t.Fatalf("Next error = %q, want all-failed message with provider label", err)
	}
	if !strings.Contains(err.Error(), " seconds") || strings.Contains(err.Error(), "µs") || strings.Contains(err.Error(), "ms") || strings.Contains(err.Error(), "ns") {
		t.Fatalf("Next error = %q, want reference seconds duration", err)
	}
	if errors.Is(err, providerErr) {
		t.Fatalf("Next error wraps raw provider error %v, want reference all-failed connection error", providerErr)
	}
	waitForTTSRecoveryState(t, adapter, 0, false, false)
	if calls := primary.streamCalls; calls != 1 {
		t.Fatalf("provider start calls = %d, want 1 before any input was consumed", calls)
	}
}

func TestFallbackSynthesizeStreamReportsDoneAfterEOF(t *testing.T) {
	adapter := NewFallbackAdapter([]TTS{
		&metadataTTS{
			label:        "primary",
			sampleRate:   24000,
			numChannels:  1,
			capabilities: TTSCapabilities{Streaming: true},
			stream: &metadataSynthesizeStream{events: []*SynthesizedAudio{{
				Frame:   &model.AudioFrame{Data: []byte{1}, SampleRate: 24000, NumChannels: 1, SamplesPerChannel: 1},
				IsFinal: true,
			}}},
		},
	})

	stream, err := adapter.Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	defer stream.Close()

	doneStream, ok := stream.(DoneStream)
	if !ok {
		t.Fatal("synthesize stream does not implement DoneStream")
	}
	exceptionStream, ok := stream.(ExceptionStream)
	if !ok {
		t.Fatal("synthesize stream does not implement ExceptionStream")
	}

	if err := stream.PushText("hello"); err != nil {
		t.Fatalf("PushText error = %v", err)
	}
	if err := EndSynthesizeStreamInput(stream); err != nil {
		t.Fatalf("EndSynthesizeStreamInput error = %v", err)
	}
	if _, err := stream.Next(); err != nil {
		t.Fatalf("first Next error = %v", err)
	}
	if !doneStream.Done() {
		t.Fatal("Done() = false after final audio")
	}
	if err := exceptionStream.Exception(); err != nil {
		t.Fatalf("Exception() = %v, want nil", err)
	}
}

func receiveTerminalTTSError(t *testing.T, errs <-chan TTSError) TTSError {
	t.Helper()
	timeout := time.After(200 * time.Millisecond)
	for {
		select {
		case err := <-errs:
			if !err.Recoverable {
				return err
			}
		case <-timeout:
			t.Fatal("timed out waiting for terminal TTS error")
			return TTSError{}
		}
	}
}

func waitForTTSSynthesizeStreamCalls(t *testing.T, provider *metadataTTS, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if provider.streamCalls >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("provider stream calls = %d, want at least %d", provider.streamCalls, want)
}

func waitForTTSRecoveryState(t *testing.T, adapter *FallbackAdapter, index int, available, recovering bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		adapter.mu.Lock()
		gotAvailable := adapter.status[index].available
		gotRecovering := adapter.status[index].recovering
		adapter.mu.Unlock()
		if gotAvailable == available && gotRecovering == recovering {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	adapter.mu.Lock()
	gotAvailable := adapter.status[index].available
	gotRecovering := adapter.status[index].recovering
	adapter.mu.Unlock()
	t.Fatalf("provider recovery state = available:%v recovering:%v, want available:%v recovering:%v", gotAvailable, gotRecovering, available, recovering)
}

func receiveSignal(t *testing.T, signals <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signals:
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("timed out waiting for %s", name)
	}
}

func receiveCloseResult(t *testing.T, results <-chan error) error {
	t.Helper()
	select {
	case err := <-results:
		return err
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timed out waiting for Close to return")
		return nil
	}
}

func receiveContextCancellation(t *testing.T, ctx context.Context, name string) {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("timed out waiting for %s cancellation", name)
	}
}

func fallbackTestFrame(sampleRate uint32, channels uint32, samplesPerChannel uint32) *model.AudioFrame {
	return &model.AudioFrame{
		Data:              make([]byte, int(samplesPerChannel*channels*2)),
		SampleRate:        sampleRate,
		NumChannels:       channels,
		SamplesPerChannel: samplesPerChannel,
	}
}

type metadataTTS struct {
	MetricsEmitter
	ErrorEmitter

	label           string
	sampleRate      int
	numChannels     int
	capabilities    TTSCapabilities
	chunked         ChunkedStream
	chunkedStreams  []ChunkedStream
	stream          SynthesizeStream
	streams         []SynthesizeStream
	synthesizeErr   error
	streamErrs      []error
	streamErr       error
	prewarmCalls    int
	synthesizeCalls int
	streamCalls     int
	closed          bool
}

type notifyStreamTTS struct {
	metadataTTS
	streamCalled chan struct{}
}

type contextAwareRecoveryTTS struct {
	metadataTTS
	started   chan struct{}
	cancelled chan struct{}
	release   chan struct{}
}

type contextCapturingTTS struct {
	metadataTTS
	ctx       context.Context
	started   chan struct{}
	cancelled chan struct{}
	release   chan struct{}
}

type blockingSynthesizeTTS struct {
	metadataTTS
	started chan struct{}
}

func (b *blockingSynthesizeTTS) Synthesize(ctx context.Context, text string) (ChunkedStream, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (c *contextCapturingTTS) Synthesize(ctx context.Context, text string) (ChunkedStream, error) {
	c.ctx = ctx
	return &contextCapturingChunkedStream{
		ctx:       ctx,
		started:   c.started,
		cancelled: c.cancelled,
		release:   c.release,
	}, nil
}

type contextCapturingChunkedStream struct {
	ctx       context.Context
	started   chan struct{}
	cancelled chan struct{}
	release   chan struct{}
}

func (s *contextCapturingChunkedStream) Next() (*SynthesizedAudio, error) {
	if s.started != nil {
		select {
		case s.started <- struct{}{}:
		default:
		}
	}
	<-s.ctx.Done()
	if s.cancelled != nil {
		select {
		case s.cancelled <- struct{}{}:
		default:
		}
	}
	if s.release != nil {
		<-s.release
	}
	return nil, s.ctx.Err()
}

func (s *contextCapturingChunkedStream) Close() error {
	return nil
}

func (c *contextAwareRecoveryTTS) Synthesize(ctx context.Context, text string) (ChunkedStream, error) {
	select {
	case c.started <- struct{}{}:
	default:
	}
	return &contextAwareRecoveryChunkedStream{
		ctx:       ctx,
		cancelled: c.cancelled,
		release:   c.release,
	}, nil
}

type contextAwareRecoveryChunkedStream struct {
	ctx       context.Context
	cancelled chan struct{}
	release   chan struct{}
}

func (s *contextAwareRecoveryChunkedStream) Next() (*SynthesizedAudio, error) {
	<-s.ctx.Done()
	select {
	case s.cancelled <- struct{}{}:
	default:
	}
	if s.release != nil {
		<-s.release
	}
	return nil, s.ctx.Err()
}

func (s *contextAwareRecoveryChunkedStream) Close() error {
	return nil
}

type contextAwareRecoverySynthesizeStream struct {
	ctx       context.Context
	started   chan struct{}
	cancelled chan struct{}
}

type contextAwareRecoveryStreamTTS struct {
	metadataTTS
	stream *contextAwareRecoverySynthesizeStream
}

func (t *contextAwareRecoveryStreamTTS) Stream(ctx context.Context) (SynthesizeStream, error) {
	t.streamCalls++
	t.stream.ctx = ctx
	return t.stream, nil
}

func (s *contextAwareRecoverySynthesizeStream) PushText(string) error {
	return nil
}

func (s *contextAwareRecoverySynthesizeStream) Flush() error {
	return nil
}
func (s *contextAwareRecoverySynthesizeStream) EndInput() error { return s.Flush() }

func (s *contextAwareRecoverySynthesizeStream) Close() error {
	return nil
}

func (s *contextAwareRecoverySynthesizeStream) Next() (*SynthesizedAudio, error) {
	select {
	case s.started <- struct{}{}:
	default:
	}
	<-s.ctx.Done()
	select {
	case s.cancelled <- struct{}{}:
	default:
	}
	return nil, s.ctx.Err()
}

func (n *notifyStreamTTS) Stream(ctx context.Context) (SynthesizeStream, error) {
	select {
	case n.streamCalled <- struct{}{}:
	default:
	}
	return n.metadataTTS.Stream(ctx)
}

func (m *metadataTTS) Label() string {
	return m.label
}

func (m *metadataTTS) Capabilities() TTSCapabilities {
	return m.capabilities
}

func (m *metadataTTS) SampleRate() int {
	return m.sampleRate
}

func (m *metadataTTS) NumChannels() int {
	return m.numChannels
}

func (m *metadataTTS) Prewarm() {
	m.prewarmCalls++
}

func (m *metadataTTS) Close() error {
	m.closed = true
	return nil
}

func (m *metadataTTS) Synthesize(context.Context, string) (ChunkedStream, error) {
	m.synthesizeCalls++
	if m.synthesizeErr != nil {
		return nil, m.synthesizeErr
	}
	if len(m.chunkedStreams) > 0 {
		stream := m.chunkedStreams[0]
		m.chunkedStreams = m.chunkedStreams[1:]
		return stream, nil
	}
	if m.chunked != nil {
		return m.chunked, nil
	}
	return nil, nil
}

func (m *metadataTTS) Stream(context.Context) (SynthesizeStream, error) {
	m.streamCalls++
	if len(m.streamErrs) > 0 {
		err := m.streamErrs[0]
		m.streamErrs = m.streamErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	if m.streamErr != nil {
		return nil, m.streamErr
	}
	if len(m.streams) > 0 {
		stream := m.streams[0]
		m.streams = m.streams[1:]
		return stream, nil
	}
	return m.stream, nil
}

type metadataChunkedStream struct {
	events []*SynthesizedAudio
	index  int
	err    error
	closed bool
}

func (m *metadataChunkedStream) Next() (*SynthesizedAudio, error) {
	if m.index < len(m.events) {
		event := m.events[m.index]
		m.index++
		return event, nil
	}
	if m.err != nil {
		return nil, m.err
	}
	return nil, io.EOF
}

func (m *metadataChunkedStream) Close() error {
	m.closed = true
	return nil
}

type metadataSynthesizeStream struct {
	events []*SynthesizedAudio
	index  int
	err    error
	calls  []string
	closed bool
}

func waitForSynthesizeStreamCalls(t *testing.T, stream *metadataSynthesizeStream, count int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(stream.calls) >= count {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("provider stream calls = %#v, want at least %d", stream.calls, count)
}

func (m *metadataSynthesizeStream) PushText(text string) error {
	m.calls = append(m.calls, "push:"+text)
	return nil
}

func (m *metadataSynthesizeStream) Flush() error {
	m.calls = append(m.calls, "flush")
	return nil
}
func (m *metadataSynthesizeStream) EndInput() error { return m.Flush() }

func (m *metadataSynthesizeStream) Close() error {
	m.closed = true
	return nil
}

func (m *metadataSynthesizeStream) Next() (*SynthesizedAudio, error) {
	if m.index < len(m.events) {
		event := m.events[m.index]
		m.index++
		return event, nil
	}
	if m.err != nil {
		return nil, m.err
	}
	return nil, io.EOF
}

type blockingFailSynthesizeStream struct {
	err     error
	release chan struct{}
}

func (s *blockingFailSynthesizeStream) PushText(string) error {
	return nil
}

func (s *blockingFailSynthesizeStream) Flush() error {
	return nil
}
func (s *blockingFailSynthesizeStream) EndInput() error { return s.Flush() }

func (s *blockingFailSynthesizeStream) Close() error {
	return nil
}

func (s *blockingFailSynthesizeStream) Next() (*SynthesizedAudio, error) {
	<-s.release
	return nil, s.err
}

type failingEndInputSynthesizeStream struct {
	err   error
	ended bool
}

func (s *failingEndInputSynthesizeStream) PushText(string) error {
	return nil
}

func (s *failingEndInputSynthesizeStream) Flush() error {
	return nil
}

func (s *failingEndInputSynthesizeStream) EndInput() error {
	s.ended = true
	return nil
}

func (s *failingEndInputSynthesizeStream) Close() error {
	return nil
}

func (s *failingEndInputSynthesizeStream) Next() (*SynthesizedAudio, error) {
	if !s.ended {
		return nil, errors.New("input not ended")
	}
	return nil, s.err
}

type blockingEndInputSynthesizeStream struct {
	events  []*SynthesizedAudio
	calls   []string
	ended   chan struct{}
	endOnce sync.Once
}

func (s *blockingEndInputSynthesizeStream) PushText(text string) error {
	s.calls = append(s.calls, "push:"+text)
	return nil
}

func (s *blockingEndInputSynthesizeStream) Flush() error {
	s.calls = append(s.calls, "flush")
	return nil
}

func (s *blockingEndInputSynthesizeStream) EndInput() error {
	s.calls = append(s.calls, "end_input")
	s.endOnce.Do(func() {
		close(s.ended)
	})
	return nil
}

func (s *blockingEndInputSynthesizeStream) Close() error {
	s.endOnce.Do(func() {
		close(s.ended)
	})
	return nil
}

func (s *blockingEndInputSynthesizeStream) Next() (*SynthesizedAudio, error) {
	<-s.ended
	if len(s.events) == 0 {
		return nil, io.EOF
	}
	ev := s.events[0]
	s.events = s.events[1:]
	return ev, nil
}

type finalFrameThenBlockingSynthesizeStream struct {
	frame   *model.AudioFrame
	closeCh chan struct{}
	closed  bool
	index   int
}

func newFinalFrameThenBlockingSynthesizeStream(frame *model.AudioFrame) *finalFrameThenBlockingSynthesizeStream {
	return &finalFrameThenBlockingSynthesizeStream{
		frame:   frame,
		closeCh: make(chan struct{}),
	}
}

func (s *finalFrameThenBlockingSynthesizeStream) PushText(string) error {
	return nil
}

func (s *finalFrameThenBlockingSynthesizeStream) Flush() error {
	return nil
}
func (s *finalFrameThenBlockingSynthesizeStream) EndInput() error { return s.Flush() }

func (s *finalFrameThenBlockingSynthesizeStream) Close() error {
	if !s.closed {
		s.closed = true
		close(s.closeCh)
	}
	return nil
}

func (s *finalFrameThenBlockingSynthesizeStream) Next() (*SynthesizedAudio, error) {
	if s.index == 0 {
		s.index++
		return &SynthesizedAudio{IsFinal: true, Frame: s.frame}, nil
	}
	<-s.closeCh
	return nil, io.EOF
}
