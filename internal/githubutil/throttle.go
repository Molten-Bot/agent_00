package githubutil

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
)

type RateLimitError struct {
	Cause   error
	RetryAt time.Time
	// Rejected indicates a locally gated command or a single API request
	// that GitHub explicitly rejected before doing any work.
	Rejected bool
}

func (e *RateLimitError) Error() string {
	return "GitHub API rate limited; retry at " + e.RetryAt.UTC().Format(time.RFC3339)
}
func (e *RateLimitError) Unwrap() error { return e.Cause }

// WritePacingError reports a locally deferred write before it runs.
type WritePacingError struct {
	RetryAt time.Time
	Cause   error
}

func (e *WritePacingError) Error() string {
	if e.Cause != nil {
		return "Local GitHub write pacing: " + e.Cause.Error() + " before command start"
	}
	return "Waiting for the shared GitHub write budget until " + e.RetryAt.UTC().Format(time.RFC3339Nano)
}

func (e *WritePacingError) Unwrap() error { return e.Cause }

// ReadPacingError reports a read deferred by the local request coordinator.
type ReadPacingError struct {
	RetryAt time.Time
	Cause   error
}

func (e *ReadPacingError) Error() string {
	if e.Cause != nil {
		return "Local GitHub read pacing: " + e.Cause.Error() + " before command start"
	}
	return "Waiting for the shared GitHub read budget until " + e.RetryAt.UTC().Format(time.RFC3339Nano)
}

func (e *ReadPacingError) Unwrap() error { return e.Cause }

// Cooldown is shared by pollers using the same GitHub credentials. Pollers
// retry on their normal ticks. Never replay a possibly mutating gh command.
type Cooldown struct {
	mu               sync.Mutex
	until            time.Time
	startedAt        time.Time
	delay            time.Duration
	budgets          map[string]Budget
	primary          map[string]time.Time
	cache            map[string]cachedResponse
	installationOnce sync.Once
	installation     *Cooldown
	serial           chan struct{}
	discoveryNext    time.Time
	requestNext      time.Time
	coreNext         time.Time
	writeNext        time.Time
	writeQueue       []*writeReservation
	writeChanged     chan struct{}
	slowUntil        time.Time

	// Logf enables buffered GitHub CLI HTTP tracing. Only counters and
	// GitHub rate-limit metadata leave the coordinator.
	Logf func(string, ...any)
	Now  func() time.Time
}

func (c *Cooldown) clock() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Budget is the most recently observed core REST quota for this window.
type Budget struct {
	Remaining int       `json:"remaining"`
	Limit     int       `json:"limit"`
	ResetAt   time.Time `json:"resetAt"`
}
type RateStatus struct {
	Core              *Budget    `json:"core,omitempty"`
	RetryAt           *time.Time `json:"retryAt,omitempty"`
	CooldownStartedAt *time.Time `json:"cooldownStartedAt,omitempty"`
	DiscoveryPaused   bool       `json:"discoveryPaused,omitempty"`
}

