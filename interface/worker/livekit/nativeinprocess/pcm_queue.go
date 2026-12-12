package nativeinprocess

import (
	"context"
	"sync"
)

// pcmQueue decouples the runtime owner from a zero-capacity session's reader.
type pcmQueue struct {
	mu      sync.Mutex
	pending []Frame
	wake    chan struct{}
	done    chan struct{}
}

func (q *pcmQueue) enqueue(ctx context.Context, frame Frame) error {
	q.mu.Lock()
	// Check under the lock so cancellation cannot leave frames behind after cleanup.
	if err := ctx.Err(); err != nil {
		q.mu.Unlock()
		return err
	}
	q.pending = append(q.pending, frame)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return nil
}

func (q *pcmQueue) drain(ctx context.Context, out chan<- Frame) {
	defer close(q.done)
	defer func() {
		q.mu.Lock()
		q.pending = nil
		q.mu.Unlock()
	}()

	var batch []Frame
	for ctx.Err() == nil {
		q.mu.Lock()
		// Keep the pending batch in order and reuse the emptied slice for new arrivals.
		batch, q.pending = q.pending, batch[:0]
		q.mu.Unlock()
		if len(batch) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-q.wake:
				continue
			}
		}
		for i := range batch {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case out <- batch[i]:
				batch[i] = Frame{}
			}
		}
	}
}
