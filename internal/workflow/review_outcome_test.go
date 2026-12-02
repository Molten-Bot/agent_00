package workflow

import (
	"testing"

	"github.com/Molten-Bot/agent_00/internal/githubutil"
)

func TestArchiveReviewHistoryBoundsAndDeduplicatesSubmissions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const requestID = "issue-task"
	receipts := make([]githubutil.ReviewReceipt, 70)
	for i := range receipts {
		receipts[i].ReviewID = int64(i + 1)
	}
	if err := ArchiveReviewHistory(root, requestID, receipts); err != nil {
		t.Fatal(err)
	}
	// A partial workspace removal can leave only a subset for the next sweep.
	if err := ArchiveReviewHistory(root, requestID, receipts[65:]); err != nil {
		t.Fatal(err)
	}
	history, err := LoadReviewHistory(root, requestID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 64 {
		t.Fatalf("archived %d reviews, want 64", len(history))
	}
	for i, receipt := range history {
		if receipt.ReviewID != int64(i+7) {
			t.Fatalf("archived review %d = %d, want %d", i, receipt.ReviewID, i+7)
		}
	}
}
