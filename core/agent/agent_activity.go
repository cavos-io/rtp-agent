package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cavos-io/rtp-agent/core/llm"
	"github.com/cavos-io/rtp-agent/core/stt"
	"github.com/cavos-io/rtp-agent/core/tts"
	"github.com/cavos-io/rtp-agent/core/vad"
	"github.com/cavos-io/rtp-agent/library/telemetry"
	"github.com/cavos-io/rtp-agent/library/tokenize"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var (
	ErrSpeechSchedulingPaused = errors.New("cannot schedule new speech, the speech scheduling is draining/pausing, the speech will be cancelled")
	errAgentActivityClosed    = errors.New("agent activity closed")
)

const agentInstructionsMessageID = "lk.agent_task.instructions"

const (
	modelNameMetricKey     = "model_name"
	modelProviderMetricKey = "model_provider"
)

type instructionUpdatingAssistant interface {
	UpdateInstructions(context.Context, string) error
}

type toolUpdatingAssistant interface {
	UpdateTools(context.Context) error
}

type chatContextUpdatingAssistant interface {
	UpdateChatContext(context.Context, *llm.ChatContext) error
}

type realtimeAudioCommitter interface {
	CommitAudio() error
}

type realtimeAudioClearer interface {
	ClearAudio() error
}

type realtimeInterrupter interface {
	Interrupt() error
}

type eotMetricsCollector interface {
	OnMetricsCollected(func(*telemetry.EOTInferenceMetrics)) func()
}

type llmMetricsCollector interface {
	OnMetricsCollected(llm.LLMMetricsHandler) func()
}

type llmErrorCollector interface {
	OnError(llm.LLMErrorHandler) func()
}

type ttsMetricsCollector interface {
	OnMetricsCollected(tts.TTSMetricsHandler) func()
}

type sttMetricsCollector interface {
	OnMetricsCollected(stt.STTMetricsHandler) func()
}

type sttErrorCollector interface {
	OnError(stt.STTErrorHandler) func()
}

type ttsErrorCollector interface {
	OnError(tts.TTSErrorHandler) func()
}

type EndOfTurnInfo struct {
	eouSource              string
	eouTrace               *eouTraceAttempt
	detachedSpan           trace.Span
	detectorCommitted      bool
	SkipReply              bool
	ReplyAlreadyGenerated  bool
	GenerateReplyAfterHook bool
	NewTranscript          string
	Language               string
	TranscriptConfidence   float64
	EndOfTurnDelay         float64
	EndOfTurnDelaySet      bool
	TranscriptionDelay     float64
	TranscriptionDelaySet  bool
	StartedSpeakingAt      *float64
	StoppedSpeakingAt      *float64

	FromInterimFallback bool

	endpointingNotBefore time.Time
	finalPrefixSeq       uint64
	sttRequestIDs        []string
	sttEvents            []sttTraceEvent
	manualCommit         bool
	lateFinals           *lateFinalTurn
}

// AgentActivity handles the internal event loops, I/O processing, and
// speech generation queue for an Agent.
type AgentActivity struct {
	AgentIntf        AgentInterface
	Agent            *Agent
	Session          *AgentSession
	agentStateMu     sync.Mutex
	agentStateEvents <-chan AgentStateChangedEvent

	currentSpeech  *SpeechHandle
	speechQueue    []scheduledSpeech
	nextSpeechSeq  uint64
	lastSpeechDone time.Time
	queueMu        sync.Mutex
	queueUpdatedCh chan struct{}

	schedulingPaused   bool
	schedulingDraining bool
	schedulingStarted  bool
	startedCh          chan struct{}
	startedOnce        sync.Once

	sttEOSReceived bool
	speaking       bool
	speakingMu     sync.RWMutex
	// Serializes speech boundaries with false-interruption resolution and adaptive verdicts.
	speechBoundaryMu             sync.Mutex
	interruptionDetected         bool
	adaptiveInterruptionStream   InterruptionStream
	adaptivePipeline             *PipelineAgent
	adaptiveInterruptionFailed   atomic.Bool
	adaptiveOverlapPending       atomic.Bool
	adaptiveOverlapStartedAt     atomic.Int64
	adaptiveBackchannelConfirmed atomic.Bool
	overlapSpeechEnded           bool
	manualTurnCommitted          bool
	userTurnSeq                  uint64

	interimCommittedTurn bool
	committedSpeechSeq   uint64
	lateFinalPendingSeq  uint64
	lateFinalQueue       []queuedLateFinal

	providerUnsubscribes []func()
	registeredTools      []llm.Tool

	userTurnMu                       sync.Mutex
	userTurnUpdatedCh                chan struct{}
	pendingInterimTranscript         string
	pendingInterimLanguage           string
	pendingInterimSpeakerID          string
	pendingInterimConfidence         float64
	pendingPreflightTranscript       string
	pendingPreflightConfidence       float64
	deferredEndpointingEnd           *float64
	userTurnCompletionMu             sync.Mutex
	userTurnCompletionSeq            uint64
	commitUserTurnMu                 sync.Mutex
	commitUserTurnCancel             context.CancelFunc
	commitUserTurnSeq                uint64
	commitUserTurnActive             int
	userTurnHookActive               int
	pendingUserTranscript            string
	pendingUserLanguage              string
	pendingTranscriptConfidence      float64
	pendingTranscriptConfidenceSum   float64
	pendingTranscriptConfidenceCount int
	pendingUserTranscriptPresent     bool
	pendingReplayedFinal             bool
	lastFinalTranscriptTime          time.Time
	emptyFinalSeq                    uint64
	finalTranscriptSeq               uint64
	lastUserLanguage                 string
	pendingStartedSpeakingAt         *float64
	pendingStoppedSpeakingAt         *float64
	pendingTranscriptionDelay        float64
	pendingTranscriptionDelaySet     bool
	pendingSTTRequestIDs             []string
	pendingSTTEvents                 []sttTraceEvent
	flushedSegment                   *flushedSpeechSegment
	flushedSegments                  []*flushedSpeechSegment
	sttTraceClosed                   bool
	realtimeUserTurnMetrics          map[string]map[string]any
	syntheticEOU                     bool
	syntheticEOUNotBefore            time.Time
	userTurnLimitStartedAt           time.Time
	userTurnLimitTranscript          string
	userTurnLimitWordCount           int

	ctx    context.Context
	cancel context.CancelFunc

	turnTelemetry     turnTelemetry
	sttFlushRequested atomic.Bool
	eouMu             sync.Mutex
	eouCancel         context.CancelFunc
	eouDone           chan struct{}

	userTurnExceededMu     sync.Mutex
	userTurnExceededLocked bool

	preemptiveMu                 sync.Mutex
	preemptiveGeneration         *preemptiveGeneration
	preemptiveGenerationCount    int
	userTurnStartedAt            time.Time
	userSpeechStartedAt          time.Time
	userSpeechStoppedAt          time.Time
	ignoreUserTranscriptUntil    time.Time
	endOnlyTranscriptCutoff      time.Time
	refreshEndOnlyCutoff         bool
	heldSTTEvents                []*stt.SpeechEvent
	holdSTTWhileAgentSpeaking    bool
	adaptiveAgentSpeechStartedAt time.Time
	adaptiveActiveVADStartedAt   time.Time
	adaptiveBackchannelSegments  []adaptiveBackchannelSegment
	adaptiveVADOwned             atomic.Bool

	backchannelBoundaryMu    sync.Mutex
	backchannelBoundaryUntil time.Time
	audioActivityDisabled    bool

	falseInterruptionMu       sync.Mutex
	pausedSpeech              *pausedSpeechInfo
	falseInterruptionTimer    *time.Timer
	falseInterruptionTimerSeq uint64
	// Guarded by userTurnMu; retained until the next onset or accepted text.
	resolvedEmptyTurn  *resolvedEmptyUserTurn
	agentSpeechEndedAt time.Time

	userTurnExceededCancel context.CancelFunc
	userTurnExceededSeq    uint64
}

func NewAgentActivity(agentIntf AgentInterface, session *AgentSession) *AgentActivity {
	return newAgentActivity(agentIntf, session, nil)
}

func newAgentActivity(agentIntf AgentInterface, session *AgentSession, parentCtx context.Context) *AgentActivity {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)
	activity := &AgentActivity{
		AgentIntf:         agentIntf,
		Agent:             agentIntf.GetAgent(),
		Session:           session,
		speechQueue:       make([]scheduledSpeech, 0),
		queueUpdatedCh:    make(chan struct{}, 1),
		startedCh:         make(chan struct{}),
		userTurnUpdatedCh: make(chan struct{}, 1),
		ctx:               ctx,
		cancel:            cancel,
	}
	activity.Agent.activity = activity
	if session != nil && session.Options.InterruptionMode == InterruptionModeAdaptive {
		if pipeline, ok := session.Assistant.(*PipelineAgent); ok {
			activity.adaptivePipeline = pipeline
		}
	}
	return activity
}

type scheduledSpeech struct {
	speech   *SpeechHandle
	priority int
	seq      uint64
}

type pausedSpeechInfo struct {
	handle            *SpeechHandle
	agentState        AgentState
	timeout           time.Duration
	awaitedTranscript bool
}

// A resumed interruption is provisional: a delayed transcript can still claim it.
type resolvedEmptyUserTurn struct {
	startedAt  time.Time
	resolvedAt time.Time
	span       trace.Span
}

type inputTranscriptionClearer interface {
	ClearInputTranscription() error
}

type preemptiveGeneration struct {
	speech     *SpeechHandle
	transcript string
	chatCtx    *llm.ChatContext
	toolsKey   string
	toolChoice llm.ToolChoice
	createdAt  time.Time
}

func (a *AgentActivity) Start() { a.startWithContext(a.ctx) }

func (a *AgentActivity) startWithContext(ctx context.Context) {
	a.applyDetectorEndpointingDefaults()
	a.Session.turnStream.activate(a)
	startCtx, startSpan := telemetry.StartSpan(ctx, "start_agent_activity", trace.WithAttributes(
		attribute.String(telemetry.AttrAgentLabel, a.Agent.Label()),
	))
	defer startSpan.End()
	if err := a.recordInitialConfiguration(); err != nil {
		a.Session.Logger().Errorw("failed to record initial agent configuration", err)
	}
	a.bindPipelineChatContext()
	if collector, ok := a.Agent.TurnDetector.(eotMetricsCollector); ok {
		unsubscribe := collector.OnMetricsCollected(func(metrics *telemetry.EOTInferenceMetrics) {
			a.OnMetricsCollected(metrics)
		})
		a.providerUnsubscribes = append(a.providerUnsubscribes, unsubscribe)
	}
	if a.Session != nil && a.Session.LLM != nil {
		if collector, ok := a.Session.LLM.(llmMetricsCollector); ok {
			unsubscribe := collector.OnMetricsCollected(func(metrics *telemetry.LLMMetrics) {
				a.OnMetricsCollected(metrics)
			})
			a.providerUnsubscribes = append(a.providerUnsubscribes, unsubscribe)
		}
		if collector, ok := a.Session.LLM.(llmErrorCollector); ok {
			unsubscribe := collector.OnError(func(err *llm.LLMError) {
				a.OnError(err, a.Session.LLM)
			})
			a.providerUnsubscribes = append(a.providerUnsubscribes, unsubscribe)
		}
	}
	if a.Session != nil && a.Session.TTS != nil {
		if collector, ok := a.Session.TTS.(ttsErrorCollector); ok {
			unsubscribe := collector.OnError(func(err tts.TTSError) {
				a.OnError(err, a.Session.TTS)
			})
			a.providerUnsubscribes = append(a.providerUnsubscribes, unsubscribe)
		}
	}
	if a.Session != nil && a.Session.STT != nil {
		if collector, ok := a.Session.STT.(sttMetricsCollector); ok {
			unsubscribe := collector.OnMetricsCollected(func(metrics *telemetry.STTMetrics) {
				a.OnMetricsCollected(metrics)
			})
			a.providerUnsubscribes = append(a.providerUnsubscribes, unsubscribe)
		}
		if collector, ok := a.Session.STT.(sttErrorCollector); ok {
			unsubscribe := collector.OnError(func(err *stt.STTError) {
				a.OnError(err, a.Session.STT)
			})
			a.providerUnsubscribes = append(a.providerUnsubscribes, unsubscribe)
		}
	}
	if a.Session != nil && a.Session.VAD != nil {
		unsubscribe := a.Session.VAD.OnMetricsCollected(func(metrics *telemetry.VADMetrics) {
			a.OnMetricsCollected(metrics)
		})
		a.providerUnsubscribes = append(a.providerUnsubscribes, unsubscribe)
	}
	if a.Session != nil {
		if pipeline, ok := a.Session.Assistant.(*PipelineAgent); ok {
			if pipeline.LLM != nil && !sameProviderInstance(pipeline.LLM, a.Session.LLM) {
				if collector, ok := pipeline.LLM.(llmMetricsCollector); ok {
					unsubscribe := collector.OnMetricsCollected(func(metrics *telemetry.LLMMetrics) {
						a.OnMetricsCollected(metrics)
					})
					a.providerUnsubscribes = append(a.providerUnsubscribes, unsubscribe)
				}
				if collector, ok := pipeline.LLM.(llmErrorCollector); ok {
					llmSource := pipeline.LLM
					unsubscribe := collector.OnError(func(err *llm.LLMError) {
						a.OnError(err, llmSource)
					})
					a.providerUnsubscribes = append(a.providerUnsubscribes, unsubscribe)
				}
			}
			if pipeline.tts != nil && !sameProviderInstance(pipeline.tts, a.Session.TTS) {
				if collector, ok := pipeline.tts.(ttsErrorCollector); ok {
					ttsSource := pipeline.tts
					unsubscribe := collector.OnError(func(err tts.TTSError) {
						a.OnError(err, ttsSource)
					})
					a.providerUnsubscribes = append(a.providerUnsubscribes, unsubscribe)
				}
			}
			if pipeline.stt != nil && !sameProviderInstance(pipeline.stt, a.Session.STT) {
				if collector, ok := pipeline.stt.(sttMetricsCollector); ok {
					unsubscribe := collector.OnMetricsCollected(func(metrics *telemetry.STTMetrics) {
						a.OnMetricsCollected(metrics)
					})
					a.providerUnsubscribes = append(a.providerUnsubscribes, unsubscribe)
				}
				if collector, ok := pipeline.stt.(sttErrorCollector); ok {
					sttSource := pipeline.stt
					unsubscribe := collector.OnError(func(err *stt.STTError) {
						a.OnError(err, sttSource)
					})
					a.providerUnsubscribes = append(a.providerUnsubscribes, unsubscribe)
				}
			}
			if pipeline.vad != nil && !sameProviderInstance(pipeline.vad, a.Session.VAD) {
				unsubscribe := pipeline.vad.OnMetricsCollected(func(metrics *telemetry.VADMetrics) {
					a.OnMetricsCollected(metrics)
				})
				a.providerUnsubscribes = append(a.providerUnsubscribes, unsubscribe)
			}
		}
	}
	if a.Session != nil {
		a.Session.mu.Lock()
		a.Session.onEnterDepth++
		a.Session.mu.Unlock()
	}
	func() {
		_, onEnterSpan := telemetry.StartSpan(startCtx, "on_enter", trace.WithAttributes(
			attribute.String(telemetry.AttrAgentLabel, a.Agent.Label()),
		))
		defer onEnterSpan.End()
		defer func() {
			if a.Session != nil {
				a.Session.mu.Lock()
				if a.Session.onEnterDepth > 0 {
					a.Session.onEnterDepth--
				}
				a.Session.mu.Unlock()
			}
		}()
		a.AgentIntf.OnEnter()
	}()
	a.queueMu.Lock()
	a.schedulingStarted = true
	a.queueMu.Unlock()
	go a.schedulingTask()
	a.startedOnce.Do(func() { close(a.startedCh) })
}

func (a *AgentActivity) Stop() { a.stopWithContext(a.ctx) }

func (a *AgentActivity) stopWithContext(ctx context.Context) {
	a.turnTelemetry.finishCurrent("dropped", time.Time{})
	ctx, drainSpan := telemetry.StartSpan(ctx, "drain_agent_activity", trace.WithAttributes(attribute.String(telemetry.AttrAgentLabel, a.Agent.Label())))
	defer drainSpan.End()
	a.stopActivity(ctx)
}

func (a *AgentActivity) stopActivity(ctx context.Context) {
	a.turnTelemetry.finishCurrent("dropped", time.Time{})
	a.Session.turnStream.deactivate(a)
	a.discardFlushedSegments(nil)
	a.finishIncompleteSTTTurn(a.closeSTTEventTrace())
	func() {
		_, span := telemetry.StartSpan(ctx, "on_exit", trace.WithAttributes(
			attribute.String(telemetry.AttrAgentLabel, a.Agent.Label()),
		))
		defer span.End()
		a.AgentIntf.OnExit()
	}()
	for _, unsubscribe := range a.providerUnsubscribes {
		unsubscribe()
	}
	a.providerUnsubscribes = nil
	a.cancel()
	a.queueMu.Lock()
	a.schedulingPaused = true
	a.schedulingDraining = false
	a.schedulingStarted = false
	a.queueMu.Unlock()
	select {
	case a.queueUpdatedCh <- struct{}{}:
	default:
	}
	if a.Agent.activity == a {
		a.Agent.activity = nil
	}
}

func sameProviderInstance(left, right any) bool {
	if left == nil || right == nil {
		return false
	}
	leftValue := reflect.ValueOf(left)
	rightValue := reflect.ValueOf(right)
	if !leftValue.IsValid() || !rightValue.IsValid() || leftValue.Type() != rightValue.Type() {
		return false
	}
	if !leftValue.Type().Comparable() {
		return false
	}
	return leftValue.Interface() == rightValue.Interface()
}

func (a *AgentActivity) SchedulingPaused() bool {
	if a == nil {
		return false
	}
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return a.schedulingPaused
}

func (a *AgentActivity) PauseScheduling() {
	if a == nil {
		return
	}
	a.queueMu.Lock()
	a.schedulingPaused = true
	a.queueMu.Unlock()

	select {
	case a.queueUpdatedCh <- struct{}{}:
	default:
	}
}

func (a *AgentActivity) ResumeScheduling() {
	if a == nil {
		return
	}
	a.queueMu.Lock()
	a.schedulingPaused = false
	a.schedulingDraining = false
	a.queueMu.Unlock()

	select {
	case a.queueUpdatedCh <- struct{}{}:
	default:
	}
}

func (a *AgentActivity) CurrentSpeech() *SpeechHandle {
	if a == nil {
		return nil
	}
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return a.currentSpeech
}

func (a *AgentActivity) uninterruptibleSpeechActive() bool {
	if a == nil {
		return false
	}
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return a.currentSpeech != nil &&
		!a.currentSpeech.IsDone() &&
		!a.currentSpeech.IsInterrupted() &&
		!a.currentSpeech.AllowInterruptions
}

func (a *AgentActivity) Tools() []interface{} {
	if a == nil || a.Agent == nil {
		return nil
	}
	if len(a.registeredTools) > 0 {
		tools := make([]interface{}, 0, len(a.registeredTools))
		for _, tool := range a.registeredTools {
			tools = append(tools, tool)
		}
		return tools
	}
	capacity := len(a.Agent.Tools)
	if a.Session != nil {
		capacity += len(a.Session.Tools)
	}
	tools := make([]interface{}, 0, capacity)
	if a.Session != nil {
		for _, tool := range a.Session.Tools {
			tools = append(tools, tool)
		}
	}
	for _, tool := range a.Agent.Tools {
		tools = append(tools, tool)
	}
	if hasCancellableTool(tools) {
		tools = append(tools, cancelTaskTool{}, getRunningTasksTool{})
	}
	return tools
}

func (a *AgentActivity) AllowInterruptions() bool {
	if a == nil {
		return false
	}
	if a.Session != nil {
		return a.Session.defaultAllowInterruptions()
	}
	if a.Agent != nil && (a.Agent.AllowInterruptionsSet || a.Agent.AllowInterruptions) {
		return a.Agent.AllowInterruptions
	}
	return false
}

func (a *AgentActivity) InterruptionEnabled() bool {
	if a == nil || !a.AllowInterruptions() {
		return false
	}
	switch a.turnDetectionMode() {
	case TurnDetectionModeManual, TurnDetectionModeRealtimeLLM:
		return false
	case "":
		return a.hasVADModel()
	default:
		return true
	}
}

func (a *AgentActivity) EndpointingOpts() EndpointingOptions {
	opts := EndpointingOptions{
		MinDelay: 0.5,
		MaxDelay: 3.0,
	}
	if a == nil {
		return opts
	}
	if a.Session != nil {
		opts.Mode = a.Session.Options.EndpointingMode
		if a.Session.Options.MinEndpointingDelay > 0 {
			opts.MinDelay = a.Session.Options.MinEndpointingDelay
		}
		if a.Session.Options.MaxEndpointingDelay > 0 {
			opts.MaxDelay = a.Session.Options.MaxEndpointingDelay
		}
		if endpointing := a.endpointing(); endpointing != nil {
			opts.MinDelay = endpointing.MinDelay()
			opts.MaxDelay = endpointing.MaxDelay()
		}
	}
	if a.Agent != nil {
		if a.Agent.MinEndpointingDelay > 0 {
			opts.MinDelay = a.Agent.MinEndpointingDelay
		}
		if a.Agent.MaxEndpointingDelay > 0 {
			opts.MaxDelay = a.Agent.MaxEndpointingDelay
		}
	}
	return opts
}

