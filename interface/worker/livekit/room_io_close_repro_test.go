package livekit

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cavos-io/rtp-agent/core/agent"
	"github.com/cavos-io/rtp-agent/core/llm"
)

func stopSession(t *testing.T, session *agent.AgentSession) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := session.Stop(ctx); err != nil {
		t.Fatalf("Stop error = %v", err)
	}
}

func assistantMessages(session *agent.AgentSession) []*llm.ChatMessage {
	var out []*llm.ChatMessage
	for _, msg := range session.ChatCtx.Messages() {
		if msg.Role == llm.ChatRoleAssistant {
			out = append(out, msg)
		}
	}
	return out
}

func TestStopCommitsPlayedPrefixOfSay(t *testing.T) {
	for name, chunk := range map[string]time.Duration{"20ms frames": 20 * time.Millisecond, "1s chunks": time.Second, "single 4s chunk": 4 * time.Second} {
		t.Run(name, func(t *testing.T) {
			h := newInterruptHarness(t, chunk, 4*time.Second, agent.AgentSessionOptions{})
			full := "A " + strings.Repeat("kata ", 40)
			handle := h.say(t, full)
			h.waitEncoded(t, 'A', time.Second)

			stopSession(t, h.session)
			waitHandle(t, handle)

			stored := assistantText(handle)
			if stored == "" || !strings.HasPrefix(full, stored) || len(stored) > len(full)/2 {
				t.Fatalf("stored %q (%d of %d chars) after encoding %v of 4s", stored, len(stored), len(full), h.enc.encoded('A', time.Time{}))
			}
			msgs := assistantMessages(h.session)
			if len(msgs) != 1 || !msgs[0].Interrupted {
				t.Fatalf("ChatCtx assistant messages = %d (want 1, interrupted)", len(msgs))
			}
		})
	}
}

func TestStopCommitsPlayedPrefixOfLLMReply(t *testing.T) {
	h := newLLMReplyHarness(t, 2*time.Second, reproReplyDur, reproReply)
	handle, err := h.session.GenerateReply(context.Background(), "halo")
	if err != nil {
		t.Fatalf("GenerateReply error = %v", err)
	}
	h.waitEncodedAll(t, 3*time.Second)

	stopSession(t, h.session)
	waitHandle(t, handle)

	stored, encoded := assistantText(handle), h.enc.encodedAll(time.Time{})
	t.Logf("encoded %v, stored %q", encoded, stored)
	if stored == "" || !strings.HasPrefix(reproReply, stored) {
		t.Fatalf("stored %q, want a non-empty prefix of the reply", stored)
	}
	heard := float64(encoded) / float64(reproReplyDur)
	share := float64(len(stored)) / float64(len(reproReply))
	if share > heard+0.25 || share < heard-0.25 {
		t.Fatalf("stored %.0f%% of the text after encoding %.0f%% of the audio", share*100, heard*100)
	}
}

func TestStopStoresNothingForUnheardSpeech(t *testing.T) {
	h := newInterruptHarness(t, 20*time.Millisecond, 4*time.Second, agent.AgentSessionOptions{})
	h.rio.PauseAudioOutput()
	handle := h.say(t, "A "+strings.Repeat("kata ", 40))
	time.Sleep(300 * time.Millisecond)

	stopSession(t, h.session)
	h.rio.ResumeAudioOutput()
	waitHandle(t, handle)

	if got := h.enc.encoded('A', time.Time{}); got != 0 {
		t.Fatalf("encoded %v while paused", got)
	}
	if msgs := assistantMessages(h.session); len(msgs) != 0 {
		t.Fatalf("stored %d assistant messages for unheard speech: %q", len(msgs), msgs[0].TextContent())
	}
}

func TestStopCommitsBeforeTeardownListenersAreCleared(t *testing.T) {
	h := newInterruptHarness(t, 20*time.Millisecond, 4*time.Second, agent.AgentSessionOptions{})
	var mu sync.Mutex
	seen := 0
	h.session.On("conversation_item_added", func(ev agent.Event) {
		e, ok := ev.(*agent.ConversationItemAddedEvent)
		if !ok {
			return
		}
		if msg, ok := e.Item.(*llm.ChatMessage); ok && msg.Role == llm.ChatRoleAssistant {
			mu.Lock()
			seen++
			mu.Unlock()
		}
	})
	handle := h.say(t, "A "+strings.Repeat("kata ", 40))
	h.waitEncoded(t, 'A', time.Second)

	stopSession(t, h.session)
	waitHandle(t, handle)

	mu.Lock()
	defer mu.Unlock()
	if seen != 1 {
		t.Fatalf("listener saw %d assistant items, want 1", seen)
	}
}

func TestStopThenStartCtxCancelCommitsPrefix(t *testing.T) {
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newInterruptHarnessOn(t, runCtx, 20*time.Millisecond, 4*time.Second, agent.AgentSessionOptions{})
	full := "A " + strings.Repeat("kata ", 40)
	handle := h.say(t, full)
	h.waitEncoded(t, 'A', time.Second)

	stopSession(t, h.session)
	cancel()
	waitHandle(t, handle)

	if stored := assistantText(handle); stored == "" || !strings.HasPrefix(full, stored) {
		t.Fatalf("stored %q, want a non-empty prefix", stored)
	}
}

func TestStartCtxCancelBeforeStopDropsInFlightSpeech(t *testing.T) {
	runCtx, cancel := context.WithCancel(context.Background())
	h := newInterruptHarnessOn(t, runCtx, 20*time.Millisecond, 4*time.Second, agent.AgentSessionOptions{})
	handle := h.say(t, "A "+strings.Repeat("kata ", 40))
	h.waitEncoded(t, 'A', time.Second)

	cancel()
	waitHandle(t, handle)
	stopSession(t, h.session)

	if msgs := assistantMessages(h.session); len(msgs) != 0 {
		t.Fatalf("stored %d assistant messages after a plain cancel", len(msgs))
	}
}

