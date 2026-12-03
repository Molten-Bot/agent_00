package workflow

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/Molten-Bot/agent_00/internal/githubutil"
)

// ReviewOutcomePath locates the durable review evidence for a task request.
func ReviewOutcomePath(root, requestID string) string {
	return filepath.Join(root, "review-receipts", fmt.Sprintf("%x.json", sha256.Sum256([]byte(requestID))))
}

// SaveReviewOutcome keeps review evidence after the task workspace is cleaned
// and the workflow activation is retired.
func SaveReviewOutcome(root, requestID string, outcome Outcome) error {
	// A failed no-op without a PR carries the worker's fixed diagnostic.
	// Other errors can include repository details and are omitted here.
	if !outcome.FailedNoOp() {
		outcome.Reason = ""
	}
	return writeAtomic(ReviewOutcomePath(root, requestID), outcome)
}

func LoadReviewOutcome(root, requestID string) (Outcome, error) {
	var outcome Outcome
	data, err := os.ReadFile(ReviewOutcomePath(root, requestID))
	if err != nil {
		return outcome, err
	}
	if err := decodeStrict(data, &outcome); err != nil {
		return Outcome{}, err
	}
	return outcome, nil
}

// ReviewHistoryPath locates submitted reviews archived by issue workspace maintenance.
// Keep history independent of the outcome, which can be rewritten by the runner.
func ReviewHistoryPath(root, requestID string) string {
	return filepath.Join(root, "review-receipts", fmt.Sprintf("%x.history.json", sha256.Sum256([]byte(requestID))))
}

func LoadReviewHistory(root, requestID string) ([]githubutil.ReviewReceipt, error) {
	path := ReviewHistoryPath(root, requestID)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected a regular review history file at %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var history []githubutil.ReviewReceipt
	if err := decodeStrict(data, &history); err != nil {
		return nil, err
	}
	return history, nil
}

func ArchiveReviewHistory(root, requestID string, receipts []githubutil.ReviewReceipt) error {
	if len(receipts) == 0 {
		return nil
	}
	history, err := LoadReviewHistory(root, requestID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Base and head refreshes can submit more reviews than the repair budget.
	// Keep up to 64 submissions, including the most recent refreshes.
	const maxHistory = 64
	history = append(history, receipts...)
	slices.SortStableFunc(history, func(a, b githubutil.ReviewReceipt) int {
		return cmp.Compare(a.ReviewID, b.ReviewID)
	})
	history = slices.CompactFunc(history, func(a, b githubutil.ReviewReceipt) bool {
		return a.ReviewID == b.ReviewID
	})
	history = history[max(0, len(history)-maxHistory):]
	if err := writeAtomic(ReviewHistoryPath(root, requestID), history); err != nil {
		return err
	}
	// Persist the review-receipts directory entry if this is its first write.
	dir, err := os.Open(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
