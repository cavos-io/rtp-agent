package worker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
)

func TestExplicitCapacityDoesNotProjectResourceBaseline(t *testing.T) {
	for _, tc := range []struct {
		occupied int
		load     float64
		want     bool
	}{{0, .24, true}, {4, .24, true}, {299, .24, true}, {300, .24, false}, {1, 1, false}, {1, .99, true}} {
		t.Run(fmt.Sprintf("%d-%g", tc.occupied, tc.load), func(t *testing.T) {
			s := NewAgentServer(WorkerOptions{MaxConcurrentJobs: 300, LoadThreshold: 1, LoadThresholdSet: true,
				LoadFunc: func(*AgentServer) float64 { return tc.load }})
			if tc.occupied > 0 {
				s.activeJobs["active"] = &JobContext{}
				s.reservedSlots = tc.occupied - 1
			}
			if got := s.availableForJob(); got != tc.want {
				t.Fatalf("eligible=%v want %v", got, tc.want)
			}
			status := s.availableWorkerStatusMessage().GetUpdateWorker()
			if got := status.GetStatus() == livekit.WorkerStatus_WS_AVAILABLE; got != tc.want {
				t.Fatalf("status=%v", status)
			}
			if tc.occupied == 300 && status.Load < 1 {
				t.Fatalf("full worker reports load %g", status.Load)
			}
		})
	}
}

func TestExplicitCapacityCloseClearsUnassignedSlots(t *testing.T) {
	s := NewAgentServer(WorkerOptions{MaxConcurrentJobs: 2, LoadThreshold: 1, LoadThresholdSet: true, LoadFunc: func(*AgentServer) float64 { return 0 }})
	s.workerMessageSink = func(*WorkerMessage) error { return nil }
	s.answerAvailability(context.Background(), &AvailabilityRequest{Job: &livekit.Job{Id: "pending"}})
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.inflightJobCount() != 0 || s.availableForJob() {
		t.Fatal("closed server retained capacity or accepts work")
	}
}

func TestExplicitCapacityRespondsOnceAndRejectsDrain(t *testing.T) {
	for _, mode := range []string{"reject then accept", "accept then reject", "drain before accept"} {
		t.Run(mode, func(t *testing.T) {
			s := NewAgentServer(WorkerOptions{MaxConcurrentJobs: 1, LoadThreshold: 1, LoadThresholdSet: true, LoadFunc: func(*AgentServer) float64 { return 0 }})
			var replies []bool
			s.workerMessageSink = func(m *WorkerMessage) error {
				replies = append(replies, m.GetAvailability().GetAvailable())
				return nil
			}
			s.requestFnc = func(req *JobRequest) error {
				switch mode {
				case "reject then accept":
					_ = req.Reject()
					return req.Accept()
				case "accept then reject":
					_ = req.Accept()
					return req.Reject()
				default:
					s.mu.Lock()
					s.draining = true
					s.mu.Unlock()
					return req.Accept()
				}
			}
			s.answerAvailability(context.Background(), &AvailabilityRequest{Job: &livekit.Job{Id: "once"}})
			wantAccepted := mode == "accept then reject"
			if len(replies) != 1 || replies[0] != wantAccepted {
				t.Fatalf("replies=%v want one reply with available=%v", replies, wantAccepted)
			}
			wantOccupied := 0
			if wantAccepted {
				wantOccupied = 1
			}
			if s.inflightJobCount() != wantOccupied {
				t.Fatalf("occupied=%d want=%d", s.inflightJobCount(), wantOccupied)
			}
			s.clearWorkerConnection(nil)
		})
	}
}

func TestExplicitCapacityDisconnectDuringSampleRejectsStaleOffer(t *testing.T) {
	s := NewAgentServer(WorkerOptions{MaxConcurrentJobs: 1, LoadThreshold: 1, LoadThresholdSet: true})
	s.Options.LoadFunc = func(server *AgentServer) float64 {
		server.clearWorkerConnection(nil)
		return 0
	}
	accepted := false
	s.workerMessageSink = func(m *WorkerMessage) error { accepted = m.GetAvailability().GetAvailable(); return nil }
	s.answerAvailability(context.Background(), &AvailabilityRequest{Job: &livekit.Job{Id: "stale"}})
	if accepted || s.inflightJobCount() != 0 {
		t.Fatal("offer sampled across disconnect was accepted")
	}
}