func TestConcurrentCloseSoonAndStopCommitPrefix(t *testing.T) {
	for i := 0; i < 5; i++ {
		runCtx, cancel := context.WithCancel(context.Background())
		h := newInterruptHarnessOn(t, runCtx, 20*time.Millisecond, 4*time.Second, agent.AgentSessionOptions{})
		full := "A " + strings.Repeat("kata ", 40)
		handle := h.say(t, full)
		h.waitEncoded(t, 'A', time.Second)

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.session.CloseSoon(agent.CloseReasonParticipantDisconnected)
		}()
		stopSession(t, h.session)
		cancel()
		wg.Wait()
		waitHandle(t, handle)

		if stored := assistantText(handle); stored == "" || !strings.HasPrefix(full, stored) {
			t.Fatalf("iteration %d: stored %q, want a non-empty prefix", i, stored)
		}
	}
}

type openStreamLLM struct {
	scriptedLLM
	toolCall bool
}

func (l *openStreamLLM) Chat(ctx context.Context, _ *llm.ChatContext, _ ...llm.ChatOption) (llm.LLMStream, error) {
	return &openStreamLLMStream{ctx: ctx, toolCall: l.toolCall}, nil
}

type openStreamLLMStream struct {
	ctx      context.Context
	toolCall bool
	sent     int
}

func (s *openStreamLLMStream) Next() (*llm.ChatChunk, error) {
	s.sent++
	if s.sent == 1 {
		return &llm.ChatChunk{Delta: &llm.ChoiceDelta{Content: reproReply, Flush: true}}, nil
	}
	if s.sent == 2 && s.toolCall {
		return &llm.ChatChunk{Delta: &llm.ChoiceDelta{ToolCalls: []llm.FunctionToolCall{{
			Type: "function", Name: "end_call", CallID: "call_end", Arguments: `{}`,
		}}}}, nil
	}
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

func (*openStreamLLMStream) Close() error { return nil }

func TestInterruptDuringOpenLLMStreamStoresHeardPrefix(t *testing.T) {
	cases := map[string]func(t *testing.T, h *interruptHarness){
		"stop": func(t *testing.T, h *interruptHarness) { stopSession(t, h.session) },
		"barge-in": func(t *testing.T, h *interruptHarness) {
			if err := h.session.Interrupt(false); err != nil {
				t.Fatalf("Interrupt error = %v", err)
			}
		},
	}
	for name, interrupt := range cases {
		t.Run(name, func(t *testing.T) {
			h := newLLMHarness(t, &openStreamLLM{}, 20*time.Millisecond, 4*time.Second)
			var mu sync.Mutex
			seen := 0
			h.session.On("conversation_item_added", func(ev agent.Event) {
				e, ok := ev.(*agent.ConversationItemAddedEvent)
				if !ok {
					return
				}
				if msg, ok := e.Item.(*llm.ChatMessage); ok && msg.Role == llm.ChatRoleAssistant {
					mu.Lock()
					seen++
					mu.Unlock()
				}
			})
			handle, err := h.session.GenerateReply(context.Background(), "halo")
			if err != nil {
				t.Fatalf("GenerateReply error = %v", err)
			}
			h.waitEncodedAll(t, time.Second)

			interrupt(t, h)
			waitHandle(t, handle)

			stored := assistantText(handle)
			if stored == "" || !strings.HasPrefix(reproReply, stored) || len(stored) > len(reproReply)/2 {
				t.Fatalf("stored %q (%d of %d chars) after encoding %v", stored, len(stored), len(reproReply), h.enc.encodedAll(time.Time{}))
			}
			msgs := assistantMessages(h.session)
			if len(msgs) != 1 || !msgs[0].Interrupted {
				t.Fatalf("ChatCtx assistant messages = %d (want 1, interrupted)", len(msgs))
			}
			mu.Lock()
			defer mu.Unlock()
			if seen != 1 {
				t.Fatalf("listener saw %d assistant items, want 1", seen)
			}
		})
	}
}

type countingTool struct{ calls atomic.Int32 }

func (*countingTool) ID() string                 { return "end_call" }
func (*countingTool) Name() string               { return "end_call" }
func (*countingTool) Description() string        { return "" }
func (*countingTool) Parameters() map[string]any { return nil }
func (c *countingTool) Execute(context.Context, string) (string, error) {
	c.calls.Add(1)
	return "", nil
}

func TestInterruptDuringOpenLLMStreamSkipsStreamedToolCalls(t *testing.T) {
	h := newLLMHarness(t, &openStreamLLM{toolCall: true}, 20*time.Millisecond, 4*time.Second)
	tool := &countingTool{}
	h.session.Tools = []llm.Tool{tool}
	handle, err := h.session.GenerateReply(context.Background(), "halo")
	if err != nil {
		t.Fatalf("GenerateReply error = %v", err)
	}
	h.waitEncodedAll(t, time.Second)

	if err := h.session.Interrupt(false); err != nil {
		t.Fatalf("Interrupt error = %v", err)
	}
	waitHandle(t, handle)
	time.Sleep(200 * time.Millisecond)

	if stored := assistantText(handle); stored == "" || !strings.HasPrefix(reproReply, stored) {
		t.Fatalf("stored %q, want a non-empty prefix", stored)
	}
	if got := tool.calls.Load(); got != 0 {
		t.Fatalf("tool executed %d times from an interrupted, still-open stream", got)
	}
}
