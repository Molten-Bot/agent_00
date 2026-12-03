package web

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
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
	readers           int
	done              chan struct{}
	changed           chan struct{}
	updates           <-chan struct{}
	latest            *streamFrame
	refreshAt         time.Time
	projectedRevision uint64
	dashboardPending  bool
	refreshRequested  bool
}

type streamFrame struct {
	update        []byte
	dashboard     *streamDashboardPayload
	withDashboard func() []byte
	full          func() []byte
}

type streamDashboardPayload struct {
	json    []byte
	catalog *streamCatalog
}

type streamCatalog struct {
	json         []byte
	repositories []Repository
}

type streamDashboard struct {
	Stats    DashboardStats `json:"stats"`
	Releases []Release      `json:"releases"`
	Events   []Event        `json:"events"`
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
	s.serveStream(w, r, func() issueTaskProjector { return s.issueTaskProjector(nil) })
}

func (s Server) serveStream(w http.ResponseWriter, r *http.Request, loadIssueTasks func() issueTaskProjector) {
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
	session, ready, unsubscribe := stream.subscribe(s, loadIssueTasks)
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
			switch {
			case last == nil || frame.dashboard.catalog != last.dashboard.catalog:
				payload = frame.full()
			case frame.dashboard != last.dashboard:
				payload = frame.withDashboard()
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

func (h *snapshotStream) subscribe(s Server, loadIssueTasks func() issueTaskProjector) (*streamSession, <-chan struct{}, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.session == nil {
		updates, unsubscribe := s.Broker.Subscribe()
		h.session = &streamSession{done: make(chan struct{}), changed: make(chan struct{}), updates: updates}
		go func(session *streamSession) {
			defer unsubscribe()
			h.run(s, session, loadIssueTasks)
		}(h.session)
	}
	session := h.session
	session.readers++
	// Wait for pending broker changes before sending a baseline. Connections
	// arriving before the next refresh share it.
	var ready <-chan struct{}
	if len(session.updates) > 0 || session.dashboardPending || session.projectedRevision != s.Broker.issueProjectionRevision.Load() ||
		!time.Now().Before(session.refreshAt) {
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

func (h *snapshotStream) run(s Server, session *streamSession, loadIssueTasks func() issueTaskProjector) {
	ticker := time.NewTicker(streamSnapshotInterval)
	defer ticker.Stop()

	var dashboard *streamDashboardPayload
	var projector issueTaskProjector

	for {
		h.mu.Lock()
		if h.session != session {
			h.mu.Unlock()
			return
		}
		now := time.Now()
		revision := s.Broker.issueProjectionRevision.Load()
		dirty := false
		select {
		case <-session.updates:
			dirty = true
		default:
		}
		// Durable issue actions invalidate the projector immediately. During
		// log bursts, the trailing refresh also picks up journal changes
		// written by workers out of process.
		refresh := dashboard == nil || revision != session.projectedRevision || session.refreshRequested ||
			((dirty || session.dashboardPending) && !now.Before(session.refreshAt))
		if dirty || refresh {
			if refresh {
				projector = loadIssueTasks()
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
					session.projectedRevision = revision
					session.refreshAt = now.Add(streamDashboardInterval)
					session.refreshRequested = false
				}
				session.latest = frame
				close(session.changed)
				session.changed = make(chan struct{})
			}
			session.dashboardPending = !refresh
		}
		h.mu.Unlock()

		select {
		case <-session.done:
			return
		case <-ticker.C:
		}
	}
}

func encodeStreamFrame(snapshot Snapshot, dashboard *streamDashboardPayload, refresh bool) (*streamFrame, error) {
	if refresh {
		body, err := json.Marshal(streamDashboard{
			Stats: snapshot.Stats, Releases: snapshot.Releases,
		})
		if err != nil {
			return nil, err
		}
		var catalog *streamCatalog
		for i := range snapshot.Repositories {
			slices.Sort(snapshot.Repositories[i].PullRequests)
		}
		if dashboard != nil && slices.EqualFunc(snapshot.Repositories, dashboard.catalog.repositories, sameStreamRepository) {
			catalog = dashboard.catalog
		} else {
			body, err := json.Marshal(struct {
				Repositories []Repository `json:"repositories"`
			}{snapshot.Repositories})
			if err != nil {
				return nil, err
			}
			catalog = &streamCatalog{repositories: snapshot.Repositories, json: body}
		}
		dashboard = &streamDashboardPayload{json: body, catalog: catalog}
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
		withDashboard: sync.OnceValue(func() []byte {
			return joinStreamObjects(update, dashboard.json)
		}),
		full: sync.OnceValue(func() []byte {
			return joinStreamObjects(update, dashboard.json, dashboard.catalog.json)
		}),
	}, nil
}

func sameStreamRepository(a, b Repository) bool {
	// Elapsed time for active tasks advances even when their only change is
	// a log line. Keep dashboard timers live without resending the catalog.
	if a.Stats.ActiveTasks > 0 && b.Stats.ActiveTasks > 0 {
		a.Stats.TotalDurationSeconds, b.Stats.TotalDurationSeconds = 0, 0
		a.Stats.AverageDurationSeconds, b.Stats.AverageDurationSeconds = 0, 0
		a.Stats.TotalSavedSeconds, b.Stats.TotalSavedSeconds = 0, 0
	}
	return reflect.DeepEqual(a, b)
}

func joinStreamObjects(update []byte, objects ...[]byte) []byte {
	// Join the already encoded JSON objects without re-encoding them.
	size := len(update)
	for _, object := range objects {
		size += len(object) - 1
	}
	frame := make([]byte, 0, size)
	frame = append(frame, update[:len(update)-3]...)
	for _, object := range objects {
		frame = append(frame, ',')
		frame = append(frame, object[1:len(object)-1]...)
	}
	return append(frame, '}', '\n', '\n')
}