func (c *Cooldown) Status() RateStatus {
	var status RateStatus
	if c == nil {
		return status
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock()
	if until := c.deadlineLocked(""); now.Before(until) {
		status.RetryAt = &until
		startedAt := c.startedAt
		status.CooldownStartedAt = &startedAt
	}
	if budget := c.budgets["core"]; now.Before(budget.ResetAt) {
		status.Core = &budget
		status.DiscoveryPaused = budget.Remaining <= discoveryReserve(budget.Limit)
	}
	return status
}

func (c *Cooldown) CheckDiscovery() error {
	status := c.Status()
	if status.RetryAt != nil {
		return &RateLimitError{RetryAt: *status.RetryAt}
	}
	if status.DiscoveryPaused {
		return &RateLimitError{RetryAt: status.Core.ResetAt}
	}
	return nil
}

func discoveryReserve(limit int) int { return max(1, min(25, limit/100)) }

func (c *Cooldown) observe(headers http.Header) {
	resource := headers.Get("X-RateLimit-Resource")
	if c == nil || (resource != "core" && resource != "graphql" && resource != "search" && resource != "code_search") {
		return
	}
	limit, e1 := strconv.Atoi(headers.Get("X-RateLimit-Limit"))
	remaining, e2 := strconv.Atoi(headers.Get("X-RateLimit-Remaining"))
	reset, e3 := strconv.ParseInt(headers.Get("X-RateLimit-Reset"), 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || limit <= 0 || remaining < 0 || remaining > limit {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	resetAt := time.Unix(reset, 0).UTC()
	old := c.budgets[resource]
	if resetAt.Before(old.ResetAt) || (resetAt.Equal(old.ResetAt) && remaining > old.Remaining) {
		return
	}
	if c.budgets == nil {
		c.budgets = make(map[string]Budget)
	}
	c.budgets[resource] = Budget{Remaining: remaining, Limit: limit, ResetAt: resetAt}
	if remaining == 0 {
		previousDeadline := c.deadlineLocked("")
		c.pausePrimary(resource, resetAt)
		c.recordCooldownStart(c.clock(), previousDeadline)
	}
}

func (c *Cooldown) RetryAt() time.Time {
	return c.retryAt("")
}

func (c *Cooldown) retryAt(resource string) time.Time {
	if c == nil {
		return time.Time{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if until := c.deadlineLocked(resource); c.clock().Before(until) {
		return until
	}
	return time.Time{}
}

func (c *Cooldown) deadlineLocked(resource string) time.Time {
	return latestTime(c.until, latestTime(c.primary["core"], c.primary[resource]))
}

// Only a gap in the global cooldown starts a new warning.
func (c *Cooldown) recordCooldownStart(now, previousDeadline time.Time) {
	if !now.Before(previousDeadline) && now.Before(c.deadlineLocked("")) {
		c.startedAt = now
	}
}

func latestTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func (c *Cooldown) pausePrimary(resource string, until time.Time) {
	switch resource {
	case "graphql", "search", "code_search":
	default:
		resource = "core"
	}
	if c.primary == nil {
		c.primary = make(map[string]time.Time)
	}
	c.primary[resource] = latestTime(c.primary[resource], until)
}

// ReviewInstallation isolates the quota for the separate review-check GitHub App.
func (c *Cooldown) ReviewInstallation() *Cooldown {
	if !c.TracksRequests() {
		return c
	}
	c.installationOnce.Do(func() {
		c.installation = &Cooldown{Logf: c.Logf, Now: c.Now}
	})
	return c.installation
}

// Wait lets an active worker preserve its current work while waiting out a
// definite rejection. Background pollers return instead and retry on a tick.
func (c *Cooldown) Wait(ctx context.Context, until time.Time) error {
	timer := time.NewTimer(until.Sub(c.clock()))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type requestClassKey struct{}
type serialOwnerKey struct{}
type cliTraceKey struct{}
type writeReservationKey struct{}
type writeRetryScopeKey struct{}
type workflowWriteRetryKey struct{}
type writeAdmissionDeadlineKey struct{}

type writeReservation struct {
	id            string // Workflow merge ID.
	scope         string // Recovery operation that owns an ordinary retry.
	retryKey      [sha256.Size]byte
	readyAt       time.Time // Earliest admission time under the request budgets.
	expiresAt     time.Time // Zero while an ordinary waiter is attached.
	heldSince     time.Time // A merge retry is revalidating before attempting the write.
	workflowRetry bool      // Retry runs on the same serial loop as merge revalidation.
}

// WithWriteReservation lets a deferred write claim its place on a later retry.
// Pass an empty ID for reconciler writes that must defer instead of blocking.
func WithWriteReservation(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, writeReservationKey{}, id)
}

// WithWriteRetryScope lets a recovery operation replace a skipped parked command.
// Only one command per scope can be awaiting admission on each coordinator.
func WithWriteRetryScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, writeRetryScopeKey{}, scope)
}

// WithWorkflowWriteRetryScope marks a parked write as retried by the workflow loop.
func WithWorkflowWriteRetryScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(WithWriteRetryScope(ctx, scope), workflowWriteRetryKey{}, true)
}

// CancelParkedWrites releases a recovery operation's parked priority.
func (c *Cooldown) CancelParkedWrites(scope string) {
	if c == nil || scope == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeWriteReservationLocked(slices.IndexFunc(c.writeQueue, func(r *writeReservation) bool {
		return r.scope == scope && !r.expiresAt.IsZero()
	}))
}

// WithWriteAdmissionDeadline lets a deferred write yield while waiting for
// admission. The admitted check and command use the caller's context.
func WithWriteAdmissionDeadline(ctx context.Context, deadline time.Time) context.Context {
	return context.WithValue(ctx, writeAdmissionDeadlineKey{}, deadline)
}

// WriteReservationPriorities snapshots merge reservation order for scheduling
// retries. Earlier reservations have higher priority. Missing IDs rank last.
func (c *Cooldown) WriteReservationPriorities() map[string]int {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	priorities := make(map[string]int)
	for i, reservation := range c.writeQueue {
		if reservation.id != "" {
			priorities[reservation.id] = len(c.writeQueue) - i
		}
	}
	return priorities
}

// HoldWriteReservation keeps a retry's priority until it defers again or cancels.
func (c *Cooldown) HoldWriteReservation(id string) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock()
	c.expireWriteReservationsLocked(now, id)
	if index := slices.IndexFunc(c.writeQueue, func(r *writeReservation) bool { return r.id == id }); index >= 0 &&
		c.writeQueue[index].heldSince.IsZero() {
		c.writeQueue[index].heldSince = now
	}
}

// DelayWriteReservation keeps an existing retry in place while it waits for quota.
func (c *Cooldown) DelayWriteReservation(id string, retryAt time.Time) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if index := slices.IndexFunc(c.writeQueue, func(r *writeReservation) bool { return r.id == id }); index >= 0 {
		reservation := c.writeQueue[index]
		if !reservation.heldSince.IsZero() {
			c.endWriteRevalidationLocked(index, c.clock())
		}
		reservation.readyAt, reservation.expiresAt = retryAt, retryAt.Add(writeInterval)
		c.notifyWriteWaitersLocked()
	}
}

