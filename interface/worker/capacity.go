package worker

import (
	"context"
	"errors"
)

// Identity prevents a delayed callback from consuming a newer offer's slot.
type availabilityReservation struct{ args JobAcceptArguments }

func (s *AgentServer) answerWithCapacity(ctx context.Context, jobID string, opts AvailabilityAnswerOptions) {
	reservation := &availabilityReservation{}
	s.mu.Lock()
	generation := s.availabilityGeneration
	s.mu.Unlock()
	opts.ReserveSlot = nil
	opts.AvailableForJob = func() bool {
		decision := s.admissionDecision()
		s.mu.Lock()
		decision.counts = s.admissionOccupancyLocked()
		decision = s.evaluateAdmission(decision)
		_, active := s.activeJobs[jobID]
		_, finishing := s.finishingJobs[jobID]
		_, pending := s.pendingAccepts[jobID]
		if active || finishing || pending || s.availabilityReservations[jobID] != nil {
			decision.eligible, decision.reason = false, "duplicate"
		} else if generation != s.availabilityGeneration {
			decision.eligible, decision.reason = false, "disconnected"
		} else if ctx.Err() != nil {
			decision.eligible, decision.reason = false, "canceled"
		}
		if decision.eligible {
			if s.availabilityReservations == nil {
				s.availabilityReservations = make(map[string]*availabilityReservation)
			}
			s.availabilityReservations[jobID] = reservation
		}
		s.mu.Unlock()
		s.logAdmissionDecision(jobID, decision)
		return decision.eligible
	}
	opts.ReleaseSlot = func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.availabilityReservations[jobID] == reservation {
			delete(s.availabilityReservations, jobID)
		}
	}
	opts.StoreAccept = func(_ string, args JobAcceptArguments) { reservation.args = args }
	answered := false
	opts.Send = func(msg *WorkerMessage) error {
		if answered {
			return errors.New("availability request already answered")
		}
		answered = true
		if !msg.GetAvailability().GetAvailable() {
			opts.ReleaseSlot()
			return s.sendWorkerMessage(msg)
		}
		s.mu.Lock()
		if s.availabilityReservations[jobID] != reservation || s.closed || s.draining || ctx.Err() != nil {
			canReject := generation == s.availabilityGeneration && !s.closed
			s.mu.Unlock()
			err := errors.New("availability reservation is no longer valid")
			if canReject {
				err = errors.Join(err, s.sendWorkerMessage(livekitAvailabilityResponseForReject(opts.Request, JobRejectArguments{})))
			}
			return err
		}
		delete(s.availabilityReservations, jobID)
		s.storePendingAcceptLocked(jobID, reservation.args)
		timer := s.pendingTimers[jobID]
		var err error
		if s.workerMessageSink != nil {
			s.mu.Unlock()
			err = s.workerMessageSink(msg)
		} else {
			// Publish on the same connection that owns this pending acceptance.
			if s.conn == nil {
				err = errWorkerWebSocketNotConnected
			} else {
				err = livekitWriteServerWorkerMessageWebSocket(s.conn, msg)
			}
			s.mu.Unlock()
		}
		if err != nil {
			s.mu.Lock()
			if livekitExpireServerPendingAccept(s.pendingAccepts, s.pendingTimers, jobID, timer) {
				timer.Stop()
				delete(s.dispatchTimelines, jobID)
			}
			s.mu.Unlock()
			return err
		}
		return nil
	}
	livekitAnswerServerAvailabilityRequest(opts)
}

// Caller holds mu. Running and finishing jobs survive a transport reconnect.
func (s *AgentServer) clearPendingCapacityLocked() {
	s.availabilityGeneration++
	clear(s.availabilityReservations)
	for id, timer := range s.pendingTimers {
		timer.Stop()
		delete(s.dispatchTimelines, id)
	}
	clear(s.pendingTimers)
	clear(s.pendingAccepts)
}