func (a *AgentActivity) recordInitialConfiguration() error {
	chatCtxMu := a.Agent.chatContextMutex()
	chatCtxMu.Lock()
	defer chatCtxMu.Unlock()
	if a.Agent.ChatCtx == nil {
		a.Agent.ChatCtx = llm.NewChatContext()
	}
	if a.Session != nil && a.Session.ChatCtx == nil {
		a.Session.ChatCtx = llm.NewChatContext()
	}

	instructions := agentInstructionVariants(a.Agent)
	if err := updateAgentInstructionsMessage(a.Agent.ChatCtx, instructions, instructions != nil); err != nil {
		return err
	}

	tools := a.Tools()
	if a.Session != nil {
		registeredTools, err := sessionRegisteredTools(context.Background(), a.Session)
		if err != nil {
			return err
		}
		a.registeredTools = append([]llm.Tool(nil), registeredTools...)
		tools = agentToolsAsInterfaces(registeredTools)
	}
	toolNames := sortedAgentFunctionToolNames(tools)
	if instructions == nil && len(toolNames) == 0 {
		return nil
	}

	instructionText := agentInstructionsText(a.Agent)
	configUpdate := &llm.AgentConfigUpdate{
		Instructions: stringPtrIfNotEmpty(instructionText),
		ToolsAdded:   toolNames,
		CreatedAt:    time.Now(),
	}
	a.Agent.ChatCtx.Insert(configUpdate)
	if a.Session != nil {
		a.Session.ChatCtx.Insert(configUpdate)
	}
	return nil
}

func (a *AgentActivity) Interrupt(force bool) error {
	return a.interrupt(force, true)
}

func (a *AgentActivity) interrupt(force bool, cancelPreemptive bool) error {
	interrupted, err := a.interruptHandles(force, cancelPreemptive)
	if err != nil {
		return err
	}

	for _, speech := range interrupted {
		if err := speech.Wait(a.ctx); err != nil {
			return err
		}
	}

	return nil
}

func (a *AgentActivity) interruptHandles(force bool, cancelPreemptive bool) ([]*SpeechHandle, error) {
	if cancelPreemptive {
		a.cancelPreemptiveGeneration()
	}

	a.queueMu.Lock()
	interrupted := make([]*SpeechHandle, 0, len(a.speechQueue)+1)
	if a.currentSpeech != nil {
		if err := a.currentSpeech.Interrupt(force); err != nil {
			a.queueMu.Unlock()
			return nil, err
		}
		interrupted = append(interrupted, a.currentSpeech)
	}
	for _, queued := range a.speechQueue {
		if err := queued.speech.Interrupt(force); err != nil {
			a.queueMu.Unlock()
			return nil, err
		}
		interrupted = append(interrupted, queued.speech)
	}
	a.queueMu.Unlock()

	if a.Session != nil {
		a.Session.mu.Lock()
		assistant := a.Session.Assistant
		a.Session.mu.Unlock()
		if interrupter, ok := assistant.(realtimeInterrupter); ok {
			if err := interrupter.Interrupt(); err != nil {
				return nil, err
			}
		}
	}

	return interrupted, nil
}