// CancelWriteReservation releases priority when the retry is no longer eligible.
func (c *Cooldown) CancelWriteReservation(id string) {
	if c == nil || id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeWriteReservationLocked(slices.IndexFunc(c.writeQueue, func(r *writeReservation) bool { return r.id == id }))
}

func (c *Cooldown) removeWriteReservationLocked(index int) {
	if index >= 0 {
		if !c.writeQueue[index].heldSince.IsZero() {
			c.endWriteRevalidationLocked(index, c.clock())
		}
		c.writeQueue = slices.Delete(c.writeQueue, index, index+1)
		c.notifyWriteWaitersLocked()
	}
}

func (c *Cooldown) endWriteRevalidationLocked(index int, now time.Time) {
	heldSince := c.writeQueue[index].heldSince
	c.writeQueue[index].heldSince = time.Time{}
	// The workflow reconciler is serial. Other merges and review writebacks
	// cannot retry while this merge revalidates.
	for position, reservation := range c.writeQueue {
		if position == index || !reservation.workflowRetry {
			continue
		}
		if !reservation.expiresAt.IsZero() {
			since := latestTime(heldSince, reservation.readyAt)
			reservation.expiresAt = reservation.expiresAt.Add(max(0, now.Sub(since)))
			if position > index {
				reservation.expiresAt = latestTime(reservation.expiresAt, now.Add(writeInterval))
			}
		}
	}
}

// expireWriteReservationsLocked reports whether revalidation paused workflow retry expiry.
// Independently retried writes still expire on time.
func (c *Cooldown) expireWriteReservationsLocked(now time.Time, heldID string) (workflowExpiryPaused bool) {
	workflowExpiryPaused = slices.ContainsFunc(c.writeQueue, func(r *writeReservation) bool { return !r.heldSince.IsZero() })
	for index := 0; index < len(c.writeQueue); {
		reservation := c.writeQueue[index]
		held := heldID != "" && reservation.id == heldID
		if !reservation.expiresAt.IsZero() && !now.Before(reservation.expiresAt) &&
			(!reservation.workflowRetry || !workflowExpiryPaused && !held) {
			c.removeWriteReservationLocked(index)
		} else {
			index++
		}
	}
	return workflowExpiryPaused
}

func (c *Cooldown) notifyWriteWaitersLocked() {
	if c.writeChanged != nil {
		close(c.writeChanged)
		c.writeChanged = nil
	}
}

func HasCLITrace(ctx context.Context) bool {
	return ctx.Value(cliTraceKey{}) == true
}

func (c *Cooldown) TracksRequests() bool {
	return c != nil && c.Logf != nil
}

