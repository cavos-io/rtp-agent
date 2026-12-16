package tts

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cavos-io/rtp-agent/library/telemetry"
)

// pausingTTS blocks its unsubscribe functions after they were called and before
// they remove the handler, so a test can act in that gap.
type pausingTTS struct {
	*fakeStreamAdapterTTS
	paused  chan struct{}
	release chan struct{}
}

func (p *pausingTTS) OnMetricsCollected(handler TTSMetricsHandler) func() {
	unsubscribe := p.fakeStreamAdapterTTS.OnMetricsCollected(handler)
	var once sync.Once
	return func() {
		once.Do(func() {
			select {
			case p.paused <- struct{}{}:
				<-p.release
			default:
			}
			unsubscribe()
		})
	}
}

// A reply can subscribe in the gap between the last unsubscribe releasing the
// adapter's provider subscription and the provider removing its handler.
func TestStreamAdapterCountsProviderMetricOnceAcrossSubscriptionHandoff(t *testing.T) {
	provider := &pausingTTS{fakeStreamAdapterTTS: &fakeStreamAdapterTTS{}, paused: make(chan struct{}, 1), release: make(chan struct{})}
	adapter := NewStreamAdapter(provider)

	unsubscribeA := adapter.OnMetricsCollected(func(*telemetry.TTSMetrics) {})
	done := make(chan struct{})
	go func() { unsubscribeA(); close(done) }()
	<-provider.paused // A released the last subscription and is stuck before removing the provider handler.

	var received atomic.Int64
	adapter.OnMetricsCollected(func(*telemetry.TTSMetrics) { received.Add(1) })
	provider.EmitMetricsCollected(&telemetry.TTSMetrics{RequestID: "req", InputTokens: 7})

	close(provider.release)
	<-done
	if got := received.Load(); got != 1 {
		t.Fatalf("new subscriber received %d copies of one provider metric, want 1", got)
	}
}
