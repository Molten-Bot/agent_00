package main

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Molten-Bot/agent_00/internal/githubutil"
)

func TestLocalTaskAdmissionWaitsForGitHubCooldown(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "resume"
		if stop {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				cooldown := &githubutil.Cooldown{}
				cooldown.ClassifyFailure(http.StatusTooManyRequests, http.Header{"Retry-After": {"20"}}, "", errors.New("rate limited"))
				states := make(chan string, 2)
				lease := &taskWorkspaceLease{logf: t.Logf, onState: func(state string) { states <- state }}
				done := make(chan error, 1)
				go func() { done <- waitForLocalTaskAdmission(ctx, nil, cooldown, lease) }()

				if state := <-states; state != "waiting_for_github" {
					t.Fatalf("expected queued wait, got %q", state)
				}
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("admitted during cooldown: %v", err)
				default:
				}
				if stop {
					cancel()
					if err := <-done; !errors.Is(err, context.Canceled) {
						t.Fatalf("admission after cancel = %v", err)
					}
					return
				}
				time.Sleep(20 * time.Second)
				if err := <-done; err != nil {
					t.Fatalf("admission after cooldown = %v", err)
				}
				if state := <-states; state != "queued" {
					t.Fatalf("expected task to return to queue, got %q", state)
				}
			})
		})
	}
}