// WithCaller labels requests without including repository names, URLs or arguments.
func WithCaller(ctx context.Context, caller string) context.Context {
	return context.WithValue(ctx, requestClassKey{}, caller)
}

func WithDefaultCaller(ctx context.Context, caller string) context.Context {
	if ctx.Value(requestClassKey{}) != nil {
		return ctx
	}
	return WithCaller(ctx, caller)
}

// Background discovery has a sustained budget of 30 REST responses or 60
// GraphQL responses per minute. Charge every response, including each page.
const discoveryRequestInterval = 2 * time.Second

const (
	// Leave headroom under GitHub's secondary point and content creation limits.
	// Count all exchanges in an opaque CLI command at the command's rate.
	requestInterval = 150 * time.Millisecond
	writeInterval   = 8 * time.Second
	slowInterval    = time.Second
	slowWindow      = 15 * time.Minute
	// Issue recovery polls once a minute and may first recheck ownership.
	writeRetryGrace = time.Minute + writeInterval
)

func (c *Cooldown) acquire(ctx, callerCtx context.Context, cmd execx.Command, discovery, write, deferPacedWrite, boundWriteWait bool) (func(), error) {
	if ctx.Value(serialOwnerKey{}) == c {
		return func() {}, nil
	}
	resource := commandResource(cmd)
	c.mu.Lock()
	if c.serial == nil {
		c.serial = make(chan struct{}, 1)
	}
	c.mu.Unlock()
	release := func() { <-c.serial }
	id, fromReconciler := ctx.Value(writeReservationKey{}).(string)
	scope, _ := ctx.Value(writeRetryScopeKey{}).(string)
	workflowRetry := ctx.Value(workflowWriteRetryKey{}) == true
	var retryKey [sha256.Size]byte
	retainWaiter := write && id == "" && (fromReconciler || boundWriteWait)
	if retainWaiter {
		// Keep command arguments and input (possibly private) out of queue entries.
		h := sha256.New()
		fmt.Fprintf(h, "%q %q %q %q", cmd.Dir, cmd.Name, cmd.Args, cmd.Stdin)
		h.Sum(retryKey[:0])
	}
	var waiter *writeReservation
	var parked bool
	defer func() {
		if waiter != nil {
			c.mu.Lock()
			if parked || retainWaiter && errors.Is(ctx.Err(), context.DeadlineExceeded) &&
				(boundWriteWait && callerCtx.Err() == nil || fromReconciler) {
				waiter.workflowRetry = workflowRetry
				waiter.expiresAt = latestTime(c.clock(), waiter.readyAt).Add(writeRetryGrace)
				c.notifyWriteWaitersLocked()
			} else {
				c.removeWriteReservationLocked(slices.Index(c.writeQueue, waiter))
			}
			c.mu.Unlock()
		}
	}()
	for {
		select {
		case c.serial <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		if until := c.retryAt(resource); !until.IsZero() {
			release()
			return nil, &RateLimitError{RetryAt: until, Rejected: true}
		}
		if discovery {
			if err := c.CheckDiscovery(); err != nil {
				release()
				return nil, err
			}
		}
		c.mu.Lock()
		next := c.requestNext
		// Opaque CLI commands can make REST calls even when they usually
		// use GraphQL. Only explicit API commands identify a single bucket.
		if len(cmd.Args) == 0 || cmd.Args[0] != "api" || resource == "core" {
			next = latestTime(next, c.coreNext)
		}
		if discovery {
			next = latestTime(next, c.discoveryNext)
		}
		now := c.clock()
		var changed <-chan struct{}
		var deferWrite bool
		var waitForTurn bool
		if write {
			writePaced := now.Before(c.writeNext)
			next = latestTime(next, c.writeNext)
			workflowExpiryPaused := c.expireWriteReservationsLocked(now, "")
			if retainWaiter && waiter == nil {
				for index, reservation := range c.writeQueue {
					if reservation.scope != scope || reservation.expiresAt.IsZero() {
						continue
					}
					if reservation.retryKey == retryKey {
						waiter = reservation
						waiter.expiresAt = time.Time{}
						c.notifyWriteWaitersLocked()
						break
					}
					if scope != "" {
						c.removeWriteReservationLocked(index)
						break
					}
				}
			}
			if waiter != nil && !waiter.readyAt.Equal(next) {
				waiter.readyAt = next
				c.notifyWriteWaitersLocked()
			}
			// A distant deadline can reflect resource-specific pacing. Keep
			// other writes moving while they have room before the reserved slot.
			var blocker *writeReservation
			for _, reservation := range c.writeQueue {
				if now.Add(writeInterval).Before(reservation.readyAt) {
					continue
				}
				if reservation != waiter && (id == "" || reservation.id != id) {
					blocker = reservation
				}
				break
			}
			blocked := blocker != nil
			deferWrite = deferPacedWrite && writePaced || blocked && (deferPacedWrite || fromReconciler)
			if blocked && deferWrite {
				next = latestTime(next, latestTime(blocker.readyAt, now.Add(requestInterval)))
				if deferPacedWrite && blocker.id == "" && !blocker.expiresAt.IsZero() {
					// Leave time for a review retry on this same loop. A separately
					// recovered write can expire while the merge revalidates.
					delay := writeInterval
					if !blocker.workflowRetry {
						delay = min(delay, blocker.expiresAt.Sub(now))
					}
					next = latestTime(next, now.Add(delay))
				}
			}
			if deferWrite && id != "" {
				if index := slices.IndexFunc(c.writeQueue, func(r *writeReservation) bool { return r.id == id }); index >= 0 {
					reservation := c.writeQueue[index]
					if !reservation.heldSince.IsZero() {
						c.endWriteRevalidationLocked(index, now)
					}
					reservation.readyAt, reservation.expiresAt = next, next.Add(writeInterval)
					c.notifyWriteWaitersLocked()
				} else {
					c.writeQueue = append(c.writeQueue, &writeReservation{
						id: id, readyAt: next, expiresAt: next.Add(writeInterval), workflowRetry: true,
					})
				}
			}
			if waiter == nil && id == "" && !deferPacedWrite && (blocked || now.Before(next)) {
				waiter = &writeReservation{readyAt: next, retryKey: retryKey, scope: scope}
				c.writeQueue = append(c.writeQueue, waiter)
			}
			if deferWrite && retainWaiter {
				parked = true
			}
			if blocked && !deferWrite {
				if c.writeChanged == nil {
					c.writeChanged = make(chan struct{})
				}
				changed = c.writeChanged
				if blocker.expiresAt.IsZero() || blocker.workflowRetry && workflowExpiryPaused {
					waitForTurn = true
				} else {
					// Wake if a deferred retry never starts.
					next = latestTime(next, blocker.expiresAt)
				}
			}
		}
		c.mu.Unlock()
		if !waitForTurn && !now.Before(next) {
			return release, nil
		}
		// Release the permit so a paced write or scan cannot hold up
		// eligible reads or interactive work.
		release()
		if deferWrite {
			return nil, &WritePacingError{RetryAt: next}
		}
		if deadline, ok := ctx.Deadline(); ok && changed == nil && !next.Before(deadline) {
			if boundWriteWait {
				parked = callerCtx.Err() == nil
				return nil, &WritePacingError{RetryAt: next}
			}
			if !write && ctx.Value(requestClassKey{}) == "issue_recovery" {
				// Keep the claim's retry budget intact while reads are paced.
				return nil, &ReadPacingError{RetryAt: next}
			}
		}
		var wakeAt <-chan time.Time
		var timer *time.Timer
		if !waitForTurn {
			timer = time.NewTimer(next.Sub(c.clock()))
			wakeAt = timer.C
		}
		select {
		case <-ctx.Done():
		case <-wakeAt:
		case <-changed:
		}
		if timer != nil {
			timer.Stop()
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
}

// RunAfterWriteSlot waits for write admission before running the final check and command.
// The check and write share the permit so no local request can delay the write
// between checking its precondition and sending it. Both requests are charged.
func (c *Cooldown) RunAfterWriteSlot(ctx context.Context, runner execx.Runner, cmd execx.Command, include bool, check func(context.Context) error) (execx.Result, error) {
	return c.run(ctx, runner, cmd, include, nil, check, false, 0)
}

// RunWriteWithTimeout bounds the local admission wait and starts a fresh timeout
// for command execution once the write is admitted.
func (c *Cooldown) RunWriteWithTimeout(ctx context.Context, runner execx.Runner, cmd execx.Command, include bool, timeout time.Duration) (execx.Result, error) {
	return c.run(ctx, runner, cmd, include, nil, nil, false, timeout)
}

// RunOrDeferAfterWriteSlot returns a retry time if a write is paced.
// Once admitted, the final check and write share the permit and the write
// receives its own execution timeout.
func (c *Cooldown) RunOrDeferAfterWriteSlot(ctx context.Context, runner execx.Runner, cmd execx.Command, include bool, check func(context.Context) error, timeout time.Duration) (execx.Result, error) {
	return c.run(ctx, runner, cmd, include, nil, check, true, timeout)
}

func (c *Cooldown) Run(ctx context.Context, runner execx.Runner, cmd execx.Command, include bool) (execx.Result, error) {
	if c.TracksRequests() && cmd.Name == "gh" && len(cmd.Args) == 3 && cmd.Args[0] == "api" {
		if cmd.Args[2] == "--paginate" {
			cmd.Args = []string{"api", "--paginate", cmd.Args[1]}
		}
		if cmd.Args[1] == "--paginate" && cmd.Args[2] != "graphql" {
			return c.runRESTPages(ctx, runner, cmd)
		}
	}
	return c.run(ctx, runner, cmd, include, nil, nil, false, 0)
}

func (c *Cooldown) runRESTPages(ctx context.Context, runner execx.Runner, cmd execx.Command) (execx.Result, error) {
	var body strings.Builder
	seen := make(map[string]bool)
	for endpoint := cmd.Args[2]; endpoint != ""; {
		if seen[endpoint] {
			return execx.Result{}, fmt.Errorf("GitHub REST pagination repeated a page")
		}
		seen[endpoint] = true
		cmd.Args = []string{"api", endpoint}
		var link string
		result, err := c.run(ctx, runner, cmd, false, &link, nil, false, 0)
		if err != nil {
			return result, err
		}
		body.WriteString(result.Stdout)
		body.WriteByte('\n')
		endpoint = nextRESTPage(link)
	}
	return execx.Result{Stdout: body.String()}, nil
}

func (c *Cooldown) run(ctx context.Context, runner execx.Runner, cmd execx.Command, include bool, link *string, check func(context.Context) error, deferPacedWrite bool, timeout time.Duration) (execx.Result, error) {
	caller, _ := ctx.Value(requestClassKey{}).(string)
	if caller == "" {
		caller = "github_cli"
	}
	discovery := caller == "workflow_discovery" || caller == "pr_monitor"
	trace := c.TracksRequests() && cmd.Name == "gh"
	resource := commandResource(cmd)
	write := !IsReadCommand(cmd)
	if trace {
		waitCtx := ctx
		cancelWait := func() {}
		boundWriteWait := write && timeout > 0 && !deferPacedWrite
		if boundWriteWait {
			waitCtx, cancelWait = context.WithTimeout(ctx, timeout)
		} else if deadline, ok := ctx.Value(writeAdmissionDeadlineKey{}).(time.Time); write && deferPacedWrite && ok {
			waitCtx, cancelWait = context.WithDeadline(ctx, deadline)
		}
		release, err := c.acquire(waitCtx, ctx, cmd, discovery, write, deferPacedWrite, boundWriteWait)
		cancelWait()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				// A permit held by another command has no known release time.
				switch {
				case boundWriteWait:
					err = &WritePacingError{RetryAt: c.clock().Add(requestInterval), Cause: err}
				case !write && caller == "issue_recovery":
					// Ownership reads can contend for the same permit as writes.
					err = &ReadPacingError{RetryAt: c.clock().Add(requestInterval), Cause: err}
				}
			}
			var pacing *WritePacingError
			if errors.As(err, &pacing) {
				c.Logf("github event=write_pacing caller=%s retry_at=%s", caller, pacing.RetryAt.UTC().Format(time.RFC3339Nano))
			}
			return execx.Result{}, err
		}
		defer release()
		// Final write checks and worker publication can synchronously
		// validate their preconditions through the same coordinator.
		ctx = context.WithValue(ctx, serialOwnerKey{}, c)
	}
	if check != nil {
		if err := check(ctx); err != nil {
			return execx.Result{}, err
		}
		if err := ctx.Err(); err != nil {
			return execx.Result{}, err
		}
	}
	if until := c.retryAt(resource); !until.IsZero() {
		return execx.Result{}, &RateLimitError{RetryAt: until, Rejected: true}
	}
	if discovery {
		if err := c.CheckDiscovery(); err != nil {
			return execx.Result{}, err
		}
	}

	var cacheKey string
	if trace {
		cacheKey, cmd = stableRead(cmd)
		if saved := c.cache[cacheKey]; c.clock().Before(saved.expires) {
			c.Logf("github event=cache_hit caller=%s", caller)
			return execx.Result{Stdout: saved.body}, nil
		}
	}

	if include && !trace && len(cmd.Args) > 0 && cmd.Args[0] == "api" {
		cmd.Args = append([]string{"api", "--include"}, cmd.Args[1:]...)
	}
	if trace {
		env := cmd.Env
		if len(env) == 0 {
			env = os.Environ()
		}
		cmd.Env = slices.DeleteFunc(slices.Clone(env), func(value string) bool {
			return strings.HasPrefix(value, "GH_DEBUG=") || strings.HasPrefix(value, "GH_FORCE_TTY=")
		})
		cmd.Env = append(cmd.Env, "GH_DEBUG=api", "NO_COLOR=1")
		cmd.OmitFailureDetails = true
		ctx = context.WithValue(ctx, cliTraceKey{}, true)
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	result, err := runner.Run(ctx, cmd)
	var headers http.Header
	var status int
	singleRequest := cmd.Name == "gh" && len(cmd.Args) > 0 && cmd.Args[0] == "api" && !slices.Contains(cmd.Args, "--paginate")
	if trace {
		raw := result.Stderr
		responses, diagnostic := cliResponses(raw)
		result.Stderr = diagnostic
		if err != nil && diagnostic != "" {
			err = fmt.Errorf("%w (%s)", err, diagnostic)
		}
		failure := err
		var cost time.Duration
		var requests, coreRequests int
		for index, response := range responses {
			c.observe(response.headers)
			bucket := response.bucket()
			if bucket != "other" {
				requests++
			}
			if bucket == "core" || bucket == "rest" {
				coreRequests++
			}
			if bucket == "graphql" {
				cost += discoveryRequestInterval / 2
			} else if bucket != "other" {
				cost += discoveryRequestInterval
			}
			c.Logf("github event=http_response caller=%s bucket=%s status=%d", caller, bucket, response.status)
			message := ""
			if index == len(responses)-1 && failure != nil {
				message = strings.ToLower(diagnostic)
			}
			classified := c.ClassifyFailure(response.status, response.headers, message, failure)
			var rate *RateLimitError
			if errors.As(classified, &rate) {
				rate.Rejected = singleRequest && len(responses) == 1 && (response.status == 429 || response.status == 403)
				err = rate
			}
		}
		if requests > 0 {
			c.mu.Lock()
			now := c.clock()
			interval := requestInterval
			if now.Before(c.slowUntil) {
				interval = slowInterval
			}
			c.requestNext = latestTime(c.requestNext, now).Add(time.Duration(requests) * interval)
			budget := c.budgets["core"]
			if coreRequests > 0 && budget.Remaining > 0 && now.Before(budget.ResetAt) {
				spacing := budget.ResetAt.Sub(now) / time.Duration(budget.Remaining)
				c.coreNext = latestTime(c.coreNext, now).Add(time.Duration(coreRequests) * spacing)
				if c.coreNext.After(budget.ResetAt) {
					c.coreNext = budget.ResetAt
				}
			}
			if write {
				c.writeNext = latestTime(c.writeNext, now).Add(time.Duration(requests) * writeInterval)
			}
			if discovery {
				c.discoveryNext = now.Add(cost)
			}
			c.mu.Unlock()
		}
		if len(responses) == 0 {
			c.Logf("github event=no_http_response caller=%s", caller)
		} else {
			last := responses[len(responses)-1]
			headers, status = last.headers, last.status
		}
	} else {
		result.Stdout, headers, status = splitResponse(result.Stdout)
		if status == 0 {
			_, headers, status = splitResponse(result.Stderr)
		}
		c.observe(headers)
	}
	if err == nil {
		if link != nil {
			if status == 0 {
				return execx.Result{}, fmt.Errorf("GitHub REST pagination response headers are unavailable")
			}
			*link = headers.Get("Link")
		}
		if cacheKey != "" && status == http.StatusOK {
			if len(c.cache) >= 512 {
				clear(c.cache)
			}
			if c.cache == nil {
				c.cache = make(map[string]cachedResponse)
			}
			c.cache[cacheKey] = cachedResponse{result.Stdout, c.clock().Add(10 * time.Minute)}
		}
		return result, nil
	}
	var rate *RateLimitError
	if errors.As(err, &rate) {
		return result, err
	}
	if contextErr := ctx.Err(); contextErr != nil && !errors.Is(err, contextErr) {
		// os/exec can report "signal: killed" when the caller's deadline terminates gh.
		err = fmt.Errorf("%w: %w", contextErr, err)
	}
	message := strings.ToLower(result.Stderr + "\n" + err.Error())
	if trace && status != 0 {
		// The trace's final response and diagnostic were already classified.
		return result, err
	}
	return result, c.ClassifyFailure(status, headers, message, err)
}

// ClassifyFailure records the retry deadline for a throttled response. Only cause
// is retained, so HTTP callers can classify private bodies without exposing them.
func (c *Cooldown) ClassifyFailure(status int, headers http.Header, message string, cause error) error {
	limited := status == 429 || (status == 403 && (headers.Get("Retry-After") != "" || headers.Get("X-RateLimit-Remaining") == "0")) ||
		strings.Contains(message, "rate limit exceeded") || strings.Contains(message, "rate limit already exceeded") ||
		strings.Contains(message, "secondary rate limit") || strings.Contains(message, "rate limit was exceeded") || strings.Contains(message, "http 429") ||
		strings.Contains(message, "429 too many requests")
	if !limited {
		return cause
	}

	if c == nil {
		c = &Cooldown{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock()
	defer c.recordCooldownStart(now, c.deadlineLocked(""))
	retry := headers.Get("Retry-After")
	resetSeconds, resetErr := strconv.ParseInt(headers.Get("X-RateLimit-Reset"), 10, 64)
	reset := time.Unix(resetSeconds, 0)
	primary := resetErr == nil && reset.After(now) && headers.Get("X-RateLimit-Remaining") == "0"
	if primary && retry == "" && !strings.Contains(message, "secondary rate limit") {
		resource := headers.Get("X-RateLimit-Resource")
		c.pausePrimary(resource, reset)
		return &RateLimitError{Cause: cause, RetryAt: latestTime(reset, c.until)}
	}
	if !now.Before(c.until) {
		// A successful account lookup can precede a throttled scan.
		if now.Sub(c.until) > 15*time.Minute {
			c.delay = 0
		}
		c.delay = min(15*time.Minute, max(time.Minute, 2*c.delay))
	}
	if seconds, parseErr := strconv.ParseUint(retry, 10, 32); parseErr == nil {
		c.extend(now.Add(time.Duration(seconds) * time.Second))
	} else if date, parseErr := http.ParseTime(retry); parseErr == nil {
		c.extend(date)
	}
	if primary {
		c.extend(reset)
	}
	if !now.Before(c.until) {
		jitter := time.Duration(0)
		if c.TracksRequests() && c.Now == nil {
			jitter = rand.N(5 * time.Second)
		}
		c.until = now.Add(c.delay + jitter)
	}
	c.slowUntil = c.until.Add(slowWindow)
	return &RateLimitError{Cause: cause, RetryAt: c.until}
}

func (c *Cooldown) extend(deadline time.Time) {
	if deadline.After(c.until) {
		c.until = deadline
	}
}

// gh api --include --paginate emits a header block before each page.
// Only the last page's headers describe the command's final response.
func splitResponse(raw string) (string, http.Header, int) {
	if !strings.HasPrefix(raw, "HTTP/") {
		return raw, nil, 0
	}
	var body []string
	var headers http.Header
	var status int
	inHeaders := false
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "HTTP/") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				status, _ = strconv.Atoi(fields[1])
				headers = make(http.Header)
				inHeaders = true
				continue
			}
		}
		if inHeaders {
			if line == "" {
				inHeaders = false
			} else if k, v, ok := strings.Cut(line, ":"); ok {
				headers.Set(k, strings.TrimSpace(v))
			}
			continue
		}
		body = append(body, line)
	}
	return strings.Join(body, "\n"), headers, status
}
