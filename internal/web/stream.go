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
	mu                 sync.Mutex
	latest             *streamFrame
	at                 time.Time
	revision           uint64
	journals           streamJournals
	projectionRevision uint64
	projector          issueTaskProjector
	projectedAt        time.Time
	marshal            func(any) ([]byte, error)
}

type streamFrame struct {
	full, withoutCatalog func() ([]byte, error)
}

func encodeStreamFrame(snapshot Snapshot, marshal func(any) ([]byte, error)) func() ([]byte, error) {
	return sync.OnceValues(func() ([]byte, error) {
		data, err := marshal(snapshot)
		if err != nil {
			return nil, err
		}
		payload := make([]byte, 0, len(data)+8)
		payload = append(payload, "data: "...)
		payload = append(payload, data...)
		return append(payload, '\n', '\n'), nil
	})
}

func (frames *streamFrames) next(ctx context.Context, s Server, initial bool, load func() issueTaskProjector) *streamFrame {
	// Wait for the notification this reader observed. A later log arriving
	// during projection must not make this reader skip the shared frame.
	required, _ := s.Broker.streamVersions()
	for ctx.Err() == nil {
		frames.mu.Lock()
		wait := streamSnapshotInterval - time.Since(frames.at)
		if frames.latest != nil && frames.revision >= required && (!initial || wait > 0 && frames.journals.matches(s.streamJournals())) {
			frame := frames.latest
			frames.mu.Unlock()
			return frame
		}
		if wait <= 0 {
			frame := frames.refresh(s, initial, load)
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

// refresh runs under frames.mu so readers share the projection and encoded bytes.
func (frames *streamFrames) refresh(s Server, initial bool, load func() issueTaskProjector) *streamFrame {
	// Sample before projection so a concurrent mutation can wake the next frame.
	journals := s.streamJournals()
	journalsChanged := !frames.journals.matches(journals)
	if initial && frames.latest != nil && journalsChanged {
		// A joining client can discover a journal-only terminal transition.
		// Wake connected clients that are still waiting for a broker event.
		s.Broker.notifyIssueTaskUpdate()
	}
	revision, projectionRevision := s.Broker.streamVersions()
	if frames.latest == nil || journalsChanged || projectionRevision != frames.projectionRevision || time.Since(frames.projectedAt) >= time.Second {
		frames.projector = load()
		frames.journals, frames.projectionRevision, frames.projectedAt = journals, projectionRevision, time.Now()
	}
	snapshot := s.withTaskControls(s.Broker.snapshot(snapshotOptions{logs: snapshotLogsStream, aggregates: true, issueTasks: frames.projector}))
	marshal := frames.marshal
	if marshal == nil {
		marshal = json.Marshal
	}
	frame := &streamFrame{full: encodeStreamFrame(snapshot, marshal)}
	snapshot.Repositories = nil
	frame.withoutCatalog = encodeStreamFrame(snapshot, marshal)
	frames.latest, frames.at, frames.revision = frame, time.Now(), revision

	return frame
}