func TestExplicitCapacityLifecycle(t *testing.T) {
	s := NewAgentServer(WorkerOptions{MaxConcurrentJobs: 1, LoadThreshold: 1, LoadThresholdSet: true, LoadFunc: func(*AgentServer) float64 { return 0 }})
	s.workerMessageSink = func(*WorkerMessage) error { return nil }
	job := &livekit.Job{Id: "lifecycle"}
	s.answerAvailability(context.Background(), &AvailabilityRequest{Job: job})
	s.handleAssignment(context.Background(), &JobAssignment{Job: job})
	if s.inflightJobCount() != 1 || len(s.pendingAccepts) != 0 || len(s.activeJobs) != 1 {
		t.Fatal("pending -> active did not preserve slot")
	}
	ctx := s.activeJobs[job.Id]
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	s.sessionEndFnc = func(*JobContext) error { close(entered); <-release; return nil }
	go func() { s.finishJob(ctx); close(done) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("finalization did not start")
	}
	if s.inflightJobCount() != 1 || s.availableForJob() {
		t.Error("finishing job released slot early")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("finalization did not finish")
	}
	if s.inflightJobCount() != 0 || !s.availableForJob() {
		t.Fatal("finalized job still occupies capacity")
	}
}

func TestExplicitCapacityTimeoutDisconnectAndDrain(t *testing.T) {
	for _, mode := range []string{"timeout", "disconnect", "drain", "close"} {
		t.Run(mode, func(t *testing.T) {
			s := NewAgentServer(WorkerOptions{MaxConcurrentJobs: 1, LoadThreshold: 1, LoadThresholdSet: true, LoadFunc: func(*AgentServer) float64 { return 0 }})
			s.workerMessageSink = func(*WorkerMessage) error { return nil }
			s.requestFnc = func(req *JobRequest) error {
				switch mode {
				case "disconnect":
					s.clearWorkerConnection(nil)
				case "drain":
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					_ = s.Drain(ctx)
				case "close":
					_ = s.Close(context.Background())
				}
				return req.Accept()
			}
			s.answerAvailability(context.Background(), &AvailabilityRequest{Job: &livekit.Job{Id: mode}})
			if mode == "timeout" {
				s.mu.Lock()
				timer := s.pendingTimers[mode]
				timer.Reset(time.Millisecond)
				s.mu.Unlock()
				deadline := time.Now().Add(time.Second)
				for s.inflightJobCount() != 0 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
			}
			if s.inflightJobCount() != 0 {
				t.Fatalf("%s leaked occupied slot", mode)
			}
		})
	}
}

func TestExplicitCapacityDisconnectReleasesPendingButKeepsRunning(t *testing.T) {
	s := NewAgentServer(WorkerOptions{MaxConcurrentJobs: 3, LoadThreshold: 1, LoadThresholdSet: true, LoadFunc: func(*AgentServer) float64 { return 0 }})
	s.workerMessageSink = func(*WorkerMessage) error { return nil }
	s.answerAvailability(context.Background(), &AvailabilityRequest{Job: &livekit.Job{Id: "pending"}})
	s.activeJobs["running"] = &JobContext{}
	s.finishingJobs["finishing"] = &JobContext{}
	s.clearWorkerConnection(nil)
	if s.inflightJobCount() != 2 || len(s.pendingTimers) != 0 {
		t.Fatal("disconnect must release only unassigned slots")
	}
}

