package web

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/Molten-Bot/agent_00/internal/githubutil"
)

const (
	streamSnapshotInterval  = 120 * time.Millisecond
	streamDashboardInterval = time.Second
)

// A handler shares one producer across its SSE connections. Readers pick up
// the latest frame after a write, so slow connections cannot block the producer.
type snapshotStream struct {
	mu      sync.Mutex
	session *streamSession
}

// All session fields are protected by snapshotStream.mu.
type streamSession struct {
	readers          int
	done             chan struct{}
	changed          chan struct{}
	latest           *streamFrame
	refreshAt        time.Time
	refreshRequested bool
}

type streamFrame struct {
	update    []byte
	dashboard *streamDashboardPayload
	full      func() []byte
}

type streamDashboardPayload struct {
	json []byte
}

type streamDashboard struct {
	Stats        DashboardStats `json:"stats"`
	Repositories []Repository   `json:"repositories,omitempty"`
	Releases     []Release      `json:"releases"`
	Events       []Event        `json:"events"`
}

type streamUpdate struct {
	GeneratedAt             string                    `json:"generated_at"`
	Resources               ResourceMetrics           `json:"resources"`
	Tasks                   []Task                    `json:"tasks"`
	PromptedRepos           []string                  `json:"prompted_repos,omitempty"`
	CustomLibraryGeneration int64                     `json:"custom_library_generation"`
	GitHubRate              githubutil.RateStatus     `json:"github_rate,omitzero"`
	VerifiedTaskPRs         map[string]verifiedTaskPR `json:"verified_task_prs,omitempty"`
}

func (s Server) handleStream(w http.ResponseWriter, r *http.Request) {
	if s.Broker == nil {
		http.Error(w, "monitor broker is unavailable", http.StatusServiceUnavailable)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	stream := s.stream
	if stream == nil {
		stream = &snapshotStream{}
	}
	session, ready, unsubscribe := stream.subscribe(s)
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	if ready != nil {
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		}
	}

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	var last *streamFrame
	for {
		stream.mu.Lock()
		frame, changed := session.latest, session.changed
		stream.mu.Unlock()
		if frame != last {
			payload := frame.update
			if last == nil || frame.dashboard != last.dashboard {
				payload = frame.full()
			}
			if _, err := w.Write(payload); err != nil {
				return
			}
			flusher.Flush()
			last = frame
		}
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-keepalive.C:
			if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (h *snapshotStream) subscribe(s Server) (*streamSession, <-chan struct{}, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.session == nil {
		h.session = &streamSession{done: make(chan struct{}), changed: make(chan struct{})}
		go h.run(s, h.session)
	}
	session := h.session
	session.readers++
	// A connection joining an idle stream needs a fresh baseline. All
	// connections arriving before that refresh share the same frame.
	var ready <-chan struct{}
	if !time.Now().Before(session.refreshAt) {
		session.refreshRequested = true
		ready = session.changed
	}
	return session, ready, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		session.readers--
		if session.readers == 0 {
			close(session.done)
			h.session = nil
		}
	}
}

func (h *snapshotStream) run(s Server, session *streamSession) {
	updates, unsubscribe := s.Broker.Subscribe()
	defer unsubscribe()
	ticker := time.NewTicker(streamSnapshotInterval)
	defer ticker.Stop()

	var dashboard *streamDashboardPayload
	var projector issueTaskProjector
	var projectedRevision uint64
	dashboardPending := false

	for dirty := true; ; {
		h.mu.Lock()
		if h.session != session {
			h.mu.Unlock()
			return
		}
		now := time.Now()
		revision := s.Broker.issueProjectionRevision.Load()
		// Durable issue actions invalidate the projector immediately. During
		// log bursts, the trailing refresh also picks up journal changes
		// written by workers out of process.
		refresh := dashboard == nil || revision != projectedRevision ||
			((dirty || dashboardPending || session.refreshRequested) && !now.Before(session.refreshAt))
		if dirty || refresh {
			if refresh {
				projector = s.issueTaskProjector(nil)
			}
			snapshot := s.withTaskControls(s.Broker.snapshot(snapshotOptions{
				logs: snapshotLogsStream, aggregates: refresh, issueTasks: projector,
			}))
			frame, err := encodeStreamFrame(snapshot, dashboard, refresh)
			if err != nil {
				s.logf("localruntime.ui status=warn event=marshal_snapshot err=%q", err)
			} else {
				dashboard = frame.dashboard
				if refresh {
					projectedRevision = revision
					session.refreshAt = now.Add(streamDashboardInterval)
					session.refreshRequested = false
				}
				session.latest = frame
				close(session.changed)
				session.changed = make(chan struct{})
			}
			dashboardPending = !refresh
		}
		h.mu.Unlock()

		select {
		case <-session.done:
			return
		case <-ticker.C:
			select {
			case <-updates:
				dirty = true
			default:
				dirty = false
			}
		}
	}
}

func encodeStreamFrame(snapshot Snapshot, dashboard *streamDashboardPayload, refresh bool) (*streamFrame, error) {
	if refresh {
		body, err := json.Marshal(streamDashboard{
			Stats: snapshot.Stats, Repositories: snapshot.Repositories, Releases: snapshot.Releases,
		})
		if err != nil {
			return nil, err
		}
		dashboard = &streamDashboardPayload{json: body}
	}
	body, err := json.Marshal(streamUpdate{
		GeneratedAt: snapshot.GeneratedAt, Resources: snapshot.Resources, Tasks: snapshot.Tasks,
		PromptedRepos: snapshot.PromptedRepos, CustomLibraryGeneration: snapshot.CustomLibraryGeneration,
		GitHubRate: snapshot.GitHubRate, VerifiedTaskPRs: snapshot.VerifiedTaskPRs,
	})
	if err != nil {
		return nil, err
	}
	update := append(append([]byte("data: "), body...), '\n', '\n')
	return &streamFrame{
		update:    update,
		dashboard: dashboard,
		full: sync.OnceValue(func() []byte {
			// Join the already encoded JSON objects without re-encoding either.
			prefix := update[:len(update)-3]
			full := make([]byte, 0, len(prefix)+len(dashboard.json)+2)
			full = append(full, prefix...)
			full = append(full, ',')
			full = append(full, dashboard.json[1:]...)
			return append(full, '\n', '\n')
		}),
	}, nil
}