func (a *AgentActivity) WaitForInactive(ctx context.Context) error {
	for {
		a.processQueue()
		active := a.activeSpeechHandles()
		if len(active) == 0 {
			waitedForStart, err := a.waitForStartIfNeeded(ctx)
			if err != nil {
				return err
			}
			if waitedForStart {
				continue
			}
			if done, ok := a.pendingEOUDetection(); ok {
				select {
				case <-done:
				case <-a.ctx.Done():
					return errAgentActivityClosed
				case <-ctx.Done():
					return ctx.Err()
				}
				continue
			}
			if a.pendingUserTurnCompletion() {
				select {
				case <-a.userTurnUpdated():
				case <-a.ctx.Done():
					return errAgentActivityClosed
				case <-ctx.Done():
					return ctx.Err()
				}
				continue
			}
			if !a.isUserSpeaking() {
				return nil
			}
			select {
			case <-a.userTurnUpdated():
			case <-a.ctx.Done():
				return errAgentActivityClosed
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		for _, speech := range active {
			select {
			case <-speech.currentGenerationDone():
			case <-speech.doneCh:
			case <-a.ctx.Done():
				return errAgentActivityClosed
			case <-ctx.Done():
				return ctx.Err()
			}
			a.processQueue()
		}
	}
}

func (a *AgentActivity) waitForStartIfNeeded(ctx context.Context) (bool, error) {
	if a == nil || a.hasStarted() || a.Session == nil {
		return false, nil
	}
	if ctx.Value(drainIdleContextKey{}) == true {
		return false, nil
	}
	a.Session.mu.Lock()
	started := a.Session.started && !a.Session.closing && a.Session.activity == a
	a.Session.mu.Unlock()
	if !started {
		return false, nil
	}
	select {
	case <-a.startedCh:
		return true, nil
	case <-a.ctx.Done():
		return false, errAgentActivityClosed
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (a *AgentActivity) hasStarted() bool {
	if a == nil {
		return true
	}
	select {
	case <-a.startedCh:
		return true
	default:
		return false
	}
}

func (a *AgentActivity) activeSpeechHandles() []*SpeechHandle {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()

	active := make([]*SpeechHandle, 0, len(a.speechQueue)+1)
	if a.currentSpeech != nil && !a.currentSpeech.IsDone() && !a.currentSpeech.generationSettled() {
		active = append(active, a.currentSpeech)
	}
	for _, queued := range a.speechQueue {
		if !queued.speech.IsDone() {
			active = append(active, queued.speech)
		}
	}
	return active
}

func (a *AgentActivity) userTurnUpdated() <-chan struct{} {
	if a == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	a.userTurnMu.Lock()
	defer a.userTurnMu.Unlock()
	return a.userTurnUpdatedCh
}

func (a *AgentActivity) pendingEOUDetection() (<-chan struct{}, bool) {
	if a == nil {
		return nil, false
	}
	a.eouMu.Lock()
	defer a.eouMu.Unlock()
	if a.eouDone == nil {
		return nil, false
	}
	return a.eouDone, true
}

func (a *AgentActivity) pendingUserTurnCompletion() bool {
	if a == nil {
		return false
	}
	a.commitUserTurnMu.Lock()
	defer a.commitUserTurnMu.Unlock()
	return a.commitUserTurnActive > 0
}

func (a *AgentActivity) OnUserTurnExceeded(ev UserTurnExceededEvent) {
	a.queueMu.Lock()
	schedulingPaused := a.schedulingPaused
	a.queueMu.Unlock()
	if schedulingPaused {
		a.Session.Logger().Warnw("skipping user turn exceeded, speech scheduling is paused", nil, "num_words", ev.AccumulatedWordCount, "duration", ev.Duration)
		return
	}

	a.userTurnExceededMu.Lock()
	if a.userTurnExceededLocked {
		a.userTurnExceededMu.Unlock()
		return
	}
	if a.userTurnExceededCancel != nil {
		a.userTurnExceededCancel()
	}
	ctx, cancel := context.WithCancel(a.ctx)
	a.userTurnExceededSeq++
	seq := a.userTurnExceededSeq
	a.userTurnExceededCancel = cancel
	a.userTurnExceededMu.Unlock()

	go func() {
		defer func() {
			a.userTurnExceededMu.Lock()
			if a.userTurnExceededSeq == seq {
				a.userTurnExceededCancel = nil
			}
			a.userTurnExceededMu.Unlock()
		}()

		shouldRun, err := a.waitForUserTurnExceededCallback(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}

			a.Session.Logger().Errorw("user turn exceeded wait failed", err)
			return
		}
		if !shouldRun {
			return
		}
		a.queueMu.Lock()
		schedulingPaused = a.schedulingPaused || a.schedulingDraining
		a.queueMu.Unlock()
		if schedulingPaused {
			return
		}
		a.userTurnExceededMu.Lock()
		if a.userTurnExceededSeq != seq || a.userTurnExceededLocked {
			a.userTurnExceededMu.Unlock()
			return
		}
		a.userTurnExceededLocked = true
		a.userTurnExceededCancel = nil
		a.userTurnExceededMu.Unlock()
		defer func() {
			a.userTurnExceededMu.Lock()
			a.userTurnExceededLocked = false
			a.userTurnExceededMu.Unlock()
		}()

		if err := a.AgentIntf.OnUserTurnExceeded(a.ctx, ev); err != nil {
			a.Session.Logger().Errorw("error in OnUserTurnExceeded callback", err)
		}
	}()
}

func (a *AgentActivity) waitForUserTurnExceededCallback(ctx context.Context) (bool, error) {
	if a.Session == nil {
		return true, nil
	}
	if a.Session.AgentStateValue() == AgentStateSpeaking {
		return false, nil
	}
	if len(a.activeSpeechHandles()) == 0 {
		return true, nil
	}

	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	agentStateEvents := a.sessionAgentStateChangedEvents()
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case ev := <-agentStateEvents:
			if ev.NewState == AgentStateSpeaking {
				return false, nil
			}
		case <-ticker.C:
			if a.Session.AgentStateValue() == AgentStateSpeaking {
				return false, nil
			}
			if len(a.activeSpeechHandles()) == 0 {
				return true, nil
			}
		}
	}
}

func (a *AgentActivity) sessionAgentStateChangedEvents() <-chan AgentStateChangedEvent {
	a.agentStateMu.Lock()
	defer a.agentStateMu.Unlock()

	if a.agentStateEvents == nil && a.Session != nil {
		a.agentStateEvents = a.Session.AgentStateChangedEvents()
	}
	return a.agentStateEvents
}

func (a *AgentActivity) UpdateInstructions(ctx context.Context, instructions string) error {
	a.Agent.Instructions = instructions
	a.Agent.InstructionVariants = nil
	configUpdate := &llm.AgentConfigUpdate{
		Instructions: &instructions,
		CreatedAt:    time.Now(),
	}
	chatCtxMu := a.Agent.chatContextMutex()
	chatCtxMu.Lock()
	if a.Agent.ChatCtx == nil {
		a.Agent.ChatCtx = llm.NewChatContext()
	}
	a.Agent.ChatCtx.Insert(configUpdate)
	if err := updateAgentInstructionsMessage(a.Agent.ChatCtx, llm.NewInstructions(instructions), true); err != nil {
		chatCtxMu.Unlock()
		return err
	}
	chatCtxMu.Unlock()
	if a.Session != nil {
		if a.Session.ChatCtx == nil {
			a.Session.ChatCtx = llm.NewChatContext()
		}
		a.Session.ChatCtx.Insert(configUpdate)
	}
	if a.Session != nil {
		if updater, ok := a.Session.Assistant.(instructionUpdatingAssistant); ok {
			return updater.UpdateInstructions(ctx, instructions)
		}
	}
	return nil
}

func (a *AgentActivity) UpdateTools(ctx context.Context, tools []llm.Tool) error {
	for idx, tool := range a.Agent.Tools {
		if isNilAgentTool(tool) {
			return fmt.Errorf("existing agent tool at index %d: nil tool", idx)
		}
	}
	oldToolCtx := llm.EmptyToolContext()
	if err := oldToolCtx.UpdateTools(agentToolsAsInterfaces(a.Agent.Tools)); err != nil {
		return err
	}
	dedupedTools, err := dedupeAgentToolsByID(tools)
	if err != nil {
		return err
	}
	newToolCtx := llm.EmptyToolContext()
	if err := newToolCtx.UpdateTools(agentToolsAsInterfaces(dedupedTools)); err != nil {
		return err
	}
	oldToolNames := agentToolNameSet(a.Agent.Tools)
	newToolNames := agentToolNameSet(dedupedTools)
	toolsAdded, toolsRemoved := agentToolDiff(oldToolNames, newToolNames)
	if !oldToolCtx.Equal(newToolCtx) && len(toolsAdded) == 0 && len(toolsRemoved) == 0 {
		replaced := agentToolNamesIntersection(oldToolNames, newToolNames)
		toolsAdded = replaced
		toolsRemoved = replaced
	}

	a.Agent.Tools = dedupedTools
	if len(toolsAdded) > 0 || len(toolsRemoved) > 0 {
		configUpdate := &llm.AgentConfigUpdate{
			ToolsAdded:   toolsAdded,
			ToolsRemoved: toolsRemoved,
			CreatedAt:    time.Now(),
		}
		chatCtxMu := a.Agent.chatContextMutex()
		chatCtxMu.Lock()
		if a.Agent.ChatCtx == nil {
			a.Agent.ChatCtx = llm.NewChatContext()
		}
		a.Agent.ChatCtx.Insert(configUpdate)
		chatCtxMu.Unlock()
		if a.Session != nil {
			if a.Session.ChatCtx == nil {
				a.Session.ChatCtx = llm.NewChatContext()
			}
			a.Session.ChatCtx.Insert(configUpdate)
		}
	}
	if a.Session != nil {
		if updater, ok := a.Session.Assistant.(toolUpdatingAssistant); ok {
			if err := updater.UpdateTools(ctx); err != nil {
				return err
			}
		}
	}
	chatCtxMu := a.Agent.chatContextMutex()
	chatCtxMu.Lock()
	chatCtx := a.Agent.ChatCtx
	chatCtxMu.Unlock()
	return a.UpdateChatContext(ctx, chatCtx)
}

func (a *AgentActivity) UpdateChatContext(ctx context.Context, chatCtx *llm.ChatContext, excludeInvalidFunctionCalls ...bool) error {
	return a.UpdateChatCtx(ctx, chatCtx, excludeInvalidFunctionCalls...)
}

func (a *AgentActivity) UpdateChatCtx(ctx context.Context, chatCtx *llm.ChatContext, excludeInvalidFunctionCalls ...bool) error {
	excludeInvalid := true
	if len(excludeInvalidFunctionCalls) > 0 {
		excludeInvalid = excludeInvalidFunctionCalls[0]
	}
	if chatCtx == nil {
		chatCtxMu := a.Agent.chatContextMutex()
		chatCtxMu.Lock()
		a.Agent.ChatCtx = llm.NewChatContext()
		if err := updateAgentInstructionsMessage(a.Agent.ChatCtx, agentInstructionVariants(a.Agent), true); err != nil {
			chatCtxMu.Unlock()
			return err
		}
		chatCtxMu.Unlock()
		a.bindPipelineChatContext()
		return a.updateRealtimeChatContext(ctx)
	}
	if !excludeInvalid {
		chatCtxMu := a.Agent.chatContextMutex()
		chatCtxMu.Lock()
		a.Agent.ChatCtx = chatCtx.Copy()
		if err := updateAgentInstructionsMessage(a.Agent.ChatCtx, agentInstructionVariants(a.Agent), true); err != nil {
			chatCtxMu.Unlock()
			return err
		}
		chatCtxMu.Unlock()
		a.bindPipelineChatContext()
		return a.updateRealtimeChatContext(ctx)
	}
	tools := a.Tools()
	if a.Session != nil {
		registeredTools, err := sessionRegisteredTools(ctx, a.Session)
		if err != nil {
			return err
		}
		a.registeredTools = append([]llm.Tool(nil), registeredTools...)
		tools = agentToolsAsInterfaces(registeredTools)
	} else if a.Agent != nil {
		for idx, tool := range a.Agent.Tools {
			if isNilAgentTool(tool) {
				return fmt.Errorf("agent tool at index %d: nil tool", idx)
			}
		}
	}
	chatCtxMu := a.Agent.chatContextMutex()
	chatCtxMu.Lock()
	a.Agent.ChatCtx = chatCtx.Copy(llm.ChatContextCopyOptions{
		Tools: tools,
	})
	if err := updateAgentInstructionsMessage(a.Agent.ChatCtx, agentInstructionVariants(a.Agent), true); err != nil {
		chatCtxMu.Unlock()
		return err
	}
	chatCtxMu.Unlock()
	a.bindPipelineChatContext()
	if err := a.updateRealtimeChatContext(ctx); err != nil {
		return err
	}
	return nil
}

func (a *AgentActivity) UpdateOptions(opts AgentSessionUpdateOptions) error {
	if a == nil || a.Session == nil {
		return nil
	}
	if opts.TurnDetection != nil {
		a.turnTelemetry.finishCurrent("dropped", time.Time{})
		a.cancelPendingEOUDetection()
		a.Session.turnStream.invalidate(a)
		if a.adaptiveInterruptionActive() && !a.InterruptionEnabled() {
			a.releaseAdaptiveTranscripts(time.Time{}, time.Time{})
			a.restoreAudioActivityInterruption()
		}
	}
	updater, ok := a.Session.Assistant.(realtimeOptionsUpdatingAssistant)
	if !ok {
		return nil
	}
	var toolChoice llm.ToolChoice
	if opts.ToolChoice != nil {
		toolChoice = *opts.ToolChoice
	} else {
		toolChoice = a.Session.Options.ToolChoice
	}
	return updater.UpdateOptions(context.Background(), llm.RealtimeSessionOptions{
		ToolChoice:    toolChoice,
		ToolChoiceSet: true,
	})
}

func (a *AgentActivity) cancelPendingEOUDetection() {
	if a == nil {
		return
	}
	a.eouMu.Lock()
	if a.eouCancel != nil {
		a.eouCancel()
		a.eouCancel = nil
	}
	a.eouMu.Unlock()
	a.turnTelemetry.finishCurrent("dropped", time.Time{})
	a.manualTurnCommitted = false
	a.notifyUserTurnUpdated()
}

func (a *AgentActivity) updateRealtimeChatContext(ctx context.Context) error {
	if a.Session == nil {
		return nil
	}
	updater, ok := a.Session.Assistant.(chatContextUpdatingAssistant)
	if !ok {
		return nil
	}
	chatCtx := a.Agent.ChatContext()
	removeAgentInstructionsMessage(chatCtx)
	return updater.UpdateChatContext(ctx, chatCtx)
}

func (a *AgentActivity) bindPipelineChatContext() {
	if a == nil || a.Agent == nil || a.Session == nil {
		return
	}
	pipeline, ok := a.Session.Assistant.(*PipelineAgent)
	if !ok {
		return
	}
	chatCtxMu := a.Agent.chatContextMutex()
	chatCtxMu.Lock()
	pipeline.setChatContext(a.Agent.ChatCtx, chatCtxMu)
	chatCtxMu.Unlock()
}

func (a *AgentActivity) RetrieveChatCtx() *llm.ChatContext {
	if a == nil || a.Agent == nil {
		return llm.NewChatContext().ReadOnly()
	}
	return a.Agent.ChatContext()
}

func agentToolNameSet(tools []llm.Tool) map[string]struct{} {
	names := make(map[string]struct{}, len(tools))
	var addToolNames func([]llm.Tool)
	addToolNames = func(items []llm.Tool) {
		for _, tool := range items {
			if toolset, ok := tool.(llm.Toolset); ok {
				addToolNames(toolset.Tools())
				continue
			}
			if _, providerOnly := tool.(llm.ProviderTool); providerOnly {
				continue
			}
			if name := tool.Name(); name != "" {
				names[name] = struct{}{}
			}
		}
	}
	addToolNames(tools)
	return names
}

func agentToolDiff(oldToolNames map[string]struct{}, newToolNames map[string]struct{}) ([]string, []string) {
	added := make([]string, 0)
	for name := range newToolNames {
		if _, ok := oldToolNames[name]; !ok {
			added = append(added, name)
		}
	}
	removed := make([]string, 0)
	for name := range oldToolNames {
		if _, ok := newToolNames[name]; !ok {
			removed = append(removed, name)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}

func agentToolNamesIntersection(left map[string]struct{}, right map[string]struct{}) []string {
	names := make([]string, 0)
	for name := range left {
		if _, ok := right[name]; ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func sortedAgentToolNames(tools []interface{}) []string {
	if len(tools) == 0 {
		return nil
	}
	names := make([]string, 0, len(tools))
	seen := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		t, ok := tool.(llm.Tool)
		if !ok {
			continue
		}
		name := t.Name()
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	return names
}

func sortedAgentFunctionToolNames(tools []interface{}) []string {
	if len(tools) == 0 {
		return nil
	}
	names := make([]string, 0, len(tools))
	seen := make(map[string]struct{}, len(tools))
	var addToolNames func([]interface{})
	addToolNames = func(items []interface{}) {
		for _, item := range items {
			if toolset, ok := item.(llm.Toolset); ok {
				addToolNames(agentToolsAsInterfaces(toolset.Tools()))
				continue
			}
			tool, ok := item.(llm.Tool)
			if !ok {
				continue
			}
			if _, providerOnly := tool.(llm.ProviderTool); providerOnly {
				continue
			}
			name := tool.Name()
			if name == "" {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	addToolNames(tools)
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	return names
}

func stringPtrIfNotEmpty(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func agentInstructionVariants(agent *Agent) *llm.Instructions {
	if agent == nil {
		return nil
	}
	if agent.InstructionVariants != nil {
		return agent.InstructionVariants
	}
	if agent.Instructions == "" {
		return nil
	}
	return llm.NewInstructions(agent.Instructions)
}

func agentInstructionsText(agent *Agent) string {
	instructions := agentInstructionVariants(agent)
	if instructions == nil {
		return ""
	}
	return instructions.String()
}

func updateAgentInstructionsMessage(chatCtx *llm.ChatContext, instructions *llm.Instructions, addIfMissing bool) error {
	if chatCtx == nil {
		return nil
	}
	if instructions == nil && !addIfMissing {
		return nil
	}
	content := llm.ChatContent{}
	if instructions != nil {
		content.Instructions = instructions
	}
	idx := chatCtx.IndexByID(agentInstructionsMessageID)
	if idx != nil {
		existing, ok := chatCtx.Items[*idx].(*llm.ChatMessage)
		if !ok {
			return errors.New("expected the instructions inside the chat_ctx to be of type 'message'")
		}
		createdAt := existing.CreatedAt
		if createdAt.IsZero() {
			createdAt = time.Now()
		}
		chatCtx.Items[*idx] = &llm.ChatMessage{
			ID:        agentInstructionsMessageID,
			Role:      llm.ChatRoleSystem,
			Content:   []llm.ChatContent{content},
			CreatedAt: createdAt,
		}
		return nil
	}
	if addIfMissing {
		msg := &llm.ChatMessage{
			ID:        agentInstructionsMessageID,
			Role:      llm.ChatRoleSystem,
			Content:   []llm.ChatContent{content},
			CreatedAt: time.Now(),
		}
		chatCtx.Items = append([]llm.ChatItem{msg}, chatCtx.Items...)
	}
	return nil
}

func applyAgentInstructionsModality(chatCtx *llm.ChatContext, modality string) {
	if chatCtx == nil || modality == "" {
		return
	}
	idx := chatCtx.IndexByID(agentInstructionsMessageID)
	if idx == nil {
		return
	}
	msg, ok := chatCtx.Items[*idx].(*llm.ChatMessage)
	if !ok {
		return
	}
	content := make([]llm.ChatContent, len(msg.Content))
	changed := false
	for i, part := range msg.Content {
		if part.Instructions != nil {
			part.Instructions = part.Instructions.AsModality(modality)
			changed = true
		}
		content[i] = part
	}
	if !changed {
		return
	}
	createdAt := msg.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	chatCtx.Items[*idx] = &llm.ChatMessage{
		ID:          msg.ID,
		Role:        msg.Role,
		Content:     content,
		Interrupted: msg.Interrupted,
		CreatedAt:   createdAt,
		Extra:       msg.Extra,
		Metrics:     msg.Metrics,
	}
}

func removeAgentInstructionsMessage(chatCtx *llm.ChatContext) {
	if chatCtx == nil {
		return
	}
	for {
		idx := chatCtx.IndexByID(agentInstructionsMessageID)
		if idx == nil {
			return
		}
		chatCtx.Items = append(chatCtx.Items[:*idx], chatCtx.Items[*idx+1:]...)
	}
}

func (a *AgentActivity) ScheduleSpeech(speech *SpeechHandle, priority int, force bool) error {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()

	if (a.schedulingPaused || a.schedulingDraining) && !force {
		_ = speech.Interrupt(true)
		return ErrSpeechSchedulingPaused
	}

	speech.Priority = priority

	a.speechQueue = append(a.speechQueue, scheduledSpeech{
		speech:   speech,
		priority: priority,
		seq:      a.nextSpeechSeq,
	})
	a.nextSpeechSeq++

	// Notify the scheduling loop
	select {
	case a.queueUpdatedCh <- struct{}{}:
	default:
	}

	speech.MarkScheduled()
	return nil
}

func (a *AgentActivity) schedulingTask() {
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-a.queueUpdatedCh:
			a.processQueue()
		}
	}
}

func (a *AgentActivity) processQueue() {
	a.queueMu.Lock()

	if a.currentSpeech != nil && (a.currentSpeech.IsDone() || a.currentSpeech.generationSettled()) {
		a.currentSpeech = nil
	}
	if len(a.speechQueue) == 0 || a.schedulingPaused || a.currentSpeech != nil {
		a.queueMu.Unlock()
		return
	}

	nextIdx := a.nextSpeechIndexLocked()
	speech := a.speechQueue[nextIdx].speech
	a.speechQueue = append(a.speechQueue[:nextIdx], a.speechQueue[nextIdx+1:]...)

	if speech.IsDone() {
		a.queueMu.Unlock()
		return
	}

	a.currentSpeech = speech
	delay := a.MinConsecutiveSpeechDelay()
	if delay > 0 && !a.lastSpeechDone.IsZero() {
		delay -= time.Since(a.lastSpeechDone)
	}
	var assistant scheduledSpeechAssistant
	if a.Session != nil {
		assistant, _ = a.Session.Assistant.(scheduledSpeechAssistant)
	}
	a.queueMu.Unlock()

	speech.AddDoneCallback(a.OnPipelineReplyDone)
	if assistant != nil {
		go func() {
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-a.ctx.Done():
					timer.Stop()
					return
				case <-speech.doneCh:
					timer.Stop()
					return
				}
			}
			if speech.IsDone() {
				return
			}
			assistant.OnSpeechScheduled(a.ctx, speech)
		}()
	}

	// Run speech completion asynchronously
	go func() {
		// Wait for generation to finish or be interrupted
		<-speech.doneCh

		a.queueMu.Lock()
		if a.currentSpeech == speech {
			a.currentSpeech = nil
		}
		a.lastSpeechDone = time.Now()
		a.queueMu.Unlock()

		// Trigger next
		select {
		case a.queueUpdatedCh <- struct{}{}:
		default:
		}
	}()
}

func (a *AgentActivity) resumeSpeechStep(speech *SpeechHandle) {
	if a == nil || speech == nil {
		return
	}
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	if a.currentSpeech == nil || a.currentSpeech.IsDone() || a.currentSpeech.generationSettled() {
		a.currentSpeech = speech
	}
}

func (a *AgentActivity) MinConsecutiveSpeechDelay() time.Duration {
	if a.Agent != nil && a.Agent.MinConsecutiveSpeechDelay > 0 {
		return time.Duration(a.Agent.MinConsecutiveSpeechDelay * float64(time.Second))
	}
	if a.Session != nil && a.Session.Options.MinConsecutiveSpeechDelay > 0 {
		return time.Duration(a.Session.Options.MinConsecutiveSpeechDelay * float64(time.Second))
	}
	return 0
}

func (a *AgentActivity) UseTTSAlignedTranscript() bool {
	if a == nil {
		return false
	}
	enabled := false
	if a.Session != nil {
		enabled = a.Session.Options.UseTTSAlignedTranscript
	}
	if a.Agent != nil && (a.Agent.UseTTSAlignedTranscriptSet || a.Agent.UseTTSAlignedTranscript) {
		enabled = a.Agent.UseTTSAlignedTranscript
	}
	return enabled
}

func (a *AgentActivity) OnPipelineReplyDone(speech *SpeechHandle) {
	if a == nil || a.Session == nil {
		return
	}
	a.queueMu.Lock()
	if speech != nil && a.currentSpeech == speech && speech.IsDone() {
		a.currentSpeech = nil
	}
	inactive := len(a.speechQueue) == 0 && (a.currentSpeech == nil || a.currentSpeech.IsDone())
	started := a.schedulingStarted
	a.queueMu.Unlock()
	a.resumeFinishedPausedSpeech(speech)
	if inactive {
		a.Session.UpdateAgentState(AgentStateListening)
	}
	if started {
		go a.processQueue()
	}
}

func (a *AgentActivity) OnInputSpeechStarted() {
	a.onInputSpeechStartedAt(nil)
}

func (a *AgentActivity) onInputSpeechStartedAt(at *float64) {
	if a == nil || a.Session == nil {
		return
	}
	startedAt := time.Time{}
	if at != nil && *at > 0 && !math.IsNaN(*at) && !math.IsInf(*at, 0) {
		startedAt = unixSecondsToTime(*at)
		if startedAt.After(time.Now()) {
			startedAt = time.Now()
		}
	}
	a.turnTelemetry.finishCurrent("user_resumed", startedAt)
	a.Session.ensureUserTurnSpan(a.ctx, startedAt)
	if !a.hasVADModel() {
		a.userTurnMu.Lock()
		a.userSpeechStartedAt = time.Time{}
		a.userSpeechStoppedAt = time.Time{}
		a.userSpeechStartedAt = startedAt
		a.userTurnMu.Unlock()
		a.Session.updateUserStateAt(UserStateSpeaking, startedAt)
	}
	go func() {
		if err := a.Interrupt(false); err != nil {
			a.Session.Logger().Errorw("realtime input speech started but current speech is not interruptable", err)
		}
	}()
}

func (a *AgentActivity) OnInputSpeechStopped(ev llm.InputSpeechStoppedEvent) {
	a.onInputSpeechStoppedAt(ev, realtimeSpeechEndAt(&ev, a))
}

func (a *AgentActivity) onInputSpeechStoppedAt(ev llm.InputSpeechStoppedEvent, stoppedAt time.Time) {
	if a == nil || a.Session == nil {
		return
	}
	info := EndOfTurnInfo{}
	a.userTurnMu.Lock()
	if !a.userSpeechStartedAt.IsZero() {
		started := timeToUnixSeconds(a.userSpeechStartedAt)
		info.StartedSpeakingAt = &started
	}
	a.userTurnMu.Unlock()
	if !stoppedAt.IsZero() {
		stopped := timeToUnixSeconds(stoppedAt)
		info.StoppedSpeakingAt = &stopped
	}
	a.beginEOUTrace(a.ctx, info, "stt")
	if !a.hasVADModel() {
		a.userTurnMu.Lock()
		a.userSpeechStoppedAt = stoppedAt
		a.userTurnMu.Unlock()
		a.Session.updateUserStateAt(UserStateListening, stoppedAt)
	}
	if ev.UserTranscriptionEnabled {
		a.Session.EmitUserInputTranscribed(UserInputTranscribedEvent{
			Transcript: "",
			IsFinal:    false,
		})
	}
}

func (a *AgentActivity) OnInputAudioTranscriptionCompleted(ev llm.InputTranscriptionCompleted) {
	if a == nil || a.Session == nil {
		return
	}
	a.Session.EmitUserInputTranscribed(UserInputTranscribedEvent{
		Transcript: ev.Transcript,
		IsFinal:    ev.IsFinal,
	})
	if !ev.IsFinal {
		return
	}

	msg := &llm.ChatMessage{
		ID:   ev.ItemID,
		Role: llm.ChatRoleUser,
		Content: []llm.ChatContent{
			{Text: ev.Transcript},
		},
		CreatedAt: time.Now(),
	}
	a.userTurnMu.Lock()
	msg.Metrics = a.realtimeUserTurnMetrics[ev.ItemID]
	delete(a.realtimeUserTurnMetrics, ev.ItemID)
	a.userTurnMu.Unlock()
	if a.Agent != nil {
		chatCtxMu := a.Agent.chatContextMutex()
		chatCtxMu.Lock()
		if a.Agent.ChatCtx != nil {
			_ = a.Agent.ChatCtx.UpsertItem(msg, llm.ChatContextUpsertOptions{AllowTypeMismatch: true})
		}
		chatCtxMu.Unlock()
	}
	a.Session.mu.Lock()
	span := a.Session.userTurnSpan
	a.Session.mu.Unlock()
	if span != nil {
		span.SetAttributes(attribute.String(telemetry.AttrUserTranscript, ev.Transcript))
	}
	a.Session.EmitConversationItemAdded(msg)
}

func (a *AgentActivity) OnRemoteItemAdded(ev llm.RemoteItemAddedEvent) {
	if a == nil || a.Agent == nil || ev.Item == nil {
		return
	}
	chatCtxMu := a.Agent.chatContextMutex()
	chatCtxMu.Lock()
	defer chatCtxMu.Unlock()
	if a.Agent.ChatCtx == nil {
		return
	}
	item := ev.Item
	if item.GetID() != "" && a.Agent.ChatCtx.GetByID(item.GetID()) != nil {
		return
	}
	lastItemID := ""
	if len(a.Agent.ChatCtx.Items) > 0 {
		lastItemID = a.Agent.ChatCtx.Items[len(a.Agent.ChatCtx.Items)-1].GetID()
	}
	if !ev.PreviousItemIDSet || ev.PreviousItemID == lastItemID {
		a.Agent.ChatCtx.Items = append(a.Agent.ChatCtx.Items, item)
	}
}

func (a *AgentActivity) OnMetricsCollected(metrics telemetry.AgentMetrics) {
	if a == nil || a.Session == nil {
		return
	}
	a.queueMu.Lock()
	currentSpeech := a.currentSpeech
	a.queueMu.Unlock()
	if currentSpeech != nil {
		switch m := metrics.(type) {
		case *telemetry.LLMMetrics:
			m.SpeechID = currentSpeech.ID
		case *telemetry.TTSMetrics:
			m.SpeechID = currentSpeech.ID
		}
	}
	a.Session.EmitMetricsCollected(metrics)
}

func (a *AgentActivity) OnError(err error, source any) {
	if a == nil || a.Session == nil || err == nil {
		return
	}

	if errors.Is(err, context.Canceled) && a.Session.isTearingDown() {
		return
	}

	message, provider, stage := providerErrorLogDetails(source)
	logAgentProviderError(a.Session, message, err, source, provider, stage)
	a.Session.EmitError(ErrorEvent{Error: err, Source: source})
}

func (a *AgentActivity) OnGenerationCreated(ev llm.GenerationCreatedEvent, configure ...func(*SpeechHandle)) (*SpeechHandle, error) {
	if a == nil || a.Session == nil || ev.UserInitiated {
		return nil, nil
	}

	a.queueMu.Lock()
	schedulingBlocked := a.schedulingPaused || a.schedulingDraining
	a.queueMu.Unlock()
	if schedulingBlocked {
		return nil, ErrSpeechSchedulingPaused
	}

	a.turnTelemetry.finishCurrent("committed", time.Time{})
	a.Session.mu.Lock()
	userTurn := a.Session.userTurnSpan
	a.Session.mu.Unlock()
	if userTurn != nil {
		a.Session.finishUserTurnSpan(userTurn)
	}
	handle := newSpeechHandleWithLogger(a.AllowInterruptions(), DefaultInputDetails(), a.Session.Logger())
	handle.Generation.RealtimeGeneration = &ev
	for _, configureHandle := range configure {
		if configureHandle != nil {
			configureHandle(handle)
		}
	}
	a.Session.EmitSpeechCreated(SpeechCreatedEvent{
		UserInitiated: false,
		Source:        "generate_reply",
		SpeechHandle:  handle,
	})
	if err := a.ScheduleSpeech(handle, SpeechPriorityNormal, false); err != nil {
		return handle, err
	}
	return handle, nil
}

func (a *AgentActivity) Drain(ctx context.Context) error {
	if ctx == nil {
		ctx = a.ctx
	}
	ctx, span := telemetry.StartSpan(ctx, "drain_agent_activity", trace.WithAttributes(attribute.String(telemetry.AttrAgentLabel, a.Agent.Label())))
	defer span.End()

	a.queueMu.Lock()
	if a.schedulingPaused {
		a.queueMu.Unlock()
		return nil
	}
	a.schedulingDraining = true
	a.queueMu.Unlock()

	select {
	case a.queueUpdatedCh <- struct{}{}:
	default:
	}

	err := a.WaitForInactive(context.WithValue(ctx, drainIdleContextKey{}, true))

	a.queueMu.Lock()
	a.schedulingDraining = false
	a.queueMu.Unlock()
	a.PauseScheduling()

	return err
}

func (a *AgentActivity) nextSpeechIndexLocked() int {
	best := 0
	for i := 1; i < len(a.speechQueue); i++ {
		current := a.speechQueue[i]
		candidate := a.speechQueue[best]
		if current.priority > candidate.priority || (current.priority == candidate.priority && current.seq < candidate.seq) {
			best = i
		}
	}
	return best
}

// Event callbacks from the active audio pipeline.
func (a *AgentActivity) OnStartOfSpeech(ev *vad.VADEvent) {
	a.onStartOfSpeech(ev, nil)
}

func (a *AgentActivity) speechEpoch() uint64 {
	a.falseInterruptionMu.Lock()
	defer a.falseInterruptionMu.Unlock()
	return a.userTurnSeq
}

func (a *AgentActivity) OnSTTStartOfSpeech(ev *stt.SpeechEvent) {
	var startedAt *float64
	if ev != nil {
		startedAt = ev.SpeechStartTime
	}
	a.onStartOfSpeech(nil, startedAt)
}

func (a *AgentActivity) onStartOfSpeech(ev *vad.VADEvent, sttStartedAt *float64) {
	a.processStartOfSpeech(ev, sttStartedAt, false)
}

func (a *AgentActivity) processStartOfSpeech(ev *vad.VADEvent, sttStartedAt *float64, replay bool) {
	// The user speaking again is the last chance to act on speech parked by
	// holdSTTEventWhileAgentSpeaking. Drain — decide, then reset — before the new turn
	// overwrites userSpeechStartedAt, or a replayed transcript gets the new turn's timestamp.
	startedAt := time.Now()
	if sttStartedAt != nil {
		startedAt = unixSecondsToTime(*sttStartedAt)
	} else if ev != nil {
		startedAt = vadSpeechStartedAt(ev)
	}
	if !a.adaptiveInterruptionActive() {
		a.drainHeldUserTranscriptWindow()
	}

	a.speechBoundaryMu.Lock()
	if ev != nil {
		a.Session.turnStream.vadEvent(a, ev, 0)
	}
	wasSpeaking := a.setSpeaking(true)
	a.sttEOSReceived = false
	a.manualTurnCommitted = false
	if !replay {
		a.interruptionDetected = false
		a.overlapSpeechEnded = false
	}
	a.setInterimCommittedTurn(false)
	if !wasSpeaking {
		if !replay {
			a.adaptiveOverlapPending.Store(false)
			a.adaptiveBackchannelConfirmed.Store(false)
		}
		a.falseInterruptionMu.Lock()
		a.userTurnSeq++
		a.sttFlushRequested.Store(false)
		a.falseInterruptionMu.Unlock()
		vadTurn := ev != nil && a.vadBasedTurnDetection()
		a.eouMu.Lock()
		if a.Session != nil {
			a.Session.mu.Lock()
		}
		a.userTurnMu.Lock()
		a.finishResolvedEmptyUserTurn(startedAt)
		var completed *EndOfTurnInfo
		var split bool
		if seg := a.flushedSegment; seg != nil && seg.belowThreshold && startedAt.Before(seg.info.endpointingNotBefore) {
			// The mid-window flush can precede the delayed VAD onset callback.
			a.flushedSegment = nil
		} else {
			completed = a.takeCompletedSegmentLocked(startedAt, vadTurn)
			split = completed != nil || a.detachFlushedSegmentLocked(startedAt)
		}
		a.userSpeechStartedAt = startedAt
		if a.userTurnStartedAt.IsZero() {
			a.userTurnStartedAt = startedAt
		}
		a.userTurnMu.Unlock()
		if a.Session != nil {
			a.Session.mu.Unlock()
		}
		if completed != nil && a.eouCancel != nil {
			a.eouCancel()
		}
		a.eouMu.Unlock()
		if completed != nil {
			a.turnTelemetry.finishCurrent("committed", time.Time{})
			a.completeDetachedTurn(completed)
		} else {
			a.turnTelemetry.finishCurrent("user_resumed", startedAt)
		}
		if split {
			a.Session.turnStream.resetBeforeResumedSpeech(a)
		}
	}
	a.userTurnMu.Lock()
	a.userSpeechStoppedAt = time.Time{}
	if ev != nil {
		a.adaptiveActiveVADStartedAt = vadSpeechStartedAt(ev)
	}
	a.syntheticEOU = false
	a.syntheticEOUNotBefore = time.Time{}
	a.userTurnMu.Unlock()
	if a.Session != nil {
		a.Session.updateUserStateAt(UserStateSpeaking, a.userSpeechStartedAt)
	}
	a.cancelFalseInterruptionTimer()
	a.speechBoundaryMu.Unlock()
	a.notifyUserTurnUpdated()
	if endpointing := a.endpointing(); endpointing != nil {
		startedAt := vadSpeechStartTimestamp(ev)
		if sttStartedAt != nil {
			startedAt = *sttStartedAt
		}
		overlapping := a.Session != nil && a.Session.AgentStateValue() == AgentStateSpeaking
		endpointing.OnStartOfSpeech(startedAt, overlapping)
	}

	a.Session.Logger().Infow("Start of speech detected")

	// Cancel pending EOU detection
	a.turnTelemetry.finishCurrent("user_resumed", a.userSpeechStartedAt)
	a.cancelPendingEOUDetection()

	if replay {
		return
	}
	var onset *vad.SpeechOnset
	if ev != nil {
		onset = ev.SpeechOnset
	}
	if a.startAdaptiveOverlap(a.userSpeechStartedAt, onset) {
		return
	}
	// pause priority: on ANY barge-in during agent speech, pause immediately regardless of
	// duration or transcript (bypasses MinInterruptionDuration + the backchannel-boundary window).
	if a.Session != nil && a.Session.AgentStateValue() == AgentStateSpeaking {
		if a.pauseSpeechForFalseInterruption(time.Time{}, "speech onset") {
			return
		}
	}
	if a.pauseThinkingSpeechForFalseInterruption() {
		return
	}
}

func (a *AgentActivity) OnEndOfSpeech(ev *vad.VADEvent) {
	a.onEndOfSpeech(ev, false)
}

func (a *AgentActivity) onSyntheticEndOfSpeech() {
	a.onEndOfSpeech(nil, true)
}

func (a *AgentActivity) onEndOfSpeech(ev *vad.VADEvent, synthetic bool) {
	a.onEndOfSpeechAt(ev, synthetic, nil)
}

func (a *AgentActivity) OnSTTEndOfSpeech(ev *stt.SpeechEvent) {
	a.onEndOfSpeechAt(nil, false, ev)
}

func (a *AgentActivity) onEndOfSpeechAt(ev *vad.VADEvent, synthetic bool, sttEvent *stt.SpeechEvent) {
	sttOwnsTiming := a.turnDetectionMode() == TurnDetectionModeSTT
	a.speechBoundaryMu.Lock()
	if synthetic || ev == nil {
		a.Session.turnStream.syntheticEnd(a)
	} else {
		a.Session.turnStream.vadEvent(a, ev, 0)
	}
	wasSpeaking := a.setSpeaking(false)
	stoppedAt := vadSpeechStoppedAt(ev)
	a.userTurnMu.Lock()
	if ev == nil && !a.userSpeechStoppedAt.IsZero() {
		stoppedAt = a.userSpeechStoppedAt
	}
	if sttOwnsTiming && a.pendingStoppedSpeakingAt != nil {
		candidate := unixSecondsToTime(*a.pendingStoppedSpeakingAt)
		if !candidate.Before(a.userSpeechStartedAt) {
			stoppedAt = candidate
		}
	}
	if sttEvent != nil {
		if a.pendingStoppedSpeakingAt == nil {
			stoppedAt = a.userSpeechStoppedAt
		}
		if sttEvent.SpeechEndTime != nil {
			candidate := unixSecondsToTime(*sttEvent.SpeechEndTime)
			if !candidate.Before(a.userSpeechStartedAt) {
				stoppedAt = candidate
			}
		}
	}
	a.userSpeechStoppedAt = stoppedAt
	for i := range a.adaptiveBackchannelSegments {
		segment := &a.adaptiveBackchannelSegments[i]
		if segment.end.IsZero() {
			segment.end = stoppedAt
		}
	}
	if ev != nil {
		a.adaptiveActiveVADStartedAt = time.Time{}
	}
	a.syntheticEOU = synthetic
	if synthetic {
		a.syntheticEOUNotBefore = time.Now().Add(time.Duration(a.maxEndpointingDelay() * float64(time.Second)))
	} else {
		a.syntheticEOUNotBefore = time.Time{}
	}
	a.userTurnMu.Unlock()
	if ev == nil {
		a.sttEOSReceived = true
	}
	if a.Session != nil {
		if a.adaptiveInterruptionActive() && a.adaptiveOverlapPending.Load() {
			a.Session.markUserSpeakingInterruption(false, nil)
		}
		stateAt := a.userSpeechStoppedAt
		if stateAt.IsZero() {
			stateAt = time.Now()
		}
		a.Session.updateUserStateAt(UserStateListening, stateAt)
	}
	if endpointing := a.endpointing(); endpointing != nil && wasSpeaking {
		shouldIgnore := a.overlapSpeechEnded && !a.interruptionDetected
		endedAt := vadSpeechEndTimestamp(ev)
		if ev == nil {
			endedAt = timeToUnixSeconds(stoppedAt)
		}
		if a.adaptiveInterruptionActive() && a.adaptiveOverlapPending.Load() {
			a.userTurnMu.Lock()
			a.deferredEndpointingEnd = &endedAt
			a.userTurnMu.Unlock()
		} else {
			endpointing.OnEndOfSpeech(endedAt, shouldIgnore)
		}
	}
	a.overlapSpeechEnded = false
	a.finishBackchannelUserTurn()
	if a.adaptiveBackchannelConfirmed.Load() {
		a.Session.turnStream.discardBackchannel(a)
	}
	a.speechBoundaryMu.Unlock()
	a.notifyUserTurnUpdated()
	if a.adaptiveInterruptionActive() && a.adaptiveOverlapPending.Load() {
		if err := a.adaptiveStream().EndOverlap(stoppedAt, false); err != nil {
			a.fallbackAdaptiveInterruption()
		} else {
			return
		}
	}
	a.Session.Logger().Infow("End of speech detected")

	turnDetection := a.turnDetectionMode()
	if a.vadBasedTurnDetection() || (turnDetection == TurnDetectionModeSTT && a.pendingFinalTranscriptPresent()) {
		// Trigger EOU detection
		a.runEOUDetection(a.pendingFinalEndOfTurnInfo(), "vad")
	}
	a.startFalseInterruptionTimer()
}

func (a *AgentActivity) OnOverlapSpeechEnded(ev OverlappingSpeechEvent) {
	a.onOverlapSpeechEnded(ev)
}

func (a *AgentActivity) onOverlapSpeechEnded(ev OverlappingSpeechEvent) bool {
	if a == nil || a.Session == nil {
		return false
	}
	if ev.AgentEnded {
		return false
	}
	a.speechBoundaryMu.Lock()
	if a.adaptiveInterruptionActive() && ev.OverlapStartedAt != nil &&
		(!a.adaptiveOverlapPending.Load() || ev.OverlapStartedAt.UnixNano() != a.adaptiveOverlapStartedAt.Load()) {
		a.speechBoundaryMu.Unlock()
		return false
	}
	if !ev.IsInterruption && a.backchannelBoundaryActive(time.Now()) {
		a.speechBoundaryMu.Unlock()
		return false
	}
	var detection *OverlappingSpeechEvent
	if a.adaptiveInterruptionActive() {
		detection = &ev
	}
	a.Session.markUserSpeakingInterruption(ev.IsInterruption, detection)
	a.overlapSpeechEnded = true
	a.interruptionDetected = ev.IsInterruption
	a.adaptiveOverlapPending.Store(false)
	a.adaptiveOverlapStartedAt.Store(0)
	a.finishDeferredEndpointing(!ev.IsInterruption)
	if a.adaptiveInterruptionActive() && !ev.IsInterruption {
		a.adaptiveBackchannelConfirmed.Store(true)
		a.userTurnMu.Lock()
		a.adaptiveBackchannelSegments = append(a.adaptiveBackchannelSegments, adaptiveBackchannelSegment{
			start: a.userSpeechStartedAt, end: a.userSpeechStoppedAt,
		})
		a.userTurnMu.Unlock()
		a.discardAdaptiveBackchannelTranscripts()
		a.trimAdaptiveTranscripts(ev.DetectedAt, a.activeAdaptiveVADStart())
		a.finishBackchannelUserTurn()
		a.Session.turnStream.discardBackchannel(a)
	}
	a.speechBoundaryMu.Unlock()
	a.Session.EmitOverlappingSpeech(ev)
	return true
}

func (a *AgentActivity) OnInterruption(ev OverlappingSpeechEvent) {
	if a == nil {
		return
	}
	a.overlapSpeechEnded = true
	a.interruptionDetected = true
	a.restoreAudioActivityInterruption()
	ignoreUntil := overlappingSpeechIgnoreUntil(ev)
	if a.adaptiveInterruptionActive() {
		a.releaseAdaptiveTranscripts(ev.DetectedAt, ignoreUntil)
		a.interruptByAudioActivity("adaptive model verdict", "detected_at", ev.DetectedAt, ignoreUntil)
	} else {
		a.interruptByAudioActivity("overlapping speech", "detected_at", ev.DetectedAt, ignoreUntil)
		a.onAgentSpeechEnded(ignoreUntil)
		a.flushHeldSTTEvents()
	}
	if a.adaptiveInterruptionActive() && !a.isUserSpeaking() {
		a.startFalseInterruptionTimer()
		a.runEOUDetection(a.pendingFinalEndOfTurnInfo())
	}
}

func (a *AgentActivity) OnVADInferenceDone(ev *vad.VADEvent) {
	a.speechBoundaryMu.Lock()
	a.Session.turnStream.vadEvent(a, ev, 0)
	a.speechBoundaryMu.Unlock()
	a.updateVADInferenceTiming(ev)
	turnDetection := a.turnDetectionMode()
	if turnDetection == TurnDetectionModeManual || turnDetection == TurnDetectionModeRealtimeLLM {
		return
	}
	if ev == nil || ev.SpeechDuration < a.minInterruptionDuration() {
		return
	}
	if turnDetection == TurnDetectionModeSTT && a.sttEOSReceived && ev.RawAccumulatedSilence > 0 {
		return
	}
	if a.shortInterruptionTranscript(a.currentInterruptionTranscript()) {
		return
	}
	a.interruptByAudioActivity("VAD inference", "speech_duration", ev.SpeechDuration, time.Time{})
}

func (a *AgentActivity) updateVADInferenceTiming(ev *vad.VADEvent) {
	if a == nil || ev == nil || ev.RawAccumulatedSpeech <= 0 {
		return
	}
	sttOwnsTiming := a.turnDetectionMode() == TurnDetectionModeSTT
	a.userTurnMu.Lock()
	defer a.userTurnMu.Unlock()
	if sttOwnsTiming && a.pendingStoppedSpeakingAt != nil && !unixSecondsToTime(*a.pendingStoppedSpeakingAt).Before(a.userSpeechStartedAt) {
		return
	}
	now := time.Now()
	a.userSpeechStoppedAt = now
	if a.userSpeechStartedAt.IsZero() {
		delay := time.Duration(ev.RawAccumulatedSpeech * float64(time.Second))
		a.userSpeechStartedAt = now.Add(-delay)
	}
}

func (a *AgentActivity) OnInterimTranscript(ev *stt.SpeechEvent) {
	a.processInterimTranscript(ev, false)
}

func (a *AgentActivity) processInterimTranscript(ev *stt.SpeechEvent, replay bool) {
	if a.Session == nil {
		return
	}
	if a.realtimeUserTranscriptionEnabled() {
		return
	}
	evType := stt.SpeechEventInterimTranscript
	if ev != nil {
		evType = ev.Type
	}
	if a.shouldIgnoreManualCommittedSTT(evType) {
		return
	}
	ev, backchannelFiltered := a.filterAdaptiveBackchannelTranscript(ev)
	if ev == nil && backchannelFiltered {
		return
	}
	if !replay && a.holdSTTEventWhileAgentSpeaking(ev) {
		return
	}
	transcript := ""
	language := ""
	speakerID := ""
	confidence := 0.0
	if ev != nil && len(ev.Alternatives) > 0 {
		transcript = ev.Alternatives[0].Text
		language = ev.Alternatives[0].Language
		speakerID = ev.Alternatives[0].SpeakerID
		confidence = ev.Alternatives[0].Confidence
	}
	if a.shouldDropInterimTranscriptBeforeAgentSpeechEnd(ev) {
		a.Session.Logger().Debugw("dropping stale interim transcript before agent speech end", "transcript", transcript)
		return
	}
	speechSeq := a.speechEpoch()
	a.userTurnMu.Lock()
	if a.ownedByCommittedTurnLocked(speechSeq, replay) {
		a.userTurnMu.Unlock()
		return
	}
	preflightTranscript := ""
	preflightConfidence := 0.0
	if ev != nil && ev.Type == stt.SpeechEventPreflightTranscript && transcript != "" {
		language = referenceTranscriptLanguage(a.lastUserLanguage, language, transcript)
		a.lastUserLanguage = language
		preflightTranscript = strings.TrimSpace(strings.Join([]string{a.pendingUserTranscript, transcript}, " "))
		preflightConfidence = confidence
		if a.pendingTranscriptConfidenceCount > 0 {
			preflightConfidence = (a.pendingTranscriptConfidenceSum + confidence) / float64(a.pendingTranscriptConfidenceCount+1)
		}
		a.lastFinalTranscriptTime = time.Now()
	}
	if strings.TrimSpace(transcript) != "" {
		a.resolvedEmptyTurn = nil
	}
	a.pendingInterimTranscript = transcript
	a.pendingInterimLanguage = language
	a.pendingInterimSpeakerID = speakerID
	a.pendingInterimConfidence = confidence
	a.pendingPreflightTranscript = preflightTranscript
	a.pendingPreflightConfidence = preflightConfidence
	a.userTurnMu.Unlock()

	if !backchannelFiltered {
		a.Session.EmitUserInputTranscribed(UserInputTranscribedEvent{
			Language:   language,
			Transcript: transcript,
			IsFinal:    false,
			SpeakerID:  speakerID,
		})
	}
	turnDetection := a.turnDetectionMode()
	if transcript != "" && turnDetection != TurnDetectionModeManual && turnDetection != TurnDetectionModeRealtimeLLM {
		if !a.shortInterruptionTranscript(transcript) {
			a.interruptByAudioActivity("interim transcript", "transcript", transcript, time.Time{})
			if !a.isUserSpeaking() {
				a.startFalseInterruptionTimer()
			}
		}
	}
	if preflightTranscript != "" {
		a.maybeStartPreemptiveGeneration(preflightTranscript, preflightConfidence)
	}
}

func (a *AgentActivity) OnFinalTranscript(ev *stt.SpeechEvent) {
	a.processFinalTranscript(ev, false)
}

func (a *AgentActivity) processFinalTranscript(ev *stt.SpeechEvent, replay bool) {
	if a.realtimeUserTranscriptionEnabled() {
		return
	}
	if a.shouldIgnoreManualCommittedSTT(stt.SpeechEventFinalTranscript) {
		return
	}
	ev, backchannelFiltered := a.filterAdaptiveBackchannelTranscript(ev)
	if ev == nil && backchannelFiltered {
		return
	}
	if !replay && a.holdSTTEventWhileAgentSpeaking(ev) {
		return
	}
	transcript := ""
	confidence := 0.0
	language := ""
	speakerID := ""
	if len(ev.Alternatives) > 0 {
		transcript = ev.Alternatives[0].Text
		confidence = ev.Alternatives[0].Confidence
		language = ev.Alternatives[0].Language
		speakerID = ev.Alternatives[0].SpeakerID
	}
	if transcript == "" {
		return
	}
	if !replay && a.adaptiveInterruptionActive() && a.Session.AgentStateValue() == AgentStateSpeaking {
		a.noteAdaptiveVADOwnership("final_transcript", time.Now())
		a.restoreAudioActivityInterruption()
	}
	if a.shouldDropFinalTranscriptBeforeAgentSpeechEnd(ev) {
		a.Session.Logger().Debugw("dropping stale final transcript before agent speech end", "transcript", transcript)
		return
	}
	if a.Session != nil && !backchannelFiltered {
		a.Session.EmitUserInputTranscribed(UserInputTranscribedEvent{
			Language:   language,
			Transcript: transcript,
			IsFinal:    true,
			SpeakerID:  speakerID,
		})
	}
	if rejectsZeroConfidenceTranscript(transcript, confidence) {
		a.Session.Logger().Warnw("skipping zero-confidence final transcript", nil, "transcript", transcript)
		return
	}
	finalTranscriptAt := ev.ReceivedAt
	if finalTranscriptAt.IsZero() {
		finalTranscriptAt = time.Now()
	}
	sttOwnsTiming := a.turnDetectionMode() == TurnDetectionModeSTT || !a.hasVADModel()
	speechSeq := a.speechEpoch()
	a.userTurnMu.Lock()
	if a.interimCommittedTurn {
		a.userTurnMu.Unlock()
		// The interim fallback already answered this speech epoch.
		a.Session.Logger().Debugw("dropping late final transcript for already-committed interim turn", "transcript", transcript)
		return
	}
	if a.ownedByCommittedTurnLocked(speechSeq, replay) {
		msg := &llm.ChatMessage{
			Role:                 llm.ChatRoleUser,
			Content:              []llm.ChatContent{{Text: transcript}},
			TranscriptConfidence: &confidence,
			CreatedAt:            time.Now(),
			TranscriptOnly:       true,
		}
		queued := a.lateFinalPendingSeq == speechSeq
		if queued {
			a.lateFinalQueue = append(a.lateFinalQueue, queuedLateFinal{speechSeq: speechSeq, ev: cloneSpeechEvent(ev), msg: msg})
		}
		a.userTurnMu.Unlock()
		a.Session.Logger().Infow("storing late final transcript for already-committed turn", "transcript", transcript)
		if !queued {
			a.commitUserMessage(msg)
		}
		return
	}

	if sttOwnsTiming || a.userSpeechStoppedAt.IsZero() {
		if ev.SpeechStartTime != nil && (a.userSpeechStartedAt.IsZero() || (sttOwnsTiming && !a.pendingUserTranscriptPresent)) {
			if a.userTurnStartedAt.IsZero() || a.userTurnStartedAt.Equal(a.userSpeechStartedAt) {
				a.userTurnStartedAt = unixSecondsToTime(*ev.SpeechStartTime)
			}
			a.userSpeechStartedAt = unixSecondsToTime(*ev.SpeechStartTime)
		}
		// An end-only result can age a final without replacing a VAD boundary.
		if ev.SpeechEndTime != nil && (ev.SpeechStartTime != nil || sttOwnsTiming) {
			stoppedAt := unixSecondsToTime(*ev.SpeechEndTime)
			if !stoppedAt.Before(a.userSpeechStartedAt) {
				a.userSpeechStoppedAt = stoppedAt
			}
		}
	}
	a.resolvedEmptyTurn = nil
	startedSpeakingAt, stoppedSpeakingAt, transcriptionDelay, transcriptionDelaySet := a.finalTranscriptTiming(finalTranscriptAt)
	pendingTranscript := strings.TrimSpace(strings.Join([]string{a.pendingUserTranscript, transcript}, " "))
	matchesPreflightTranscript := a.pendingPreflightTranscript != "" && pendingTranscript == a.pendingPreflightTranscript
	confidenceSum := a.pendingTranscriptConfidenceSum + confidence
	confidenceCount := a.pendingTranscriptConfidenceCount + 1
	language = referenceTranscriptLanguage(a.lastUserLanguage, language, transcript)
	a.pendingUserTranscript = pendingTranscript
	a.pendingUserLanguage = language
	a.lastUserLanguage = language
	a.pendingTranscriptConfidenceSum = confidenceSum
	a.pendingTranscriptConfidenceCount = confidenceCount
	a.pendingTranscriptConfidence = confidenceSum / float64(confidenceCount)
	a.pendingUserTranscriptPresent = true
	a.pendingReplayedFinal = replay
	a.lastFinalTranscriptTime = finalTranscriptAt
	a.finalTranscriptSeq++
	a.pendingStartedSpeakingAt = startedSpeakingAt
	a.pendingStoppedSpeakingAt = stoppedSpeakingAt
	a.pendingTranscriptionDelay = transcriptionDelay
	a.pendingTranscriptionDelaySet = transcriptionDelaySet
	if a.syntheticEOU {
		// The final resolves the synthetic-end grace period. Keep endpointing
		// anchored to speech end instead of starting another wait on arrival.
		a.syntheticEOUNotBefore = time.Time{}
	}
	a.pendingInterimTranscript = ""
	a.pendingInterimLanguage = ""
	a.pendingInterimSpeakerID = ""
	a.pendingInterimConfidence = 0
	a.pendingPreflightTranscript = ""
	a.pendingPreflightConfidence = 0
	a.userTurnStartedAt = time.Time{}
	a.userTurnMu.Unlock()
	a.notifyUserTurnUpdated()
	a.checkUserTurnLimit(transcript)

	turnDetection := a.turnDetectionMode()
	if turnDetection != TurnDetectionModeManual && turnDetection != TurnDetectionModeRealtimeLLM {
		if !a.shortInterruptionTranscript(transcript) {
			a.interruptByAudioActivity("final transcript", "transcript", transcript, time.Time{})
			if !a.isUserSpeaking() {
				a.startFalseInterruptionTimer()
			}
		}
	}
	if !matchesPreflightTranscript {
		a.maybeStartPreemptiveGeneration(pendingTranscript, confidenceSum/float64(confidenceCount))
	}
	if a.vadBasedTurnDetection() && !a.isUserSpeaking() {
		info := a.pendingFinalEndOfTurnInfo()
		info.eouSource = "stt"
		a.runEOUDetection(info)
	}
}

func (a *AgentActivity) holdUserTranscriptsUntil(ignoreUntil time.Time) {
	if a == nil || ignoreUntil.IsZero() {
		return
	}
	if cooldown := a.heldTranscriptEndCooldown(); cooldown > 0 {
		ignoreUntil = ignoreUntil.Add(-cooldown)
	}
	a.userTurnMu.Lock()
	if a.ignoreUserTranscriptUntil.IsZero() || ignoreUntil.Before(a.ignoreUserTranscriptUntil) {
		a.ignoreUserTranscriptUntil = ignoreUntil
	}
	if a.refreshEndOnlyCutoff || a.endOnlyTranscriptCutoff.IsZero() || ignoreUntil.Before(a.endOnlyTranscriptCutoff) {
		a.endOnlyTranscriptCutoff = ignoreUntil
		a.refreshEndOnlyCutoff = false
	}
	a.userTurnMu.Unlock()
}

func (a *AgentActivity) heldTranscriptEndCooldown() time.Duration {
	if a == nil || a.Session == nil {
		return 0
	}
	return time.Duration(a.Session.Options.BackchannelBoundaryEnd * float64(time.Second))
}

func (a *AgentActivity) armBackchannelBoundary(startedAt time.Time) {
	if a == nil || a.Session == nil {
		return
	}
	a.resetUserTurnLimitTracker()
	duration := time.Duration(a.Session.Options.BackchannelBoundaryStart * float64(time.Second))
	a.backchannelBoundaryMu.Lock()
	a.audioActivityDisabled = false
	if duration > 0 {
		a.backchannelBoundaryUntil = startedAt.Add(duration)
	} else {
		a.backchannelBoundaryUntil = time.Time{}
		a.audioActivityDisabled = true
	}
	a.backchannelBoundaryMu.Unlock()
	a.userTurnMu.Lock()
	a.holdSTTWhileAgentSpeaking = a.InterruptionEnabled() && !a.adaptiveInterruptionActive()
	a.refreshEndOnlyCutoff = true
	a.adaptiveAgentSpeechStartedAt = startedAt
	a.adaptiveVADOwned.Store(false)
	a.userTurnMu.Unlock()
	if a.adaptiveInterruptionActive() {
		if err := a.adaptiveStream().StartAgentSpeech(); err != nil {
			go a.fallbackAdaptiveInterruption()
			return
		}
	}
	if a.adaptiveInterruptionActive() && a.isUserSpeaking() {
		a.startAdaptiveOverlap(startedAt, nil)
	}
}

func (a *AgentActivity) cancelBackchannelBoundary() {
	if a == nil {
		return
	}
	a.backchannelBoundaryMu.Lock()
	a.backchannelBoundaryUntil = time.Time{}
	a.audioActivityDisabled = false
	a.backchannelBoundaryMu.Unlock()
}

func (a *AgentActivity) onAgentSpeechEnded(endedAt time.Time) {
	if a == nil {
		return
	}
	if a.adaptiveInterruptionActive() {
		a.adaptiveOverlapPending.Store(false)
		a.adaptiveOverlapStartedAt.Store(0)
		a.finishDeferredEndpointing(false)
		if err := a.adaptiveStream().EndAgentSpeech(endedAt); err != nil {
			go a.fallbackAdaptiveInterruption()
		}
	}
	a.cancelBackchannelBoundary()
	if a.adaptiveInterruptionActive() {
		a.trimAdaptiveTranscripts(endedAt, a.activeAdaptiveVADStart())
		a.userTurnMu.Lock()
		a.adaptiveAgentSpeechStartedAt = time.Time{}
		a.userTurnMu.Unlock()
	} else if a.InterruptionEnabled() {
		a.holdUserTranscriptsUntil(endedAt)
	}
	a.userTurnMu.Lock()
	a.holdSTTWhileAgentSpeaking = false
	a.userTurnMu.Unlock()
	a.falseInterruptionMu.Lock()
	a.agentSpeechEndedAt = endedAt
	a.falseInterruptionMu.Unlock()
}

// hasActiveFalseInterruptionPause reports whether a speech is currently paused for a false
// interruption. Used to keep the in-flight reply's generation context alive across a barge-in
// pause (see vadLoop): the paused sentence must survive so the resume timer can continue it.
func (a *AgentActivity) hasActiveFalseInterruptionPause() bool {
	if a == nil {
		return false
	}
	a.falseInterruptionMu.Lock()
	defer a.falseInterruptionMu.Unlock()
	return a.pausedSpeech != nil
}

// sttSilencedWhileAgentSpeaking reports whether the STT input should be fed silence because
// the agent's sentence is in flight: it is speaking, paused for a false interruption, or
// within STTResumeCooldown seconds after speech ended. Keeps VAD live (noise still
// pauses+resumes) while blocking echo/noise from producing a phantom transcript. Idle agent
// => false, so real answers are heard. Gated by opts.HalfDuplexSTTWhileSpeaking.
func (a *AgentActivity) sttSilencedWhileAgentSpeaking(now time.Time) bool {
	if a == nil || a.Session == nil || !a.Session.Options.HalfDuplexSTTWhileSpeaking {
		return false
	}
	if a.Session.AgentStateValue() == AgentStateSpeaking {
		return true
	}
	a.falseInterruptionMu.Lock()
	endedAt := a.agentSpeechEndedAt
	a.falseInterruptionMu.Unlock()
	cooldown := a.Session.Options.STTResumeCooldown
	if cooldown > 0 && !endedAt.IsZero() &&
		now.Sub(endedAt) < time.Duration(cooldown*float64(time.Second)) {
		return true
	}
	return false
}

func (a *AgentActivity) audioActivityInterruptionDisabled(now time.Time) bool {
	if a == nil || a.Session == nil {
		return false
	}
	if a.Session.Options.InterruptionMode == InterruptionModeAdaptive &&
		(a.adaptiveInterruptionFailed.Load() || (a.adaptivePipeline != nil && a.adaptivePipeline.adaptiveFailed.Load()) || a.adaptiveStream() == nil) {
		return false
	}
	if a.adaptiveInterruptionActive() && a.adaptiveVADOwned.Load() {
		return false
	}
	if a.adaptiveInterruptionActive() && !a.interruptionDetected && a.Session.AgentState() == AgentStateSpeaking && !a.backchannelBoundaryActive(now) {
		return true
	}
	a.backchannelBoundaryMu.Lock()
	if a.audioActivityDisabled {
		a.backchannelBoundaryMu.Unlock()
		return a.Session.AgentState() == AgentStateSpeaking
	}
	until := a.backchannelBoundaryUntil
	if until.IsZero() {
		a.backchannelBoundaryMu.Unlock()
		return false
	}
	if now.Before(until) {
		a.backchannelBoundaryMu.Unlock()
		return false
	}
	a.backchannelBoundaryUntil = time.Time{}
	a.backchannelBoundaryMu.Unlock()

	if a.Session.AgentState() != AgentStateSpeaking {
		return false
	}
	a.backchannelBoundaryMu.Lock()
	a.audioActivityDisabled = true
	a.backchannelBoundaryMu.Unlock()
	return true
}

func (a *AgentActivity) restoreAudioActivityInterruption() {
	if a == nil {
		return
	}
	a.backchannelBoundaryMu.Lock()
	a.backchannelBoundaryUntil = time.Time{}
	a.audioActivityDisabled = false
	a.backchannelBoundaryMu.Unlock()
}

func (a *AgentActivity) backchannelBoundaryActive(now time.Time) bool {
	if a == nil {
		return false
	}
	a.backchannelBoundaryMu.Lock()
	until := a.backchannelBoundaryUntil
	if until.IsZero() || !now.Before(until) {
		a.backchannelBoundaryUntil = time.Time{}
		a.backchannelBoundaryMu.Unlock()
		return false
	}
	a.backchannelBoundaryMu.Unlock()
	return true
}

func overlappingSpeechIgnoreUntil(ev OverlappingSpeechEvent) time.Time {
	if ev.OverlapStartedAt != nil && !ev.OverlapStartedAt.IsZero() {
		return *ev.OverlapStartedAt
	}
	return ev.DetectedAt
}

func (a *AgentActivity) recognizePendingForLastTurn() bool {
	if a == nil {
		return false
	}
	stoppedAt := a.userSpeechStoppedAt
	if stoppedAt.IsZero() || time.Since(stoppedAt) >= 2*time.Second {
		return false
	}
	if a.pendingFinalTranscriptPresent() {
		return false
	}
	a.userTurnMu.Lock()
	hasHeld := len(a.heldSTTEvents) > 0
	a.userTurnMu.Unlock()
	return !hasHeld
}

func (a *AgentActivity) drainHeldUserTranscriptWindow() {
	if a == nil {
		return
	}
	a.userTurnMu.Lock()
	hasHeld := len(a.heldSTTEvents) > 0
	a.userTurnMu.Unlock()
	if hasHeld {
		if !a.adaptiveBackchannelConfirmed.Load() {
			a.commitHeldBargeIn()
		}
	}
	a.adaptiveBackchannelConfirmed.Store(false)
	a.userTurnMu.Lock()
	a.ignoreUserTranscriptUntil = time.Time{}
	a.endOnlyTranscriptCutoff = time.Time{}
	a.heldSTTEvents = nil
	a.holdSTTWhileAgentSpeaking = false
	a.userTurnMu.Unlock()
}

func (a *AgentActivity) holdSTTEventWhileAgentSpeaking(ev *stt.SpeechEvent) bool {
	if a == nil || a.Session == nil || ev == nil || a.Session.AgentStateValue() != AgentStateSpeaking {
		return false
	}
	if a.adaptiveInterruptionActive() && !a.InterruptionEnabled() {
		a.releaseAdaptiveTranscripts(time.Time{}, time.Time{})
		return false
	}
	switch ev.Type {
	case stt.SpeechEventStartOfSpeech, stt.SpeechEventEndOfSpeech:
		if a.turnDetectionMode() != TurnDetectionModeSTT {
			return false
		}
	case "", stt.SpeechEventInterimTranscript, stt.SpeechEventPreflightTranscript, stt.SpeechEventFinalTranscript:
	default:
		return false
	}
	a.userTurnMu.Lock()
	if !a.holdSTTWhileAgentSpeaking {
		a.userTurnMu.Unlock()
		return false
	}
	held := cloneSpeechEvent(ev)
	if held.ReceivedAt.IsZero() {
		held.ReceivedAt = time.Now()
	}
	a.heldSTTEvents = append(a.heldSTTEvents, held)
	a.userTurnMu.Unlock()
	return true
}

func (a *AgentActivity) flushHeldSTTEvents() {
	if a == nil {
		return
	}
	a.userTurnMu.Lock()
	events := a.heldSTTEvents
	a.heldSTTEvents = nil
	a.userTurnMu.Unlock()
	for _, ev := range events {
		if ev == nil {
			continue
		}
		switch ev.Type {
		case stt.SpeechEventStartOfSpeech:
			if !a.adaptiveInterruptionActive() {
				a.OnSTTStartOfSpeech(ev)
			} else if a.turnDetectionMode() == TurnDetectionModeSTT {
				a.processStartOfSpeech(nil, ev.SpeechStartTime, true)
			}
		case stt.SpeechEventInterimTranscript, stt.SpeechEventPreflightTranscript:
			a.processInterimTranscript(ev, true)
		case stt.SpeechEventEndOfSpeech:
			if !a.adaptiveInterruptionActive() || a.turnDetectionMode() == TurnDetectionModeSTT {
				a.OnSTTEndOfSpeech(ev)
			}
		default:
			a.processFinalTranscript(ev, true)
		}
	}
}

func cloneSpeechEvent(ev *stt.SpeechEvent) *stt.SpeechEvent {
	if ev == nil {
		return nil
	}
	clone := *ev
	if ev.Alternatives != nil {
		clone.Alternatives = append([]stt.SpeechData(nil), ev.Alternatives...)
	}
	return &clone
}

func (a *AgentActivity) shouldDropFinalTranscriptBeforeAgentSpeechEnd(ev *stt.SpeechEvent) bool {
	if a == nil || ev == nil || len(ev.Alternatives) == 0 || a.adaptiveInterruptionActive() {
		return false
	}
	a.userTurnMu.Lock()
	defer a.userTurnMu.Unlock()
	// Keep the cutoff for the playback window after accepting a valid late final.
	if ev.SpeechStartTime == nil && ev.SpeechEndTime != nil {
		return staleEndOnlyFinal(ev, a.endOnlyTranscriptCutoff)
	}
	ignoreUntil := a.ignoreUserTranscriptUntil
	alternative := ev.Alternatives[0]
	if ignoreUntil.IsZero() || a.userSpeechStartedAt.IsZero() || alternative.EndTime <= 0 || alternative.StartTime == alternative.EndTime {
		return false
	}
	transcriptEnd := a.userSpeechStartedAt.Add(time.Duration(alternative.EndTime * float64(time.Second)))
	if transcriptEnd.Before(ignoreUntil) {
		return true
	}
	a.ignoreUserTranscriptUntil = time.Time{}
	return false
}

// Call with a snapshot of the cutoff. An absent or invalid anchor keeps its fallback.
func staleEndOnlyFinal(ev *stt.SpeechEvent, cutoff time.Time) bool {
	if ev.SpeechStartTime != nil || ev.SpeechEndTime == nil || cutoff.IsZero() {
		return false
	}
	end := *ev.SpeechEndTime
	return end > 0 && !math.IsInf(end, 0) && unixSecondsToTime(end).Before(cutoff)
}

func (a *AgentActivity) shouldDropInterimTranscriptBeforeAgentSpeechEnd(ev *stt.SpeechEvent) bool {
	if a.adaptiveInterruptionActive() {
		return false
	}
	if a == nil || ev == nil || len(ev.Alternatives) == 0 {
		return false
	}
	alternative := ev.Alternatives[0]
	if alternative.StartTime <= 0 || alternative.StartTime == alternative.EndTime {
		return false
	}
	a.userTurnMu.Lock()
	ignoreUntil := a.ignoreUserTranscriptUntil
	if ignoreUntil.IsZero() || a.userSpeechStartedAt.IsZero() {
		a.userTurnMu.Unlock()
		return false
	}
	transcriptStart := a.userSpeechStartedAt.Add(time.Duration(alternative.StartTime * float64(time.Second)))
	if transcriptStart.Before(ignoreUntil) {
		a.userTurnMu.Unlock()
		return true
	}
	a.ignoreUserTranscriptUntil = time.Time{}
	a.userTurnMu.Unlock()
	return false
}

func (a *AgentActivity) finalTranscriptTiming(finalTranscriptAt time.Time) (*float64, *float64, float64, bool) {
	if a == nil || a.userSpeechStartedAt.IsZero() || finalTranscriptAt.IsZero() {
		return nil, nil, 0, false
	}
	startedAt := a.userSpeechStartedAt
	if !a.userTurnStartedAt.IsZero() {
		startedAt = a.userTurnStartedAt
	}
	started := timeToUnixSeconds(startedAt)
	if a.userSpeechStoppedAt.IsZero() || a.userSpeechStoppedAt.Before(startedAt) {
		return &started, nil, 0, false
	}
	stopped := timeToUnixSeconds(a.userSpeechStoppedAt)
	transcriptionDelay := max(finalTranscriptAt.Sub(a.userSpeechStoppedAt).Seconds(), 0)
	return &started, &stopped, transcriptionDelay, true
}

func computeEndOfTurnDelay(startedSpeakingAt, stoppedSpeakingAt *float64, now float64) float64 {
	if startedSpeakingAt == nil || stoppedSpeakingAt == nil {
		return 0
	}
	if *stoppedSpeakingAt < *startedSpeakingAt {
		return 0
	}
	return max(now-*stoppedSpeakingAt, 0)
}

func validSpeechTiming(started, stopped *float64) bool {
	return started != nil && stopped != nil && *started > 0 && *stopped >= *started
}

func (a *AgentActivity) realtimeUserTranscriptionEnabled() bool {
	if a == nil || a.Session == nil {
		return false
	}
	a.Session.mu.Lock()
	assistant := a.Session.Assistant
	a.Session.mu.Unlock()
	capabilities, ok := assistant.(realtimeCapabilitiesAssistant)
	return ok && capabilities.RealtimeCapabilities().UserTranscription
}

func (a *AgentActivity) interruptByAudioActivity(reason string, key string, value any, ignoreUserTranscriptUntil time.Time) {
	if a == nil {
		return
	}
	if a.Session != nil && a.Session.aecWarmupActive() {
		return
	}
	if a.audioActivityInterruptionDisabled(time.Now()) {
		return
	}
	if a.pauseSpeechForFalseInterruption(ignoreUserTranscriptUntil, reason) {
		return
	}
	if handles, err := a.interruptHandles(false, false); err != nil {
		a.Session.Logger().Warnw("failed to interrupt speech for "+reason, err, key, value)
	} else if len(handles) > 0 {
		a.Session.Logger().Infow("bargein.interrupted", "trigger", reason,
			"adaptive_vad_owned", a.adaptiveVADOwned.Load(), "handles", len(handles))
	}
}

func (a *AgentActivity) pauseSpeechForFalseInterruption(ignoreUserTranscriptUntil time.Time, trigger ...string) bool {
	if a == nil || a.Session == nil {
		return false
	}
	opts := a.Session.Options
	if !a.pauseCurrentSpeechForFalseInterruption(time.Duration(opts.FalseInterruptionTimeout*float64(time.Second)), true, false, trigger...) {
		return false
	}
	if ignoreUserTranscriptUntil.IsZero() {
		ignoreUserTranscriptUntil = time.Now()
	}
	a.holdUserTranscriptsUntil(ignoreUserTranscriptUntil)
	return true
}

func (a *AgentActivity) pauseThinkingSpeechForFalseInterruption() bool {
	if a == nil || a.Session == nil || a.Session.AgentState() == AgentStateSpeaking {
		return false
	}
	return a.pauseCurrentSpeechForFalseInterruption(0, false, true, "speech onset while thinking")
}

func (a *AgentActivity) pauseCurrentSpeechForFalseInterruption(timeout time.Duration, updateAgentState bool, skipIfPaused bool, trigger ...string) bool {
	if a == nil || a.Session == nil {
		return false
	}
	controller := a.Session.AudioOutputController()
	if controller == nil || !controller.CanPauseAudioOutput() {
		return false
	}
	opts := a.Session.Options
	if !opts.ResumeFalseInterruption || opts.FalseInterruptionTimeout < 0 {
		return false
	}
	a.queueMu.Lock()
	current := a.currentSpeech
	if current == nil || current.IsInterrupted() || current.IsDone() || !current.AllowInterruptions {
		a.queueMu.Unlock()
		return false
	}
	a.queueMu.Unlock()

	a.falseInterruptionMu.Lock()
	if a.pausedSpeech != nil && a.pausedSpeech.handle == current {
		if skipIfPaused {
			a.falseInterruptionMu.Unlock()
			return false
		}
		a.falseInterruptionTimerSeq++
		if a.falseInterruptionTimer != nil {
			a.falseInterruptionTimer.Stop()
			a.falseInterruptionTimer = nil
		}
		a.pausedSpeech.timeout = timeout
		a.falseInterruptionMu.Unlock()
		return true
	}
	a.falseInterruptionTimerSeq++
	if a.falseInterruptionTimer != nil {
		a.falseInterruptionTimer.Stop()
		a.falseInterruptionTimer = nil
	}
	a.pausedSpeech = &pausedSpeechInfo{
		handle:     current,
		agentState: a.Session.AgentState(),
		timeout:    timeout,
	}
	a.falseInterruptionMu.Unlock()

	controller.PauseAudioOutput()
	source := "other"
	if len(trigger) > 0 {
		source = trigger[0]
	}
	a.Session.Logger().Infow("false_interruption.paused", "timeout", timeout.Seconds(), "handle", current.ID,
		"agent_state", a.Session.AgentState(), "trigger", source,
		"adaptive_vad_owned", a.adaptiveVADOwned.Load(), "adaptive_active", a.adaptiveInterruptionActive())
	if updateAgentState {
		a.Session.UpdateAgentState(AgentStateListening)
	}
	return true
}

// Caller holds userTurnMu. Held events are drained before the next onset.
func (a *AgentActivity) hasPendingUserTextLocked() bool {
	return a.pendingUserTranscriptPresent || strings.TrimSpace(a.pendingInterimTranscript) != "" || strings.TrimSpace(a.pendingPreflightTranscript) != ""
}

// Caller holds speechBoundaryMu, Session.mu, and userTurnMu (in that order). Only retire the still-empty
// candidate; accepted text and claimed/active session turns retain ownership.
func (a *AgentActivity) finishResolvedEmptyUserTurn(nextStartedAt time.Time) {
	candidate := a.resolvedEmptyTurn
	a.resolvedEmptyTurn = nil
	if candidate == nil || a.hasPendingUserTextLocked() || !candidate.startedAt.Equal(a.userTurnStartedAt) {
		return
	}
	endedAt := candidate.resolvedAt
	if nextStartedAt.Before(endedAt) {
		endedAt = nextStartedAt
	}
	if a.Session.finishEmptyUserTurnSpanLocked(candidate.span, endedAt, a.pendingSTTEvents) {
		a.pendingSTTEvents = nil
		a.userTurnStartedAt = time.Time{}
	}
}

func (a *AgentActivity) startFalseInterruptionTimer() {
	if a == nil {
		return
	}
	a.speechBoundaryMu.Lock()
	defer a.speechBoundaryMu.Unlock()
	if a.isUserSpeaking() {
		return
	}
	a.falseInterruptionMu.Lock()
	paused := a.pausedSpeech
	if paused == nil {
		a.falseInterruptionMu.Unlock()
		return
	}
	if a.falseInterruptionTimer != nil {
		a.falseInterruptionTimer.Stop()
	}
	timeout := paused.timeout
	a.armFalseInterruptionTimerLocked(paused, timeout)
	a.falseInterruptionMu.Unlock()
}

func (a *AgentActivity) cancelFalseInterruptionTimer() {
	if a == nil {
		return
	}
	a.falseInterruptionMu.Lock()
	a.falseInterruptionTimerSeq++
	if a.falseInterruptionTimer != nil {
		a.falseInterruptionTimer.Stop()
		a.falseInterruptionTimer = nil
	}
	a.falseInterruptionMu.Unlock()
}

// Caller holds falseInterruptionMu. A stopped timer may already be running,
// so bind its callback to both the timer generation and the speech epoch.
func (a *AgentActivity) armFalseInterruptionTimerLocked(paused *pausedSpeechInfo, timeout time.Duration) {
	a.falseInterruptionTimerSeq++
	timerSeq, speechSeq := a.falseInterruptionTimerSeq, a.userTurnSeq
	a.falseInterruptionTimer = time.AfterFunc(timeout, func() {
		a.resumeFalseInterruptionFor(paused, timerSeq, speechSeq)
	})
}

func (a *AgentActivity) resumeFalseInterruption() {
	if a == nil || a.Session == nil {
		return
	}
	a.falseInterruptionMu.Lock()
	paused, timerSeq, speechSeq := a.pausedSpeech, a.falseInterruptionTimerSeq, a.userTurnSeq
	a.falseInterruptionMu.Unlock()
	a.resumeFalseInterruptionFor(paused, timerSeq, speechSeq)
}

func (a *AgentActivity) resumeFalseInterruptionFor(paused *pausedSpeechInfo, timerSeq, speechSeq uint64) {
	a.speechBoundaryMu.Lock()
	a.falseInterruptionMu.Lock()
	if paused == nil || a.pausedSpeech != paused || a.falseInterruptionTimerSeq != timerSeq || a.userTurnSeq != speechSeq || a.isUserSpeaking() {
		a.falseInterruptionMu.Unlock()
		a.speechBoundaryMu.Unlock()
		return
	}
	a.pausedSpeech = nil
	if a.falseInterruptionTimer != nil {
		a.falseInterruptionTimer.Stop()
	}
	a.falseInterruptionTimer = nil
	a.falseInterruptionMu.Unlock()

	// STT-first: user speech that arrives while the agent is talking is buffered in
	// heldSTTEvents and is otherwise only flushed on a real interruption. When the barge-in
	// resolves here as a false interruption, a genuine (non-short) utterance would be silently
	// discarded. Commit it instead so we don't resume over the user.
	//
	// Evidence before decision: with timeout 0 (agent thinking) this fires the instant
	// speech ends, while the segment's Recognize round-trip (~300-450ms) is still in
	// flight — judging heldSTTEvents now sees an empty buffer and resumes over a user who
	// said something real (test8's lost text_len:15). If the last segment ended but no
	// transcript has landed yet, wait once for it before judging.
	if !paused.awaitedTranscript && a.recognizePendingForLastTurn() {
		paused.awaitedTranscript = true
		a.falseInterruptionMu.Lock()
		if a.pausedSpeech == nil {
			a.pausedSpeech = paused
			if a.falseInterruptionTimer != nil {
				a.falseInterruptionTimer.Stop()
			}
			a.armFalseInterruptionTimerLocked(paused, 500*time.Millisecond)
			a.falseInterruptionMu.Unlock()
			a.speechBoundaryMu.Unlock()
			return
		}
		// a new pause raced in; let its own lifecycle decide
		a.falseInterruptionMu.Unlock()
		a.speechBoundaryMu.Unlock()
		return
	}
	a.speechBoundaryMu.Unlock()
	if a.commitHeldBargeIn() {
		return
	}
	a.speechBoundaryMu.Lock()
	defer a.speechBoundaryMu.Unlock()
	a.falseInterruptionMu.Lock()
	stale := a.userTurnSeq != speechSeq || a.falseInterruptionTimerSeq != timerSeq || a.pausedSpeech != nil
	a.falseInterruptionMu.Unlock()
	if stale || a.isUserSpeaking() {
		return
	}

	resumed := false
	controller := a.Session.AudioOutputController()
	a.queueMu.Lock()
	current := a.currentSpeech
	a.queueMu.Unlock()
	if current == paused.handle && !paused.handle.IsDone() && controller != nil && controller.CanPauseAudioOutput() && a.Session.Options.ResumeFalseInterruption {
		// State restoration may flush held STT and re-enter speech callbacks.
		// Let those callbacks run, then revalidate before touching output/timing.
		a.speechBoundaryMu.Unlock()
		a.Session.UpdateAgentState(paused.agentState)
		a.speechBoundaryMu.Lock()
		a.falseInterruptionMu.Lock()
		stale = a.userTurnSeq != speechSeq || a.falseInterruptionTimerSeq != timerSeq || a.pausedSpeech != nil
		a.falseInterruptionMu.Unlock()
		if stale || a.isUserSpeaking() {
			return
		}
		resumed = true

		a.Session.Logger().Infow("false_interruption.resumed", "agent_state", paused.agentState)
	}
	if controller != nil && controller.CanPauseAudioOutput() {
		controller.ResumeAudioOutput()
	}

	if resumed {
		a.Session.mu.Lock()
		a.userTurnMu.Lock()
		if !a.hasPendingUserTextLocked() && !a.userTurnStartedAt.IsZero() {
			a.resolvedEmptyTurn = &resolvedEmptyUserTurn{startedAt: a.userTurnStartedAt, resolvedAt: time.Now(), span: a.Session.userTurnSpan}
		}
		a.userTurnMu.Unlock()
		a.Session.mu.Unlock()
	}
	a.Session.Logger().Infow("false_interruption.resolved", "resumed", resumed)
	a.Session.EmitAgentFalseInterruption(AgentFalseInterruptionEvent{Resumed: resumed})
}

// commitHeldBargeIn processes user speech buffered in heldSTTEvents while the agent was
// speaking, when a false interruption resolves. It returns true (caller must skip the resume)
// only when the buffer holds a real, non-short utterance; short/empty buffers return false so
// the sentence resumes as before. On commit it un-pauses output and stops holding so the
// replayed OnFinalTranscript is processed (not re-parked) and drives the interrupt + reply,
// exactly like a genuine barge-in.
func (a *AgentActivity) commitHeldBargeIn() bool {
	if a == nil || a.Session == nil {
		return false
	}
	a.userTurnMu.Lock()
	if !a.adaptiveInterruptionActive() {
		a.heldSTTEvents = slices.DeleteFunc(a.heldSTTEvents, func(ev *stt.SpeechEvent) bool {
			return ev != nil && ev.Type == stt.SpeechEventFinalTranscript && staleEndOnlyFinal(ev, a.endOnlyTranscriptCutoff)
		})
	}
	var b strings.Builder
	for _, ev := range a.heldSTTEvents {
		if ev == nil || ev.Type != stt.SpeechEventFinalTranscript || len(ev.Alternatives) == 0 {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(ev.Alternatives[0].Text)
	}
	heldText := strings.TrimSpace(b.String())
	a.userTurnMu.Unlock()
	if heldText == "" || a.shortInterruptionTranscript(heldText) {
		return false
	}

	a.Session.Logger().Infow("false_interruption.commit_held_barge_in", "transcript", heldText)
	if controller := a.Session.AudioOutputController(); controller != nil && controller.CanPauseAudioOutput() {
		controller.ResumeAudioOutput()
	}
	a.userTurnMu.Lock()
	a.holdSTTWhileAgentSpeaking = false
	a.ignoreUserTranscriptUntil = time.Time{}
	a.userTurnMu.Unlock()
	a.flushHeldSTTEvents()
	return true
}

func (a *AgentActivity) cancelPausedFalseInterruption(interrupt bool) *pausedSpeechInfo {
	if a == nil {
		return nil
	}
	a.falseInterruptionMu.Lock()
	paused := a.pausedSpeech
	a.pausedSpeech = nil
	a.falseInterruptionTimerSeq++
	if a.falseInterruptionTimer != nil {
		a.falseInterruptionTimer.Stop()
		a.falseInterruptionTimer = nil
	}
	a.falseInterruptionMu.Unlock()
	if paused == nil {
		return nil
	}
	if interrupt && !paused.handle.IsInterrupted() && paused.handle.AllowInterruptions {
		_ = paused.handle.Interrupt(false)
	}
	return paused
}

func (a *AgentActivity) resumeCanceledFalseInterruption(paused *pausedSpeechInfo) {
	if a == nil || a.Session == nil || paused == nil {
		return
	}
	controller := a.Session.AudioOutputController()
	if controller != nil && a.Session.Options.ResumeFalseInterruption {
		controller.ResumeAudioOutput()
	}
}

func (a *AgentActivity) resumeFinishedPausedSpeech(speech *SpeechHandle) {
	if a == nil || a.Session == nil || speech == nil {
		return
	}
	a.falseInterruptionMu.Lock()
	paused := a.pausedSpeech
	if paused == nil || paused.handle != speech {
		a.falseInterruptionMu.Unlock()
		return
	}
	a.pausedSpeech = nil
	a.falseInterruptionTimerSeq++
	if a.falseInterruptionTimer != nil {
		a.falseInterruptionTimer.Stop()
		a.falseInterruptionTimer = nil
	}
	a.falseInterruptionMu.Unlock()
	a.resumeCanceledFalseInterruption(paused)
}

func (a *AgentActivity) ClearUserTurn() {
	a.turnTelemetry.finishCurrent("dropped", time.Time{})
	a.Session.turnStream.reset(a, true)
	a.cancelPendingEOUDetection()

	a.discardFlushedSegments(nil)
	a.finishIncompleteSTTTurn(a.clearPendingUserTurn())

	if a.Session != nil {
		a.Session.mu.Lock()
		assistant := a.Session.Assistant
		a.Session.mu.Unlock()
		if clearer, ok := assistant.(realtimeAudioClearer); ok {
			if err := clearer.ClearAudio(); err != nil {
				a.Session.Logger().Warnw("failed to clear realtime audio", err)
			}
		}
		if clearer, ok := assistant.(inputTranscriptionClearer); ok {
			if err := clearer.ClearInputTranscription(); err != nil {
				a.Session.Logger().Warnw("failed to clear input transcription", err)
			}
		}
	}

	a.sttEOSReceived = false
	a.setSpeaking(false)
	a.notifyUserTurnUpdated()
	a.manualTurnCommitted = false
	a.userSpeechStartedAt = time.Time{}
	a.userSpeechStoppedAt = time.Time{}
	a.resetUserTurnLimitTracker()
	a.cancelPreemptiveGeneration()
}

func (a *AgentActivity) isUserSpeaking() bool {
	if a == nil {
		return false
	}
	a.speakingMu.RLock()
	defer a.speakingMu.RUnlock()
	return a.speaking
}

func (a *AgentActivity) setSpeaking(speaking bool) bool {
	a.speakingMu.Lock()
	wasSpeaking := a.speaking
	a.speaking = speaking
	a.speakingMu.Unlock()
	return wasSpeaking
}

func (a *AgentActivity) CommitUserTurn(ctx context.Context, opts CommitUserTurnOptions) (string, error) {
	requestedAt := time.Now()
	a.cancelPendingEOUDetection()
	a.falseInterruptionMu.Lock()
	speechSeq := a.userTurnSeq
	a.falseInterruptionMu.Unlock()
	if ctx == nil {
		ctx = a.ctx
	}
	if opts.TranscriptTimeout == 0 {
		opts.TranscriptTimeout = 2 * time.Second
	}
	ctx, cancelCommit := context.WithCancel(ctx)
	a.commitUserTurnMu.Lock()
	if a.commitUserTurnCancel != nil && a.userTurnHookActive == 0 {
		a.commitUserTurnCancel()
	}
	a.commitUserTurnSeq++
	commitSeq := a.commitUserTurnSeq
	a.commitUserTurnCancel = cancelCommit
	a.commitUserTurnActive++
	a.commitUserTurnMu.Unlock()
	a.notifyUserTurnUpdated()
	defer func() {
		a.commitUserTurnMu.Lock()
		if a.commitUserTurnSeq == commitSeq {
			a.commitUserTurnCancel = nil
		}
		a.commitUserTurnActive--
		a.commitUserTurnMu.Unlock()
		cancelCommit()
		a.notifyUserTurnUpdated()
	}()
	replyAlreadyGenerated := false
	generateReplyAfterHook := false
	pendingTranscriptBeforeRealtime := a.pendingFinalTranscriptPresent()
	if a.Session != nil && !opts.SkipRealtimeAudio {
		a.Session.mu.Lock()
		assistant := a.Session.Assistant
		activity := a.Session.activity
		a.Session.mu.Unlock()
		if realtimeTurnDetectionEnabled(assistant) {
			opts.SkipReply = true
		} else if committer, ok := assistant.(realtimeAudioCommitter); ok {
			if err := committer.CommitAudio(); err != nil {
				return "", err
			}
			if !opts.SkipReply && activity == a {
				if pendingTranscriptBeforeRealtime {
					generateReplyAfterHook = true
				} else {
					if _, err := a.Session.GenerateReplyWithOptions(ctx, GenerateReplyOptions{}); err != nil {
						return "", err
					}
					replyAlreadyGenerated = true
				}
			}
			if !replyAlreadyGenerated && !generateReplyAfterHook {
				opts.SkipReply = true
			}
		}
	}
	pipeline := a.sttPipeline()
	hasSTT := false
	if pipeline != nil {
		pipeline.mu.Lock()
		hasSTT = pipeline.stt != nil
		pipeline.mu.Unlock()
	}
	if opts.TranscriptTimeout > 0 {
		deadlineAt := time.Now().Add(opts.TranscriptTimeout)
		// Shutdown drains pending text after detaching the activity from the STT reader.
		var stream stt.RecognizeStream
		if pipeline != nil && !(a.Session.isTearingDown() && a.turnDetectionMode() == TurnDetectionModeManual) {
			stream = pipeline.manualFlushStream()
		}
		a.userTurnMu.Lock()
		present := a.pendingUserTranscriptPresent
		lastFinalTranscriptTime := a.lastFinalTranscriptTime
		finalSeq := a.finalTranscriptSeq
		emptySeq := a.emptyFinalSeq
		noFlush := make(chan struct{})
		hasInterim := a.pendingInterimTranscript != ""
		a.userTurnMu.Unlock()
		needNewFinal := present && !lastFinalTranscriptTime.IsZero() && requestedAt.Sub(lastFinalTranscriptTime) > 500*time.Millisecond
		if stream != nil {
			flushCtx, cancel := context.WithDeadline(ctx, deadlineAt)
			flushed := pipeline.flushSTT(flushCtx, stream, func() bool {
				a.sttFlushRequested.Store(true)
				return true
			}, func() { close(noFlush) })
			cancel()
			needNewFinal = needNewFinal || flushed
		}
		if (hasSTT || hasInterim) && (!present || needNewFinal) {
			deadline := time.NewTimer(time.Until(deadlineAt))
			defer deadline.Stop()
			for {
				a.userTurnMu.Lock()
				present := a.pendingUserTranscriptPresent
				emptyFinal := a.emptyFinalSeq != emptySeq
				newFinal := a.finalTranscriptSeq != finalSeq
				ch := a.userTurnUpdatedCh
				a.userTurnMu.Unlock()
				if emptyFinal || present && (!needNewFinal || newFinal) {
					break
				}
				select {
				case <-ch:
				case <-noFlush:
					goto collect
				case <-deadline.C:
					goto collect
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
		}
	}

collect:
	a.userTurnMu.Lock()
	transcript := a.pendingUserTranscript
	language := a.pendingUserLanguage
	confidence := a.pendingTranscriptConfidence
	present := a.pendingUserTranscriptPresent
	startedSpeakingAt := a.pendingStartedSpeakingAt
	stoppedSpeakingAt := a.pendingStoppedSpeakingAt
	transcriptionDelay := a.pendingTranscriptionDelay
	transcriptionDelaySet := a.pendingTranscriptionDelaySet

	sttRequestIDs := append([]string(nil), a.pendingSTTRequestIDs...)
	if started, stopped, delay, ok := a.finalTranscriptTiming(a.lastFinalTranscriptTime); ok {
		if startedSpeakingAt == nil {
			startedSpeakingAt = started
		}
		stoppedSpeakingAt = stopped
		transcriptionDelay = delay
		transcriptionDelaySet = true
	}
	preflightTranscript := a.pendingPreflightTranscript
	preflightConfidence := a.pendingPreflightConfidence
	interimTranscript := a.pendingInterimTranscript
	interimLanguage := a.pendingInterimLanguage
	interimSpeakerID := a.pendingInterimSpeakerID
	fallbackLanguage := ""
	fallbackSpeakerID := ""
	fallbackTranscript := ""
	fallbackFinal := false
	if preflightTranscript != "" {
		transcript = preflightTranscript
		confidence = preflightConfidence
		fallbackLanguage = interimLanguage
		fallbackSpeakerID = interimSpeakerID
		fallbackTranscript = interimTranscript
		present = true
		fallbackFinal = interimTranscript != ""
	}
	if preflightTranscript == "" && interimTranscript != "" {
		transcript = strings.TrimSpace(strings.Join([]string{transcript, interimTranscript}, " "))
		if !present {
			confidence = 1
		}
		fallbackLanguage = interimLanguage
		fallbackSpeakerID = interimSpeakerID
		fallbackTranscript = interimTranscript
		present = true
		fallbackFinal = true
	}
	if startedSpeakingAt == nil && (!a.userTurnStartedAt.IsZero() || !a.userSpeechStartedAt.IsZero()) {
		startedAt := a.userSpeechStartedAt
		if !a.userTurnStartedAt.IsZero() {
			startedAt = a.userTurnStartedAt
		}
		started := timeToUnixSeconds(startedAt)
		startedSpeakingAt = &started
	}
	a.flushedSegment = nil
	a.pendingUserTranscript = ""
	a.pendingUserLanguage = ""
	a.pendingTranscriptConfidence = 0
	a.pendingTranscriptConfidenceSum = 0
	a.pendingTranscriptConfidenceCount = 0
	a.pendingUserTranscriptPresent = false
	a.pendingReplayedFinal = false
	a.lastFinalTranscriptTime = time.Time{}
	a.pendingStartedSpeakingAt = nil
	a.pendingStoppedSpeakingAt = nil
	a.pendingTranscriptionDelay = 0
	a.pendingTranscriptionDelaySet = false
	a.pendingSTTRequestIDs = nil
	a.syntheticEOU = false
	a.syntheticEOUNotBefore = time.Time{}
	a.pendingInterimTranscript = ""
	a.pendingInterimLanguage = ""
	a.pendingInterimSpeakerID = ""
	a.pendingInterimConfidence = 0
	a.pendingPreflightTranscript = ""
	a.pendingPreflightConfidence = 0
	a.userTurnStartedAt = time.Time{}
	if !present || transcript == "" || (!fallbackFinal && rejectsZeroConfidenceTranscript(transcript, confidence)) {
		a.userTurnMu.Unlock()
		return "", nil
	}
	events := a.pendingSTTEvents
	a.pendingSTTEvents = nil
	a.userTurnMu.Unlock()

	if fallbackFinal && a.Session != nil {
		a.Session.EmitUserInputTranscribed(UserInputTranscribedEvent{
			Language:   fallbackLanguage,
			Transcript: fallbackTranscript,
			IsFinal:    true,
			SpeakerID:  fallbackSpeakerID,
		})
	}
	if a.turnDetectionMode() == TurnDetectionModeManual {
		a.manualTurnCommitted = true
	}
	if _, err := a.completeUserTurn(ctx, EndOfTurnInfo{
		manualCommit:           true,
		sttEvents:              events,
		SkipReply:              opts.SkipReply,
		ReplyAlreadyGenerated:  replyAlreadyGenerated,
		GenerateReplyAfterHook: generateReplyAfterHook,
		NewTranscript:          transcript,
		Language:               firstNonEmpty(language, fallbackLanguage),
		TranscriptConfidence:   confidence,
		TranscriptionDelay:     transcriptionDelay,
		TranscriptionDelaySet:  transcriptionDelaySet,
		StartedSpeakingAt:      startedSpeakingAt,
		StoppedSpeakingAt:      stoppedSpeakingAt,
		sttRequestIDs:          sttRequestIDs,
	}); err != nil {
		return transcript, err
	}
	a.clearCommittedSpeechTiming(speechSeq)
	return transcript, nil
}

func (a *AgentActivity) clearCommittedSpeechTiming(speechSeq uint64) {
	if a == nil || a.isUserSpeaking() {
		return
	}
	a.falseInterruptionMu.Lock()
	defer a.falseInterruptionMu.Unlock()
	if a.userTurnSeq != speechSeq {
		return
	}
	a.userTurnMu.Lock()
	a.userSpeechStartedAt = time.Time{}
	a.userSpeechStoppedAt = time.Time{}
	a.userTurnMu.Unlock()
}

func (a *AgentActivity) shouldIgnoreManualCommittedSTT(evType stt.SpeechEventType) bool {
	if a == nil || a.turnDetectionMode() != TurnDetectionModeManual || !a.manualTurnCommitted {
		return false
	}
	if evType == stt.SpeechEventInterimTranscript {
		return true
	}
	a.commitUserTurnMu.Lock()
	activeHook := a.userTurnHookActive > 0
	a.commitUserTurnMu.Unlock()
	return !activeHook
}

func (a *AgentActivity) completeUserTurn(ctx context.Context, info EndOfTurnInfo) (reply *SpeechHandle, completionErr error) {
	if info.eouTrace != nil {
		a.turnTelemetry.finish(info.eouTrace, "committed", time.Time{})
	}
	if !info.detectorCommitted {
		a.Session.turnStream.reset(a, false)
	}
	turnSeq := a.nextUserTurnCompletionSeq()
	a.userTurnCompletionMu.Lock()
	defer a.userTurnCompletionMu.Unlock()
	if info.lateFinals != nil {
		defer func() {
			answered := info.lateFinals.stopped || completionErr == nil && (reply != nil || !a.hasLLMModel())
			a.finishLateFinals(info.lateFinals, answered)
		}()
	}
	if info.manualCommit {
		info.eouTrace = a.beginEOUTrace(ctx, info, "manual")
		a.turnTelemetry.finish(info.eouTrace, "committed", time.Time{})
	}
	if info.StoppedSpeakingAt == nil && info.detachedSpan == nil {
		a.userTurnMu.Lock()
		if !a.userSpeechStoppedAt.IsZero() {
			stopped := timeToUnixSeconds(a.userSpeechStoppedAt)
			info.StoppedSpeakingAt = &stopped
		}
		a.userTurnMu.Unlock()
	}
	if !info.EndOfTurnDelaySet && info.EndOfTurnDelay == 0 {
		info.EndOfTurnDelay = computeEndOfTurnDelay(
			info.StartedSpeakingAt,
			info.StoppedSpeakingAt,
			timeToUnixSeconds(time.Now()),
		)
		info.EndOfTurnDelaySet = validSpeechTiming(info.StartedSpeakingAt, info.StoppedSpeakingAt)
	}

	if len(info.sttRequestIDs) == 0 && info.detachedSpan == nil {
		a.userTurnMu.Lock()
		info.sttRequestIDs = append([]string(nil), a.pendingSTTRequestIDs...)
		a.pendingSTTRequestIDs = nil
		a.userTurnMu.Unlock()
	}
	hookParentCtx := ctx
	if a.Session != nil {
		var userTurnSpan trace.Span
		if info.detachedSpan != nil {
			userTurnSpan = info.detachedSpan
			defer userTurnSpan.End()
		} else if info.eouTrace != nil {
			userTurnSpan = info.eouTrace.wait.user
		} else {
			userTurnSpan = a.Session.ensureUserTurnSpan(ctx)
		}
		hookParentCtx = trace.ContextWithSpan(ctx, userTurnSpan)
		sttProvider := a.Session.STT
		attrs := []attribute.KeyValue{
			attribute.String(telemetry.AttrUserTranscript, info.NewTranscript),
			attribute.Float64(telemetry.AttrTranscriptConfidence, info.TranscriptConfidence),
		}
		if info.EndOfTurnDelaySet || info.EndOfTurnDelay != 0 {
			attrs = append(attrs, attribute.Float64(telemetry.AttrEndOfTurnDelay, info.EndOfTurnDelay))
		}
		if info.TranscriptionDelaySet || info.TranscriptionDelay != 0 {
			attrs = append(attrs, attribute.Float64(telemetry.AttrTranscriptionDelay, info.TranscriptionDelay))
		}

		if len(info.sttRequestIDs) > 0 {
			attrs = append(attrs, attribute.StringSlice(telemetry.AttrProviderRequestIDs, info.sttRequestIDs))
		}
		if sttProvider != nil {
			attrs = append(attrs,
				attribute.String(telemetry.AttrGenAIRequestModel, stt.Model(sttProvider)),
				attribute.String(telemetry.AttrGenAIProviderName, stt.Provider(sttProvider)),
			)
		}
		stampSTTEvents(userTurnSpan, info.sttEvents)
		userTurnSpan.SetAttributes(attrs...)
		if info.detachedSpan == nil {
			defer a.Session.finishUserTurnSpan(userTurnSpan)
		}
	}

	if rejectsZeroConfidenceTranscript(info.NewTranscript, info.TranscriptConfidence) {
		a.cancelPreemptiveGeneration()
		a.Session.Logger().Warnw("skipping zero-confidence user turn", nil, "transcript", info.NewTranscript)
		return nil, nil
	}
	confidence := info.TranscriptConfidence
	newMsg := &llm.ChatMessage{
		Role:                 llm.ChatRoleUser,
		Content:              []llm.ChatContent{{Text: info.NewTranscript}},
		TranscriptConfidence: &confidence,
		CreatedAt:            time.Now(),
	}
	if a.realtimeServerTurnDetectionEnabled() {
		a.cancelPreemptiveGeneration()
		a.resetPreemptiveGenerationCount()
		return nil, nil
	}
	if info.SkipReply {
		a.cancelPreemptiveGeneration()
		a.resetPreemptiveGenerationCount()
		newMsg.Metrics = metricsReportFromEndOfTurn(info, 0, a.Session.STT)
		a.commitUserMessage(newMsg)
		return nil, nil
	}
	a.queueMu.Lock()
	currentSpeech := a.currentSpeech
	schedulingPaused := a.schedulingPaused || a.schedulingDraining
	a.queueMu.Unlock()
	if currentSpeech != nil && !currentSpeech.AllowInterruptions && !currentSpeech.IsInterrupted() && !currentSpeech.IsDone() {
		a.cancelPreemptiveGeneration()
		a.resetPreemptiveGenerationCount()
		a.Session.Logger().Warnw("skipping reply to user input, current speech generation cannot be interrupted", nil, "userInput", info.NewTranscript)
		if a.Session != nil && a.Session.Options.RecordUncommittedTranscript {
			a.recordTranscriptOnlyUserMessage(info.NewTranscript, info.TranscriptConfidence)
		}
		return nil, nil
	}
	if a.shouldSkipShortInterruption(currentSpeech, info.NewTranscript) {
		a.cancelPreemptiveGeneration()
		return nil, nil
	}
	if schedulingPaused {
		a.cancelPreemptiveGeneration()
		a.Session.Logger().Warnw("skipping on_user_turn_completed, speech scheduling is paused", nil, "userInput", info.NewTranscript)
		if a.Session != nil && a.Session.isClosing() {
			newMsg.Metrics = metricsReportFromEndOfTurn(info, 0, a.Session.STT)
			a.commitUserMessage(newMsg)
		} else if a.Session != nil && a.Session.Options.RecordUncommittedTranscript {
			a.recordTranscriptOnlyUserMessage(info.NewTranscript, info.TranscriptConfidence)
		}
		return nil, nil
	}
	a.resetPreemptiveGenerationCount()
	if currentSpeech != nil && !currentSpeech.IsInterrupted() && !currentSpeech.IsDone() {
		paused := a.cancelPausedFalseInterruption(false)
		if err := currentSpeech.Interrupt(false); err != nil {
			return nil, err
		}
		if err := currentSpeech.Wait(ctx); err != nil {
			return nil, err
		}
		if a.Session != nil {
			a.Session.mu.Lock()
			assistant := a.Session.Assistant
			a.Session.mu.Unlock()
			if interrupter, ok := assistant.(realtimeInterrupter); ok {
				if err := interrupter.Interrupt(); err != nil {
					return nil, err
				}
			}
		}
		a.resumeCanceledFalseInterruption(paused)
	}

	chatCtx := a.RetrieveChatCtx().Copy()
	hookStart := time.Now()
	a.commitUserTurnMu.Lock()
	a.userTurnHookActive++
	a.commitUserTurnMu.Unlock()
	err := func() error {
		hookCtx, span := telemetry.StartSpan(hookParentCtx, "on_user_turn_completed", trace.WithAttributes(attribute.String(telemetry.AttrAgentLabel, a.Agent.Label())))
		defer span.End()
		err := a.AgentIntf.OnUserTurnCompleted(hookCtx, chatCtx, newMsg)
		var stop llm.StopResponse
		if errors.As(err, &stop) {
			span.AddEvent("stop_response")
		} else {
			recordInferenceSpanError(hookCtx, span, err)
		}
		return err
	}()
	a.commitUserTurnMu.Lock()
	a.userTurnHookActive--
	a.commitUserTurnMu.Unlock()
	a.notifyUserTurnUpdated()
	if err != nil {
		var stopResponse llm.StopResponse
		if errors.As(err, &stopResponse) {
			if info.lateFinals != nil {
				info.lateFinals.stopped = true
			}
			a.cancelPreemptiveGeneration()
			return nil, nil
		}
		a.cancelPreemptiveGeneration()
		a.Session.Logger().Errorw("error occurred during on_user_turn_completed", err)
		return nil, nil
	}
	hookDelay := time.Since(hookStart).Seconds()
	newMsg.Metrics = metricsReportFromEndOfTurn(info, hookDelay, a.Session.STT)
	a.commitUserMessage(newMsg)
	if info.ReplyAlreadyGenerated {
		a.cancelPreemptiveGeneration()
		return nil, nil
	}
	if info.GenerateReplyAfterHook {
		a.cancelPreemptiveGeneration()
		if a.Session == nil {
			return nil, nil
		}
		userInitiated := false
		handle, err := a.Session.GenerateReplyWithOptions(ctx, GenerateReplyOptions{
			UserMessage:   newMsg,
			ChatCtx:       chatCtx,
			InputModality: "audio",
			UserInitiated: &userInitiated,
		})
		if err != nil {
			return nil, err
		}
		a.interruptObsoleteUserTurnReply(turnSeq, handle)
		a.emitEOUMetrics(handle, info, hookDelay)
		return handle, nil
	}
	if !a.hasLLMModel() || a.Session == nil {
		a.cancelPreemptiveGeneration()
		return nil, nil
	}
	a.queueMu.Lock()
	schedulingPaused = a.schedulingPaused || a.schedulingDraining
	a.queueMu.Unlock()
	if schedulingPaused {
		a.cancelPreemptiveGeneration()
		a.Session.Logger().Warnw("skipping reply to user input, speech scheduling is paused", nil, "userInput", info.NewTranscript)
		return nil, nil
	}
	handle, err := a.usePreemptiveGenerationIfMatching(chatCtx, newMsg)
	if err != nil {
		return nil, err
	}
	if handle == nil {
		userInitiated := false
		handle, err = a.Session.GenerateReplyWithOptions(ctx, GenerateReplyOptions{
			UserMessage:   newMsg,
			ChatCtx:       chatCtx,
			InputModality: "audio",
			UserInitiated: &userInitiated,
		})
		if err != nil {
			return nil, err
		}
	}
	a.interruptObsoleteUserTurnReply(turnSeq, handle)
	a.emitEOUMetrics(handle, info, hookDelay)
	return handle, nil
}

func (a *AgentActivity) nextUserTurnCompletionSeq() uint64 {
	a.commitUserTurnMu.Lock()
	defer a.commitUserTurnMu.Unlock()
	a.userTurnCompletionSeq++
	return a.userTurnCompletionSeq
}

func (a *AgentActivity) interruptObsoleteUserTurnReply(turnSeq uint64, handle *SpeechHandle) {
	if a == nil || handle == nil {
		return
	}
	a.commitUserTurnMu.Lock()
	obsolete := a.userTurnCompletionSeq != turnSeq
	a.commitUserTurnMu.Unlock()
	if obsolete {
		_ = handle.Interrupt(false)
	}
}

func (a *AgentActivity) emitEOUMetrics(handle *SpeechHandle, info EndOfTurnInfo, hookDelay float64) {
	if a == nil || a.Session == nil || handle == nil {
		return
	}
	mode := a.turnDetectionMode()
	metadata := (*telemetry.Metadata)(nil)
	if mode != "" {
		metadata = &telemetry.Metadata{
			ModelName:     "unknown",
			ModelProvider: string(mode),
		}
	}
	a.Session.EmitMetricsCollected(&telemetry.EOUMetrics{
		Timestamp:                time.Now(),
		EndOfUtteranceDelay:      info.EndOfTurnDelay,
		TranscriptionDelay:       info.TranscriptionDelay,
		OnUserTurnCompletedDelay: hookDelay,
		SpeechID:                 handle.ID,
		Metadata:                 metadata,
	})
}

func (a *AgentActivity) shouldSkipShortInterruption(currentSpeech *SpeechHandle, transcript string) bool {
	a.falseInterruptionMu.Lock()
	if currentSpeech == nil && a.pausedSpeech != nil {
		currentSpeech = a.pausedSpeech.handle
	}
	a.falseInterruptionMu.Unlock()
	skip := false
	switch {
	case currentSpeech == nil:
	case !currentSpeech.AllowInterruptions:
	case currentSpeech.IsInterrupted():
	case currentSpeech.IsDone():
	case !a.InterruptionEnabled():
	default:
		skip = a.shortInterruptionTranscript(transcript)
	}
	return skip
}

func (a *AgentActivity) shortInterruptionTranscript(transcript string) bool {
	if a.Session == nil || a.Session.Options.MinInterruptionWords <= 0 {
		return false
	}
	if !a.hasSTTModel() {
		return false
	}
	var wordCount int
	if a.Session.Options.WordTokenizer != nil {
		wordCount = len(a.Session.Options.WordTokenizer.Tokenize(transcript, ""))
	} else {
		wordCount = len(tokenize.SplitWords(transcript, true, true, false))
	}
	return wordCount < a.Session.Options.MinInterruptionWords
}

func (a *AgentActivity) realtimeServerTurnDetectionEnabled() bool {
	if a == nil || a.Session == nil {
		return false
	}
	a.Session.mu.Lock()
	assistant := a.Session.Assistant
	a.Session.mu.Unlock()
	return realtimeTurnDetectionEnabled(assistant)
}

func (a *AgentActivity) currentInterruptionTranscript() string {
	if a == nil {
		return ""
	}
	a.userTurnMu.Lock()
	defer a.userTurnMu.Unlock()
	if a.pendingInterimTranscript != "" {
		return a.pendingInterimTranscript
	}
	return a.pendingUserTranscript
}

func (a *AgentActivity) checkUserTurnLimit(transcript string) {
	if a == nil || a.Session == nil || transcript == "" {
		return
	}
	maxWords := a.Session.Options.UserTurnLimitMaxWords
	maxDuration := a.Session.Options.UserTurnLimitMaxDuration
	if maxWords <= 0 && maxDuration <= 0 {
		return
	}

	now := time.Now()
	a.userTurnMu.Lock()
	if a.userTurnLimitStartedAt.IsZero() {
		if !a.userSpeechStartedAt.IsZero() {
			a.userTurnLimitStartedAt = a.userSpeechStartedAt
		} else {
			a.userTurnLimitStartedAt = now
		}
	}
	wordCount := a.userTurnLimitWordCount + a.countUserTurnWordsLocked(transcript)
	accumulated := strings.TrimSpace(strings.TrimSpace(a.userTurnLimitTranscript) + " " + strings.TrimSpace(transcript))
	a.userTurnLimitWordCount = wordCount
	a.userTurnLimitTranscript = accumulated
	duration := now.Sub(a.userTurnLimitStartedAt)
	wordsExceeded := maxWords > 0 && wordCount >= maxWords
	durationExceeded := maxDuration > 0 && duration.Seconds() >= maxDuration
	a.userTurnMu.Unlock()

	if !wordsExceeded && !durationExceeded {
		return
	}
	a.Session.EmitUserTurnExceeded(UserTurnExceededEvent{
		Transcript:            transcript,
		AccumulatedTranscript: accumulated,
		AccumulatedWordCount:  wordCount,
		Duration:              duration,
	})
}

func (a *AgentActivity) countUserTurnWordsLocked(transcript string) int {
	if a.Session != nil && a.Session.Options.WordTokenizer != nil {
		return len(a.Session.Options.WordTokenizer.Tokenize(transcript, ""))
	}
	return len(tokenize.SplitWords(transcript, true, true, false))
}

func (a *AgentActivity) resetUserTurnLimitTracker() {
	if a == nil {
		return
	}
	a.userTurnMu.Lock()
	a.userTurnLimitStartedAt = time.Time{}
	a.userTurnLimitTranscript = ""
	a.userTurnLimitWordCount = 0
	a.userTurnMu.Unlock()
}

func (a *AgentActivity) maybeStartPreemptiveGeneration(transcript string, confidence float64) {
	if a == nil || a.Agent == nil || a.Session == nil || transcript == "" {
		return
	}
	opts := a.Session.Options
	mode := a.turnDetectionMode()
	if !opts.PreemptiveGeneration || !a.hasLLMModel() || mode == TurnDetectionModeManual || mode == TurnDetectionModeRealtimeLLM {
		return
	}
	a.falseInterruptionMu.Lock()
	pausedForFalseInterruption := a.pausedSpeech != nil
	a.falseInterruptionMu.Unlock()
	if pausedForFalseInterruption && a.shortInterruptionTranscript(transcript) {
		// paused + short barge-in -> let the false-interruption resume the sentence, don't pre-generate a reply
		return
	}
	a.queueMu.Lock()
	schedulingPaused := a.schedulingPaused || a.schedulingDraining
	currentSpeech := a.currentSpeech
	a.queueMu.Unlock()
	if schedulingPaused || (currentSpeech != nil && !currentSpeech.IsInterrupted()) {
		return
	}
	a.cancelPreemptiveGeneration()
	if opts.PreemptiveGenerationMaxSpeechDuration > 0 && !a.userSpeechStartedAt.IsZero() &&
		time.Since(a.userSpeechStartedAt).Seconds() > opts.PreemptiveGenerationMaxSpeechDuration {
		return
	}

	a.preemptiveMu.Lock()
	if a.preemptiveGenerationCount >= opts.PreemptiveGenerationMaxRetries {
		a.preemptiveMu.Unlock()
		return
	}
	a.preemptiveGenerationCount++
	a.preemptiveMu.Unlock()

	msg := &llm.ChatMessage{
		Role:                 llm.ChatRoleUser,
		Content:              []llm.ChatContent{{Text: transcript}},
		TranscriptConfidence: &confidence,
		CreatedAt:            time.Now(),
	}
	chatCtx := a.RetrieveChatCtx().Copy()
	scheduleSpeech := false
	userInitiated := false
	handle, err := a.Session.GenerateReplyWithOptions(a.ctx, GenerateReplyOptions{
		UserMessage:    msg,
		ChatCtx:        chatCtx,
		InputModality:  "audio",
		ScheduleSpeech: &scheduleSpeech,
		UserInitiated:  &userInitiated,
	})
	if err != nil {
		a.Session.Logger().Warnw("failed to start preemptive generation", err, "transcript", transcript)
		return
	}

	a.preemptiveMu.Lock()
	a.preemptiveGeneration = &preemptiveGeneration{
		speech:     handle,
		transcript: transcript,
		chatCtx:    chatCtx.Copy(),
		toolsKey:   a.currentToolsKey(),
		toolChoice: a.currentToolChoice(),
		createdAt:  time.Now(),
	}
	a.preemptiveMu.Unlock()
	if assistant, ok := a.Session.Assistant.(preemptiveSpeechAssistant); ok {
		go assistant.OnSpeechPreemptive(a.ctx, handle)
	}
}

func (a *AgentActivity) usePreemptiveGenerationIfMatching(chatCtx *llm.ChatContext, newMsg *llm.ChatMessage) (*SpeechHandle, error) {
	if a == nil || a.Session == nil || newMsg == nil {
		return nil, nil
	}
	a.preemptiveMu.Lock()
	preemptive := a.preemptiveGeneration
	a.preemptiveGeneration = nil
	a.preemptiveMu.Unlock()
	if preemptive == nil {
		return nil, nil
	}
	matches := preemptive.transcript == newMsg.TextContent() &&
		preemptive.chatCtx.IsEquivalent(chatCtx) &&
		preemptive.toolsKey == a.currentToolsKey() &&
		reflect.DeepEqual(preemptive.toolChoice, a.currentToolChoice())
	if !matches {
		_ = preemptive.speech.Interrupt(true)
		return nil, nil
	}
	preemptive.speech.Generation.UserMessage = newMsg
	if err := a.ScheduleSpeech(preemptive.speech, SpeechPriorityNormal, false); err != nil {
		return nil, err
	}
	// Do NOT emit preemptive.userMsg here: commitUserMessage(newMsg) already emitted
	// this user message before the preemptive-match branch runs, and a second emit
	// duplicates the user line in ChatCtx and every transcript built from it.
	a.Session.watchActiveRunSpeechHandle(preemptive.speech)
	a.Session.Logger().Debugw("using preemptive generation", "preemptiveLeadTime", time.Since(preemptive.createdAt).Seconds())
	return preemptive.speech, nil
}

func (a *AgentActivity) cancelPreemptiveGeneration() {
	if a == nil {
		return
	}
	a.preemptiveMu.Lock()
	preemptive := a.preemptiveGeneration
	a.preemptiveGeneration = nil
	a.preemptiveMu.Unlock()
	if preemptive != nil {
		_ = preemptive.speech.Interrupt(true)
	}
}

func (a *AgentActivity) resetPreemptiveGenerationCount() {
	if a == nil {
		return
	}
	a.preemptiveMu.Lock()
	a.preemptiveGenerationCount = 0
	a.preemptiveMu.Unlock()
}

func (a *AgentActivity) currentToolsKey() string {
	if a == nil {
		return ""
	}
	tools := a.Tools()
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		if named, ok := tool.(interface{ Name() string }); ok && named.Name() != "" {
			names = append(names, named.Name())
		}
	}
	sort.Strings(names)
	return strings.Join(names, "\x00")
}

func (a *AgentActivity) currentToolChoice() llm.ToolChoice {
	if a == nil || a.Session == nil {
		return nil
	}
	return a.Session.Options.ToolChoice
}

func metricsReportFromEndOfTurn(info EndOfTurnInfo, onUserTurnCompletedDelay float64, sttProvider stt.STT) map[string]any {
	metrics := make(map[string]any)
	if sttProvider != nil {
		metrics["stt_metadata"] = map[string]any{
			modelNameMetricKey:     stt.Model(sttProvider),
			modelProviderMetricKey: stt.Provider(sttProvider),
		}
	}
	if info.StartedSpeakingAt != nil {
		metrics["started_speaking_at"] = *info.StartedSpeakingAt
	}
	if info.StoppedSpeakingAt != nil {
		metrics["stopped_speaking_at"] = *info.StoppedSpeakingAt
	}
	if info.TranscriptionDelaySet || info.TranscriptionDelay != 0 {
		metrics["transcription_delay"] = info.TranscriptionDelay
	}
	if info.EndOfTurnDelaySet || info.EndOfTurnDelay != 0 {
		metrics["end_of_turn_delay"] = info.EndOfTurnDelay
	}
	metrics["on_user_turn_completed_delay"] = onUserTurnCompletedDelay
	return metrics
}

func rejectsZeroConfidenceTranscript(transcript string, confidence float64) bool {
	return strings.TrimSpace(transcript) != "" && confidence <= 0
}

func (a *AgentActivity) commitUserMessage(msg *llm.ChatMessage) {
	if msg == nil || msg.TextContent() == "" {
		return
	}
	chatCtxMu := a.Agent.chatContextMutex()
	chatCtxMu.Lock()
	if a.Agent.ChatCtx == nil {
		a.Agent.ChatCtx = llm.NewChatContext()
	}
	if msg.Role == llm.ChatRoleUser {
		stampUserSpeechStart(a.Agent.ChatCtx, msg)
	}
	a.Agent.ChatCtx.Append(msg)
	chatCtxMu.Unlock()
	if a.Session != nil {
		a.Session.EmitConversationItemAdded(msg)
	}
}

func stampUserSpeechStart(chatCtx *llm.ChatContext, msg *llm.ChatMessage) {
	started, ok := msg.Metrics["started_speaking_at"].(float64)
	if !ok || !(started > 0) || math.IsInf(started, 0) {
		return
	}
	at := unixSecondsToTime(started)
	if at.After(msg.CreatedAt) {
		return
	}
	for i := len(chatCtx.Items) - 1; i >= 0; i-- {
		if prev, ok := chatCtx.Items[i].(*llm.ChatMessage); ok && prev.Role == llm.ChatRoleUser {
			if !at.After(prev.CreatedAt) {
				return
			}
			break
		}
	}
	msg.CreatedAt = at
}

func (a *AgentActivity) recordTranscriptOnlyUserMessage(transcript string, confidence float64) {
	transcript = strings.TrimSpace(transcript)
	if transcript == "" {
		return
	}
	chatCtxMu := a.Agent.chatContextMutex()
	chatCtxMu.Lock()
	defer chatCtxMu.Unlock()
	if a.Agent.ChatCtx == nil {
		a.Agent.ChatCtx = llm.NewChatContext()
	}
	a.Agent.ChatCtx.Append(&llm.ChatMessage{
		Role:                 llm.ChatRoleUser,
		Content:              []llm.ChatContent{{Text: transcript}},
		TranscriptConfidence: &confidence,
		CreatedAt:            time.Now(),
		TranscriptOnly:       true,
	})
}

func (a *AgentActivity) ownedByCommittedTurnLocked(speechSeq uint64, held bool) bool {
	if speechSeq == 0 || speechSeq != a.committedSpeechSeq {
		return false
	}
	if held || a.lateFinalPendingSeq == speechSeq {
		return true
	}
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return len(a.speechQueue) > 0 || (a.currentSpeech != nil && !a.currentSpeech.IsDone())
}

type queuedLateFinal struct {
	speechSeq uint64
	ev        *stt.SpeechEvent
	msg       *llm.ChatMessage
}

type lateFinalTurn struct {
	speechSeq uint64
	stopped   bool
	replay    []*stt.SpeechEvent
}

func (a *AgentActivity) finishLateFinals(turn *lateFinalTurn, answered bool) {
	a.queueMu.Lock()
	paused := a.schedulingPaused || a.schedulingDraining
	a.queueMu.Unlock()
	canReplay := !answered && !paused && a.ctx.Err() == nil && a.speechEpoch() == turn.speechSeq
	for {
		a.userTurnMu.Lock()
		if !answered && a.committedSpeechSeq == turn.speechSeq {
			a.committedSpeechSeq = 0
		}
		n := 0
		for n < len(a.lateFinalQueue) && a.lateFinalQueue[n].speechSeq <= turn.speechSeq {
			n++
		}
		if n == 0 {
			if a.lateFinalPendingSeq == turn.speechSeq {
				a.lateFinalPendingSeq = 0
			}
			a.userTurnMu.Unlock()
			return
		}
		queued := a.lateFinalQueue[:n]
		a.lateFinalQueue = a.lateFinalQueue[n:]
		a.userTurnMu.Unlock()
		for _, item := range queued {
			if canReplay {
				turn.replay = append(turn.replay, item.ev)
			} else {
				a.commitUserMessage(item.msg)
			}
		}
	}
}

func (a *AgentActivity) clearPendingUserTurn() []sttTraceEvent {
	a.sttFlushRequested.Store(false)
	a.userTurnMu.Lock()
	defer a.userTurnMu.Unlock()
	return a.clearPendingUserTurnLocked()
}

func (a *AgentActivity) clearPendingUserTurnLocked() []sttTraceEvent {
	a.flushedSegment = nil
	a.pendingUserTranscript = ""
	a.pendingUserLanguage = ""
	a.pendingTranscriptConfidence = 0
	a.pendingTranscriptConfidenceSum = 0
	a.pendingTranscriptConfidenceCount = 0
	a.pendingUserTranscriptPresent = false
	a.pendingReplayedFinal = false
	a.lastFinalTranscriptTime = time.Time{}
	a.pendingStartedSpeakingAt = nil
	a.pendingStoppedSpeakingAt = nil
	a.pendingTranscriptionDelay = 0
	a.pendingTranscriptionDelaySet = false
	a.pendingSTTRequestIDs = nil
	a.syntheticEOU = false
	a.syntheticEOUNotBefore = time.Time{}
	a.pendingInterimTranscript = ""
	a.pendingInterimLanguage = ""
	a.pendingInterimSpeakerID = ""
	a.pendingInterimConfidence = 0
	a.pendingPreflightTranscript = ""
	a.pendingPreflightConfidence = 0
	a.userTurnStartedAt = time.Time{}
	events := a.pendingSTTEvents
	a.pendingSTTEvents = nil
	return events
}

func (a *AgentActivity) notifyUserTurnUpdated() {
	a.userTurnMu.Lock()
	ch := a.userTurnUpdatedCh
	a.userTurnMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (a *AgentActivity) setInterimCommittedTurn(v bool) {
	a.userTurnMu.Lock()
	a.interimCommittedTurn = v
	a.userTurnMu.Unlock()
}

func (a *AgentActivity) pendingFinalEndOfTurnInfo() EndOfTurnInfo {
	a.userTurnMu.Lock()
	defer a.userTurnMu.Unlock()

	var info EndOfTurnInfo
	switch {
	case a.pendingUserTranscriptPresent:
		info = EndOfTurnInfo{
			finalPrefixSeq:        a.finalTranscriptSeq,
			NewTranscript:         a.pendingUserTranscript,
			Language:              a.pendingUserLanguage,
			TranscriptConfidence:  a.pendingTranscriptConfidence,
			TranscriptionDelay:    a.pendingTranscriptionDelay,
			TranscriptionDelaySet: a.pendingTranscriptionDelaySet,
			StartedSpeakingAt:     a.pendingStartedSpeakingAt,
			StoppedSpeakingAt:     a.pendingStoppedSpeakingAt,
		}
	case a.Session != nil && a.Session.Options.CommitOnInterimWhenNoFinal && a.pendingInterimTranscript != "":
		// No STT final yet: fall back to the latest interim so VAD end-of-speech
		// still bounds the wait to the endpointing delay instead of blocking on the
		// STT provider's final latency (see CommitOnInterimWhenNoFinal). Default the
		// confidence to 1 when the provider didn't report one for the interim, same
		// as the manual-commit interim fallback above, so a zero/unset interim
		// confidence never trips rejectsZeroConfidenceTranscript in completeUserTurn.
		interimConfidence := a.pendingInterimConfidence
		if interimConfidence <= 0 {
			interimConfidence = 1
		}
		info = EndOfTurnInfo{
			NewTranscript:        a.pendingInterimTranscript,
			Language:             a.pendingInterimLanguage,
			TranscriptConfidence: interimConfidence,
			StartedSpeakingAt:    a.pendingStartedSpeakingAt,
			StoppedSpeakingAt:    a.pendingStoppedSpeakingAt,
			FromInterimFallback:  true,
		}
	}
	info.endpointingNotBefore = a.syntheticEOUNotBefore

	info.sttRequestIDs = append([]string(nil), a.pendingSTTRequestIDs...)
	if info.StartedSpeakingAt == nil && (!a.userTurnStartedAt.IsZero() || !a.userSpeechStartedAt.IsZero()) {
		startedAt := a.userSpeechStartedAt
		if !a.userTurnStartedAt.IsZero() {
			startedAt = a.userTurnStartedAt
		}
		started := timeToUnixSeconds(startedAt)
		info.StartedSpeakingAt = &started
	}
	if info.StoppedSpeakingAt == nil && !a.userSpeechStoppedAt.IsZero() {
		stopped := timeToUnixSeconds(a.userSpeechStoppedAt)
		info.StoppedSpeakingAt = &stopped
	}
	if started, stopped, delay, ok := a.finalTranscriptTiming(a.lastFinalTranscriptTime); ok {
		if info.StartedSpeakingAt == nil {
			info.StartedSpeakingAt = started
		}
		info.StoppedSpeakingAt = stopped
		info.TranscriptionDelay = delay
		info.TranscriptionDelaySet = true
	}
	return info
}

func (a *AgentActivity) noteSTTRequestID(requestID string) {
	if a == nil || requestID == "" {
		return
	}

	a.userTurnMu.Lock()
	defer a.userTurnMu.Unlock()

	if !slices.Contains(a.pendingSTTRequestIDs, requestID) {
		a.pendingSTTRequestIDs = append(a.pendingSTTRequestIDs, requestID)
	}
}

func (a *AgentActivity) pendingFinalTranscriptPresent() bool {
	if a == nil {
		return false
	}
	a.userTurnMu.Lock()
	defer a.userTurnMu.Unlock()
	return a.pendingUserTranscriptPresent
}

func (a *AgentActivity) vadBasedTurnDetection() bool {
	if a == nil {
		return false
	}
	mode := a.turnDetectionMode()
	return mode == TurnDetectionModeVAD || (mode == "" && a.hasVADModel())
}

func (a *AgentActivity) turnDetectionMode() TurnDetectionMode {
	if a == nil {
		return ""
	}
	mode := ""
	if a.Agent.TurnDetection != "" {
		mode = string(a.Agent.TurnDetection)
	} else if a.Session != nil {
		mode = string(a.Session.Options.TurnDetection)
	}
	if realtime, turnDetection := a.realtimeTurnDetectionCapabilities(); realtime && TurnDetectionMode(mode) != TurnDetectionModeRealtimeLLM {
		if turnDetection && mode != "" {
			a.Session.Logger().Warnw("turn_detection is set to a local mode, but realtime server turn detection is enabled", nil)
			return ""
		}
		if !turnDetection && (mode == "" || TurnDetectionMode(mode) == TurnDetectionModeSTT) {
			if a.hasVADModel() {
				return TurnDetectionModeVAD
			}
			if TurnDetectionMode(mode) == TurnDetectionModeSTT {
				a.Session.Logger().Warnw("turn_detection is set to stt, but realtime model local STT turn detection is ignored", nil)
				return ""
			}
		}
	}
	switch TurnDetectionMode(mode) {
	case TurnDetectionModeSTT:
		if !a.hasSTTModel() {
			a.Session.Logger().Warnw("turn_detection is set to stt, but no STT model is provided", nil)
			return ""
		}
	case TurnDetectionModeVAD:
		if !a.hasVADModel() {
			a.Session.Logger().Warnw("turn_detection is set to vad, but no VAD model is provided", nil)
			return ""
		}
	case TurnDetectionModeRealtimeLLM:
		if realtime, turnDetection := a.realtimeTurnDetectionCapabilities(); !realtime || !turnDetection {
			a.Session.Logger().Warnw("turn_detection is set to realtime_llm, but no realtime model with turn detection is provided", nil)
			if realtime && a.hasVADModel() {
				return TurnDetectionModeVAD
			}
			return ""
		}
	}
	return TurnDetectionMode(mode)
}

func (a *AgentActivity) hasVADModel() bool {
	if a == nil {
		return false
	}
	if (a.Agent != nil && a.Agent.VAD != nil) || (a.Session != nil && a.Session.VAD != nil) {
		return true
	}
	if a.Session == nil {
		return false
	}
	assistant := a.Session.Assistant
	if pipeline, ok := assistant.(*PipelineAgent); ok {
		return pipeline.vad != nil
	}
	return false
}

func (a *AgentActivity) hasSTTModel() bool {
	if a == nil {
		return false
	}
	if (a.Agent != nil && a.Agent.STT != nil) || (a.Session != nil && a.Session.STT != nil) {
		return true
	}
	if a.Session == nil {
		return false
	}
	assistant := a.Session.Assistant
	if pipeline, ok := assistant.(*PipelineAgent); ok {
		return pipeline.stt != nil
	}
	return false
}

func (a *AgentActivity) hasLLMModel() bool {
	if a == nil {
		return false
	}
	if (a.Agent != nil && a.Agent.LLM != nil) || (a.Session != nil && a.Session.LLM != nil) {
		return true
	}
	if a.Session == nil {
		return false
	}
	assistant := a.Session.Assistant
	if pipeline, ok := assistant.(*PipelineAgent); ok {
		return pipeline.LLM != nil
	}
	return false
}

func (a *AgentActivity) realtimeTurnDetectionCapabilities() (bool, bool) {
	if a == nil {
		return false, false
	}
	if a.Agent != nil && a.Agent.RealtimeModel != nil {
		return true, a.Agent.RealtimeModel.Capabilities().TurnDetection
	}
	if a.Session != nil {
		assistant := a.Session.Assistant
		if capabilities, ok := assistant.(realtimeCapabilitiesAssistant); ok {
			return true, capabilities.RealtimeCapabilities().TurnDetection
		}
	}
	return false, false
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func referenceTranscriptLanguage(current, language, transcript string) string {
	if current == "" || (language != "" && len(transcript) > 5) {
		return language
	}
	return current
}

func (a *AgentActivity) sttPipeline() *PipelineAgent {
	if a.Session == nil {
		return nil
	}
	a.Session.mu.Lock()
	defer a.Session.mu.Unlock()
	pipeline, _ := a.Session.Assistant.(*PipelineAgent)
	return pipeline
}

func (a *AgentActivity) runEOUDetection(info EndOfTurnInfo, sources ...string) {
	var pipeline *PipelineAgent
	var flushStream stt.RecognizeStream
	vadTurn := a.vadBasedTurnDetection()
	if vadTurn {
		pipeline = a.sttPipeline()
		flushStream = pipeline.manualFlushStream()
	}
	var finalizer *PipelineAgent
	if a.hasSTTModel() && strings.TrimSpace(info.NewTranscript) == "" && a.turnDetectionMode() != TurnDetectionModeManual && (flushStream == nil || a.sttFlushRequested.Load()) {
		if flushStream != nil || len(sources) == 0 || sources[0] != "vad" || pipeline == nil || !pipeline.supportsSTTTurnFinalization() {
			return
		}
		finalizer = pipeline
	}

	a.falseInterruptionMu.Lock()
	turnSeq := a.userTurnSeq
	a.falseInterruptionMu.Unlock()

	a.eouMu.Lock()
	if a.eouCancel != nil {
		a.eouCancel()
	}
	ctx, cancel := context.WithCancel(a.ctx)
	done := make(chan struct{})
	a.eouCancel = cancel
	a.eouDone = done
	if len(sources) > 0 {
		info.eouSource = sources[0]
	}
	if info.eouSource == "" {
		info.eouSource = "vad"
		if a.turnDetectionMode() == TurnDetectionModeSTT {
			info.eouSource = "stt"
		}
		if a.turnDetectionMode() == TurnDetectionModeManual {
			info.eouSource = "manual"
		}
	}
	if finalizer == nil {
		info.eouTrace = a.beginEOUTrace(ctx, info, info.eouSource)
	}
	a.eouMu.Unlock()
	a.notifyUserTurnUpdated()

	generation, _, stream := a.Session.turnStream.snapshot(a)
	go func() {
		defer func() {
			if ctx.Err() != nil {
				a.turnTelemetry.finish(info.eouTrace, "dropped", time.Time{})
			}
			cancel()
			a.eouMu.Lock()
			current := a.eouDone == done
			if current {
				a.eouCancel = nil
				a.eouDone = nil
			}
			a.eouMu.Unlock()

			close(done)
			a.notifyUserTurnUpdated()
		}()

		if finalizer != nil {
			prediction, ok := a.streamingTurnPrediction(ctx)
			if !ok {
				return
			}
			delay := a.minEndpointingDelay()
			if !prediction.IsComplete {
				delay = sttIncompleteTurnFinalizationDelay.Seconds()
			}
			a.userTurnMu.Lock()
			stopped := a.userSpeechStoppedAt
			a.userTurnMu.Unlock()
			if stopped.IsZero() || !waitEndpointing(ctx, delay-time.Since(stopped).Seconds()) {
				return
			}
			finalizer.finalizeSTTTurn(ctx, a, turnSeq)
			return
		}

		minDelay := a.minEndpointingDelay()
		maxDelay := a.maxEndpointingDelay()
		endpointingDelay := minDelay
		negative := false

		if _, ok := a.Agent.TurnDetector.(TextTurnDetector); ok && a.Agent.TurnDetector.Capabilities().Input == TurnDetectorInputText && info.NewTranscript != "" && !(flushStream != nil && info.FromInterimFallback) && a.turnDetectionMode() != TurnDetectionModeManual && detectorSupportsLanguage(a.Agent.TurnDetector, info.Language) {
			// Predict end of turn
			chatCtx := a.RetrieveChatCtx().Copy()
			chatCtx.Append(&llm.ChatMessage{
				Role:    llm.ChatRoleUser,
				Content: []llm.ChatContent{{Text: info.NewTranscript}},
			})

			threshold := a.turnDetectorThreshold(info.Language)
			eouCtx, eouSpan := a.turnTelemetry.startDetection(ctx, info.eouTrace)
			prob, err := a.Agent.TurnDetector.(TextTurnDetector).PredictEndOfTurn(eouCtx, chatCtx)
			attrs := []attribute.KeyValue{
				attribute.String(telemetry.AttrEOUSource, info.eouSource),
				attribute.Bool(telemetry.AttrEOUFromCache, false),
				attribute.Float64(telemetry.AttrEOUUnlikelyThreshold, threshold),
				attribute.String(telemetry.AttrEOULanguage, info.Language),
				attribute.String(telemetry.AttrChatCtx, marshalTraceJSON(chatCtx.Copy(llm.ChatContextCopyOptions{ExcludeFunctionCall: true, ExcludeInstructions: true, ExcludeEmptyMessage: true, ExcludeHandoff: true, ExcludeConfigUpdate: true}).ToDict(llm.ChatContextDictOptions{ExcludeMetrics: true}))),
			}
			if err == nil {
				a.Session.Logger().Infow("EOU prediction", "probability", prob)
				attrs = append(attrs, attribute.Float64(telemetry.AttrEOUProbability, prob))
				if prob < threshold {
					negative = true
					endpointingDelay = maxDelay
				}
			} else {
				attrs = append(attrs, attribute.Bool(telemetry.AttrEOUFallback, true))
				a.Session.Logger().Errorw("EOU prediction failed", err)
			}
			attrs = append(attrs, attribute.Float64(telemetry.AttrEOUDelay, endpointingDelay))
			eouSpan.SetAttributes(attrs...)
			recordInferenceSpanError(eouCtx, eouSpan, err)
			a.turnTelemetry.detectionDone(info.eouTrace, endpointingDelay)
		}

		if stream != nil && a.turnDetectionMode() != TurnDetectionModeManual && a.turnDetectionMode() != TurnDetectionModeRealtimeLLM && stream.SupportsLanguage(info.Language) {
			eouCtx, eouSpan := a.turnTelemetry.startDetection(ctx, info.eouTrace)
			eouSpan.SetAttributes(attribute.String(telemetry.AttrEOUSource, info.eouSource))
			endpointingDelay, negative = a.streamingEndpointingDelay(eouCtx, info.Language, minDelay, maxDelay)
			a.turnTelemetry.detectionDone(info.eouTrace, endpointingDelay)
		}

		// Both deadlines use the same speech-end anchor, including time spent flushing.
		anchor := time.Now()
		if info.StoppedSpeakingAt != nil {
			anchor = unixSecondsToTime(*info.StoppedSpeakingAt)
		}
		if flushStream != nil && !a.sttFlushRequested.Load() {
			if negative && !waitEndpointing(ctx, maxDelay/2-time.Since(anchor).Seconds()) {
				return
			}
			segment := &flushedSpeechSegment{stream: flushStream, belowThreshold: negative}
			segment.info.endpointingNotBefore = anchor.Add(time.Duration(endpointingDelay * float64(time.Second)))
			if info.endpointingNotBefore.After(segment.info.endpointingNotBefore) {
				segment.info.endpointingNotBefore = info.endpointingNotBefore
			}
			pipeline.flushSTT(ctx, flushStream, func() bool {
				a.falseInterruptionMu.Lock()
				defer a.falseInterruptionMu.Unlock()
				if a.userTurnSeq != turnSeq || ctx.Err() != nil || !a.sttFlushRequested.CompareAndSwap(false, true) {
					return false
				}
				if info.eouSource == "vad" && !info.FromInterimFallback && info.NewTranscript == "" && validSpeechTiming(info.StartedSpeakingAt, info.StoppedSpeakingAt) {
					segment.info.StartedSpeakingAt, segment.info.StoppedSpeakingAt = info.StartedSpeakingAt, info.StoppedSpeakingAt
					a.userTurnMu.Lock()
					if !a.pendingUserTranscriptPresent && !a.sttTraceClosed {
						a.flushedSegment = segment
					}
					a.userTurnMu.Unlock()
				}
				return true
			}, func() { a.discardFlushedSegment(segment) })
		}
		endpointingDelay -= time.Since(anchor).Seconds()
		if !info.endpointingNotBefore.IsZero() {
			endpointingDelay = max(endpointingDelay, time.Until(info.endpointingNotBefore).Seconds())
		}
		if !waitEndpointing(ctx, endpointingDelay) {
			return
		}

		// A segment final can precede an interim for the rest of the same
		// utterance. Give that continuation until the speech-end deadline.
		checkPrefix := info.finalPrefixSeq != 0 && a.vadBasedTurnDetection()
		transcript := info.NewTranscript
		if checkPrefix {
			a.userTurnMu.Lock()
			hasSuffix := strings.TrimSpace(a.pendingInterimTranscript) != ""
			a.userTurnMu.Unlock()
			if hasSuffix {
				if !waitEndpointing(ctx, maxDelay-time.Since(anchor).Seconds()) {
					return
				}
				a.userTurnMu.Lock()
				transcript = strings.TrimSpace(transcript + " " + a.pendingInterimTranscript)
				a.userTurnMu.Unlock()
			}
		}

		if ctx.Err() != nil || (stream != nil && !a.Session.turnStream.current(a, generation)) {
			return
		}
		if strings.TrimSpace(info.NewTranscript) == "" {
			a.turnTelemetry.finish(info.eouTrace, "dropped", time.Time{})
			if flushStream != nil {
				return
			}
			a.finishIncompleteSTTTurn(a.clearPendingUserTurn())
			return
		}
		a.queueMu.Lock()
		currentSpeech := a.currentSpeech
		a.queueMu.Unlock()
		if a.shouldSkipShortInterruption(currentSpeech, transcript) {
			a.turnTelemetry.notCommitted(info.eouTrace)
			a.cancelPreemptiveGeneration()
			return
		}
		info.EndOfTurnDelay = computeEndOfTurnDelay(
			info.StartedSpeakingAt,
			info.StoppedSpeakingAt,
			timeToUnixSeconds(time.Now()),
		)
		info.EndOfTurnDelaySet = validSpeechTiming(info.StartedSpeakingAt, info.StoppedSpeakingAt)
		a.eouMu.Lock()
		current := a.eouDone == done && ctx.Err() == nil
		if !current {
			a.eouMu.Unlock()
			return
		}
		claimTurn := func() bool {
			a.userTurnMu.Lock()
			defer a.userTurnMu.Unlock()
			if checkPrefix {
				if !a.pendingUserTranscriptPresent || a.finalTranscriptSeq != info.finalPrefixSeq {
					return false
				}
				if suffix := strings.TrimSpace(a.pendingInterimTranscript); suffix != "" {
					info.NewTranscript += " " + suffix
					info.FromInterimFallback = true
				}
			}
			if info.FromInterimFallback {
				a.interimCommittedTurn = true
			}
			if vadTurn && !a.syntheticEOU {
				a.committedSpeechSeq = turnSeq
				a.lateFinalPendingSeq = turnSeq
				info.lateFinals = &lateFinalTurn{speechSeq: turnSeq}
			}
			if len(a.pendingSTTRequestIDs) > 0 {
				info.sttRequestIDs = append([]string(nil), a.pendingSTTRequestIDs...)
			}
			a.sttFlushRequested.Store(false)
			info.sttEvents = a.clearPendingUserTurnLocked()
			return true
		}
		if stream != nil {
			if !a.Session.turnStream.claim(a, generation, ctx, claimTurn) {
				a.eouMu.Unlock()
				return
			}
			info.detectorCommitted = true
		} else if !claimTurn() {
			a.eouMu.Unlock()
			return
		}
		a.eouMu.Unlock()
		_, err := a.completeUserTurn(a.ctx, info)
		if info.lateFinals != nil {
			for _, ev := range info.lateFinals.replay {
				a.processFinalTranscript(ev, true)
			}
		}
		if err != nil {
			a.Session.Logger().Errorw("user turn completion failed", err)
			return
		}
		a.clearCommittedSpeechTiming(turnSeq)
	}()
}

func waitEndpointing(ctx context.Context, seconds float64) bool {
	timer := time.NewTimer(time.Duration(seconds * float64(time.Second)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (a *AgentActivity) turnDetectorThreshold(language string) float64 {
	if a == nil || a.Agent == nil || a.Agent.TurnDetector == nil || language == "" {
		return 0.5
	}
	detector, ok := a.Agent.TurnDetector.(turnDetectorThreshold)
	if !ok {
		return 0.5
	}
	threshold, ok := detector.UnlikelyThreshold(language)
	if !ok {
		return 0.5
	}
	return threshold
}

func (a *AgentActivity) minEndpointingDelay() float64 {
	return a.EndpointingOpts().MinDelay
}

func (a *AgentActivity) maxEndpointingDelay() float64 {
	return a.EndpointingOpts().MaxDelay
}

func (a *AgentActivity) minInterruptionDuration() float64 {
	if a != nil && a.Session != nil {
		if a.Session.Options.MinInterruptionDurationSet || a.Session.Options.MinInterruptionDuration > 0 {
			return a.Session.Options.MinInterruptionDuration
		}
	}
	return 0.5
}

func (a *AgentActivity) endpointing() Endpointing {
	if a.Session == nil {
		return nil
	}
	return a.Session.Options.Endpointing
}

func vadSpeechStartTimestamp(ev *vad.VADEvent) float64 {
	if ev == nil {
		return float64(time.Now().UnixNano()) / float64(time.Second)
	}
	return max(ev.Timestamp-ev.SpeechDuration-ev.InferenceDuration, 0)
}

func vadSpeechEndTimestamp(ev *vad.VADEvent) float64 {
	if ev == nil {
		return float64(time.Now().UnixNano()) / float64(time.Second)
	}
	return max(ev.Timestamp-ev.SilenceDuration-ev.InferenceDuration, 0)
}

func vadSpeechStoppedAt(ev *vad.VADEvent) time.Time {
	stoppedAt := time.Now()
	if ev == nil {
		return stoppedAt
	}
	delay := time.Duration((ev.SilenceDuration + ev.InferenceDuration) * float64(time.Second))
	return stoppedAt.Add(-delay)
}

func vadSpeechStartedAt(ev *vad.VADEvent) time.Time {
	startedAt := time.Now()
	if ev == nil {
		return startedAt
	}
	delay := time.Duration((ev.SpeechDuration + ev.InferenceDuration) * float64(time.Second))
	return startedAt.Add(-delay)
}
