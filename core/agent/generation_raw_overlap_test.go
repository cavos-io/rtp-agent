package agent

import (
	"testing"

	"github.com/cavos-io/rtp-agent/library/telemetry"
)

// A raw non-streaming provider, as agent-worker passes OpenAI TTS: every reply
// wraps the same provider, and overlapping replies must still count each
// provider request once.
func TestPerformTTSInferenceDoesNotInflateTokensWhenRepliesOverlapOnRawProvider(t *testing.T) {
	for run := 0; run < 20; run++ {
		provider := &tokenReportingTTS{}
		results := make(chan *telemetry.TTSMetrics, 2)
		for i := 0; i < 2; i++ {
			go func() { results <- runTokenReplyThroughAdapter(t, provider) }()
		}
		var input, output, total int
		for i := 0; i < 2; i++ {
			metrics := <-results
			if metrics == nil {
				return
			}
			input += metrics.InputTokens
			output += metrics.OutputTokens
			total += metrics.TotalTokens
		}
		if input != 28 || output != 1000 || total != 1028 {
			t.Fatalf("run %d: raw provider, tokens over both replies = %d/%d/%d, want 28/1000/1028", run, input, output, total)
		}
	}
}
