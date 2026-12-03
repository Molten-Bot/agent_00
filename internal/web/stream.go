package web

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

// One frame per coalescing interval, regardless of how many writers wake up.
// Each wire representation is encoded only when a client needs it.
type streamFrames struct {
	mu       sync.Mutex
	latest   *streamFrame
	at       time.Time
	revision uint64
}

type streamFrame struct {
	full, withoutCatalog func() ([]byte, error)
}

func encodeStreamFrame(snapshot Snapshot) func() ([]byte, error) {
	return sync.OnceValues(func() ([]byte, error) {
		data, err := json.Marshal(snapshot)
		if err != nil {
			return nil, err
		}
		payload := make([]byte, 0, len(data)+8)
		payload = append(payload, "data: "...)
		payload = append(payload, data...)
		return append(payload, '\n', '\n'), nil
	})
}

func (frames *streamFrames) next(ctx context.Context, s Server, initial bool) *streamFrame {
	// Wait for the notification this reader observed. A later log arriving
	// during projection must not make this reader skip the shared frame.
	required := s.Broker.streamVersion()
	for ctx.Err() == nil {
		frames.mu.Lock()
		wait := streamSnapshotInterval - time.Since(frames.at)
		if frames.latest != nil && frames.revision >= required && (!initial || wait > 0) {
			frame := frames.latest
			frames.mu.Unlock()
			return frame
		}
		if wait <= 0 {
			// Sample before projection so a concurrent mutation can wake the next frame.
			revision := s.Broker.streamVersion()
			snapshot := s.streamSnapshot()
			frame := &streamFrame{full: encodeStreamFrame(snapshot)}
			snapshot.Repositories = nil
			frame.withoutCatalog = encodeStreamFrame(snapshot)
			frames.latest, frames.at, frames.revision = frame, time.Now(), revision
			frames.mu.Unlock()
			return frame
		}
		frames.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return nil
}
