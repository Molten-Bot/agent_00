package web

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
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
	marshal func(any) ([]byte, error)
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
	projectedJournals streamJournals
	dashboardPending  bool
	refreshRequested  bool
}

type streamJournals struct {
	claims, workflows journalFile
}

func (a streamJournals) matches(b streamJournals) bool {
	return a.claims.matches(b.claims) && a.workflows.matches(b.workflows)
}

type journalFile struct {
	info fs.FileInfo
	err  error
}

func (s Server) streamJournals() streamJournals {
	var journals streamJournals
	// Claim writes replace files atomically, changing the directory metadata.
	if s.IssueClaims != nil && s.IssueClaims.Root != "" {
		journals.claims.info, journals.claims.err = os.Stat(s.IssueClaims.Root)
	}
	if s.Workflows != nil && s.Workflows.StatePath != "" {
		journals.workflows.info, journals.workflows.err = os.Stat(s.Workflows.StatePath)
	}
	return journals
}

func (a journalFile) matches(b journalFile) bool {
	if a.info == nil || b.info == nil {
		isMissing := func(f journalFile) bool { return f.err == nil || errors.Is(f.err, fs.ErrNotExist) }
		return a.info == nil && b.info == nil && isMissing(a) && isMissing(b)
	}
	return os.SameFile(a.info, b.info) && a.info.ModTime().Equal(b.info.ModTime()) && a.info.Size() == b.info.Size()
}

type streamFrame struct {
	update        []byte
	dashboard     *streamDashboardPayload
	withDashboard func() []byte
	full          func() ([]byte, error)
}

type streamDashboardPayload struct {
	json    []byte
	catalog *streamCatalog
}

type streamCatalog struct {
	// The revision changes only when connected readers need a new catalog.
	revision     uint64
	json         func() ([]byte, error)
	repositories []Repository
}

type streamRepositories struct {
	Repositories []Repository `json:"repositories"`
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
			case last == nil || frame.dashboard.catalog.revision != last.dashboard.catalog.revision:
				var err error
				payload, err = frame.full()
				if err != nil {
					s.logf("localruntime.ui status=warn event=marshal_snapshot err=%q", err)
					return
				}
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
	// Reuse a complete baseline only while the broker and journals still
	// match it. Connections waiting for a refresh share that refresh.
	var ready <-chan struct{}
	if len(session.updates) > 0 || session.dashboardPending || session.projectedRevision != s.Broker.issueProjectionRevision.Load() ||
		!time.Now().Before(session.refreshAt) || !session.projectedJournals.matches(s.streamJournals()) {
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
	marshal := h.marshal
	if marshal == nil {
		marshal = json.Marshal
	}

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
		projectionInvalid := dashboard == nil || revision != session.projectedRevision
		refreshDue := !now.Before(session.refreshAt)
		refresh := projectionInvalid || session.refreshRequested || ((dirty || session.dashboardPending) && refreshDue)
		if dirty || refresh {
			var journals streamJournals
			var reloadProjection bool
			if refresh {
				// Record metadata before reading so a concurrent write is
				// picked up by the next reconnect even if the read missed it.
				journals = s.streamJournals()
				// A joining reader may need fresh aggregates while the
				// journal projection is current. Keep the scheduled scan
				// to catch changes that metadata alone cannot detect.
				reloadProjection = projectionInvalid || refreshDue || !session.projectedJournals.matches(journals)
				if reloadProjection {
					projector = loadIssueTasks()
				}
			}
			snapshot := s.withTaskControls(s.Broker.snapshot(snapshotOptions{
				logs: snapshotLogsStream, aggregates: refresh, issueTasks: projector,
			}))
			frame, err := encodeStreamFrame(snapshot, dashboard, refresh, marshal)
			if err != nil {
				s.logf("localruntime.ui status=warn event=marshal_snapshot err=%q", err)
			} else if revision == s.Broker.issueProjectionRevision.Load() {
				dashboard = frame.dashboard
				if reloadProjection {
					session.projectedRevision = revision
					session.projectedJournals = journals
					session.refreshAt = now.Add(streamDashboardInterval)
				}
				if refresh {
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

func encodeStreamFrame(snapshot Snapshot, dashboard *streamDashboardPayload, refresh bool, marshal func(any) ([]byte, error)) (*streamFrame, error) {
	if refresh {
		body, err := marshal(streamDashboard{
			Stats: snapshot.Stats, Releases: snapshot.Releases,
		})
		if err != nil {
			return nil, err
		}
		var catalog *streamCatalog
		for i := range snapshot.Repositories {
			slices.Sort(snapshot.Repositories[i].PullRequests)
		}
		if dashboard != nil && reflect.DeepEqual(snapshot.Repositories, dashboard.catalog.repositories) {
			catalog = dashboard.catalog
		} else {
			var revision uint64 = 1
			if dashboard != nil {
				revision = dashboard.catalog.revision
				if !slices.EqualFunc(snapshot.Repositories, dashboard.catalog.repositories, sameStreamRepository) {
					revision++
				}
			}
			// Keep elapsed durations current for new readers. Encode only when
			// a reader needs a full frame, sharing the result across readers.
			repositories := snapshot.Repositories
			catalog = &streamCatalog{
				revision: revision, repositories: repositories,
				json: sync.OnceValues(func() ([]byte, error) {
					return marshal(streamRepositories{Repositories: repositories})
				}),
			}
		}
		dashboard = &streamDashboardPayload{json: body, catalog: catalog}
	}
	body, err := marshal(streamUpdate{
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
		full: sync.OnceValues(func() ([]byte, error) {
			catalog, err := dashboard.catalog.json()
			if err != nil {
				return nil, err
			}
			return joinStreamObjects(update, dashboard.json, catalog), nil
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
