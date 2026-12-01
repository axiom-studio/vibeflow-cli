package vibeflowcli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The measured size is the tracked files of the commit and their total size;
// a submodule entry is not a file.
func TestReviewTreeSizeCountsTrackedFiles(t *testing.T) {
	dir := t.TempDir()
	reviewTestGit(t, dir, "init")
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("0123456789"), 0600)
	os.WriteFile(filepath.Join(dir, "pkg", "b.go"), []byte("abc"), 0600)
	reviewTestGit(t, dir, "add", ".")
	reviewTestGit(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",vendor/sub")
	reviewTestGit(t, dir, "commit", "-m", "tree")
	bytes, files, err := reviewTreeSize(context.Background(), dir, reviewTestGit(t, dir, "rev-parse", "HEAD"))
	if err != nil || bytes != 13 || files != 2 {
		t.Fatalf("tree size = %d bytes, %d files, %v; want 13 bytes, 2 files", bytes, files, err)
	}
}

// The head is measured and reported before anything is exported: a refusal
// stops the checkout with the cloud's reason and leaves no files behind, and
// an allowed size continues to the usual checkout.
func TestReviewCheckoutReportsSizeBeforeExport(t *testing.T) {
	source, e := reviewTestRepo(t)
	headBytes, headFiles, err := reviewTreeSize(context.Background(), source, e.Attempt.Round.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	reason := "this repository has 31,204 files and is 612 MiB; the Starter plan reviews repositories up to 20,000 files and 500 MiB"
	var reported []int64
	e.checkRepositorySize = func(_ context.Context, head string, bytes int64, files int) error {
		if head != e.Attempt.Round.HeadSHA {
			t.Errorf("measured %s, want the head", head)
		}
		reported = append(reported, bytes, int64(files))
		return reviewReportable("%s", reason)
	}
	root := t.TempDir()
	err = prepareReviewCheckout(context.Background(), source, root, e)
	if reviewFailureReason(err) != reason {
		t.Fatalf("refusal = %v, want the cloud's reason", err)
	}
	if len(reported) != 2 || reported[0] != headBytes || reported[1] != int64(headFiles) {
		t.Fatalf("reported %v, want %d bytes and %d files", reported, headBytes, headFiles)
	}
	if _, err := os.Stat(filepath.Join(root, "input")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused head was exported: %v", err)
	}
	e.checkRepositorySize = func(context.Context, string, int64, int) error { return nil }
	if err := prepareReviewCheckout(context.Background(), source, t.TempDir(), e); err != nil {
		t.Fatalf("an allowed head did not check out: %v", err)
	}
}

// The runner reports to the attempt's repository-size endpoint and follows
// the answer; a server without the endpoint does not limit by plan.
func TestReviewReportRepositorySize(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		answer map[string]any
		want   string // "" allowed, otherwise the reportable reason; "error" any non-reportable error
	}{
		{"allowed", http.StatusOK, map[string]any{"allowed": true}, ""},
		{"refused", http.StatusOK, map[string]any{"allowed": false, "reason": "  over the Starter plan limit  "}, "over the Starter plan limit"},
		{"refused without reason", http.StatusOK, map[string]any{"allowed": false}, "this repository is larger than the organization's plan reviews"},
		{"older server", http.StatusNotFound, nil, ""},
		{"server error", http.StatusInternalServerError, nil, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/rest/v1/vibeflow/projects/13/pr-review-runners/runner-1/jobs/job-1/attempts/attempt-1/repository-size" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				json.NewDecoder(r.Body).Decode(&got)
				if tc.status != http.StatusOK {
					w.WriteHeader(tc.status)
					return
				}
				json.NewEncoder(w).Encode(tc.answer)
			}))
			defer server.Close()
			w := &reviewWatch{client: NewClient(server.URL, "fixture-token"), options: reviewWatchOptions{ProjectID: 13}}
			w.state.ID = "runner-1"
			p := &reviewReceipt{JobID: "job-1", Execution: &reviewExecution{}}
			p.Execution.Attempt.ID = "attempt-1"
			head := strings.Repeat("a", 40)
			err := w.reportRepositorySize(context.Background(), p, head, 612<<20, 31204)
			if got["head_sha"] != head || got["bytes"] != float64(612<<20) || got["files"] != float64(31204) {
				t.Fatalf("reported %v", got)
			}
			switch tc.want {
			case "":
				if err != nil {
					t.Fatalf("err = %v, want none", err)
				}
			case "error":
				if err == nil || reviewFailureReason(err) != "" {
					t.Fatalf("err = %v, want a transient error", err)
				}
			default:
				if reviewFailureReason(err) != tc.want {
					t.Fatalf("reason = %q (%v), want %q", reviewFailureReason(err), err, tc.want)
				}
			}
		})
	}
}