func TestExplicitCapacityCallbackErrorAfterAcceptKeepsPending(t *testing.T) {
	s := NewAgentServer(WorkerOptions{MaxConcurrentJobs: 1, LoadThreshold: 1, LoadThresholdSet: true, LoadFunc: func(*AgentServer) float64 { return 0 }})
	s.workerMessageSink = func(*WorkerMessage) error { return nil }
	s.requestFnc = func(req *JobRequest) error {
		if err := req.Accept(); err != nil {
			return err
		}
		return errors.New("after acceptance")
	}
	s.answerAvailability(context.Background(), &AvailabilityRequest{Job: &livekit.Job{Id: "accepted"}})
	if s.inflightJobCount() != 1 {
		t.Fatal("sent acceptance must retain its slot for assignment")
	}
	s.pendingTimers["accepted"].Stop()
}

func TestExplicitCapacityThresholdBypasses(t *testing.T) {
	for _, tc := range []struct {
		threshold  float64
		simulation bool
		want       bool
	}{
		{0, false, false}, {math.Inf(1), false, false}, {1, true, true},
	} {
		s := NewAgentServer(WorkerOptions{MaxConcurrentJobs: 1, LoadThreshold: tc.threshold, LoadThresholdSet: true, Simulation: tc.simulation,
			LoadFunc: func(*AgentServer) float64 { return 2 }})
		s.pendingAccepts["pending"] = JobAcceptArguments{}
		if s.availableForJob() != tc.want {
			t.Fatalf("threshold=%g simulation=%v", tc.threshold, tc.simulation)
		}
		s.draining = true
		if s.availableForJob() {
			t.Fatal("bypass accepted while draining")
		}
	}
}

func TestExplicitCapacityConcurrentOffers(t *testing.T) {
	s := NewAgentServer(WorkerOptions{MaxConcurrentJobs: 300, LoadThreshold: 1, LoadThresholdSet: true,
		LoadFunc: func(*AgentServer) float64 { return .24 }})
	var accepted atomic.Int32
	s.workerMessageSink = func(m *WorkerMessage) error {
		if m.GetAvailability().GetAvailable() {
			accepted.Add(1)
		}
		if n := s.inflightJobCount(); n > 300 {
			t.Errorf("occupied=%d exceeds 300", n)
		}
		return nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 1000; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s.answerAvailability(context.Background(), &AvailabilityRequest{Job: &livekit.Job{Id: fmt.Sprint(i)}})
		}(i)
	}
	wg.Wait()
	if accepted.Load() != 300 || s.inflightJobCount() != 300 {
		t.Fatalf("accepted=%d occupied=%d", accepted.Load(), s.inflightJobCount())
	}
	s.mu.Lock()
	for _, timer := range s.pendingTimers {
		timer.Stop()
	}
	s.mu.Unlock()
}

func TestExplicitCapacityDuplicateAndFailureRelease(t *testing.T) {
	for _, mode := range []string{"reject", "callback error", "send error", "accept"} {
		t.Run(mode, func(t *testing.T) {
			s := NewAgentServer(WorkerOptions{MaxConcurrentJobs: 1, LoadThreshold: 1, LoadThresholdSet: true,
				LoadFunc: func(*AgentServer) float64 { return 0 }})
			s.workerMessageSink = func(m *WorkerMessage) error {
				if mode == "send error" {
					return errors.New("disconnected")
				}
				return nil
			}
			s.requestFnc = func(req *JobRequest) error {
				if s.inflightJobCount() != 1 {
					t.Error("callback must own exactly one slot")
				}
				switch mode {
				case "reject":
					return req.Reject()
				case "callback error":
					return errors.New("callback failed")
				default:
					return req.Accept()
				}
			}
			req := &AvailabilityRequest{Job: &livekit.Job{Id: "same"}}
			s.answerAvailability(context.Background(), req)
			want := 0
			if mode == "accept" {
				want = 1
			}
			if s.inflightJobCount() != want {
				t.Fatalf("occupied=%d want %d", s.inflightJobCount(), want)
			}
			if mode == "accept" {
				s.answerAvailability(context.Background(), req)
				if s.inflightJobCount() != 1 {
					t.Fatal("duplicate changed occupancy")
				}
				s.pendingTimers["same"].Stop()
			}
		})
	}
}
