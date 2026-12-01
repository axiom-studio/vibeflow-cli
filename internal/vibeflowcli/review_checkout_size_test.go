package vibeflowcli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
)

// Opt-in replay of the real user's exact checkout, without a provider call,
// model invocation, source mutation, or test-only checkout implementation.
func TestReviewCheckoutRepositoryAcceptance(t *testing.T) {
	source := os.Getenv("PR_REVIEW_CHECKOUT_SOURCE")
	if source == "" {
		t.Skip("set PR_REVIEW_CHECKOUT_SOURCE, PR_REVIEW_CHECKOUT_BASE and PR_REVIEW_CHECKOUT_HEAD")
	}
	base, head := os.Getenv("PR_REVIEW_CHECKOUT_BASE"), os.Getenv("PR_REVIEW_CHECKOUT_HEAD")
	if !reviewSHA(base) || !reviewSHA(head) {
		t.Fatal("exact base and head SHAs are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	remote := reviewTestGit(t, source, "remote", "get-url", "origin")
	host, repository, err := reviewRemoteIdentity(remote)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("PR_REVIEW_CHECKOUT_THREE_TREES") == "1" {
		// Advance only a disposable target branch to exercise three full source
		// snapshots. The original repository remains read-only.
		original := source
		source = t.TempDir()
		reviewTestGit(t, source, "clone", "--shared", "--no-checkout", original, ".")
		reviewTestGit(t, source, "remote", "set-url", "origin", remote)
		tree := reviewTestGit(t, source, "rev-parse", base+"^{tree}")
		base = reviewTestGit(t, source, "commit-tree", tree, "-p", base, "-m", "Private target advancement for checkout acceptance")
		reviewTestGit(t, source, "update-ref", "refs/heads/review-fixture-target", base)
		reviewTestGit(t, source, "symbolic-ref", "HEAD", "refs/heads/review-fixture-target")
	}
	before := reviewTestGit(t, source, "status", "--porcelain")
	beforeHead := reviewTestGit(t, source, "rev-parse", "HEAD")
	e := &reviewExecution{}
	e.Review.ProviderHost = host
	e.Attempt.Round.BaseSHA, e.Attempt.Round.HeadSHA = base, head
	e.Attempt.Round.Details = reviewRepository{BaseRepositoryName: repository, HeadRepositoryName: repository, BaseCloneURL: remote, HeadCloneURL: remote}
	w := &reviewWatch{root: t.TempDir()}
	p := &reviewReceipt{RequestID: reviewUUID()}
	root := w.workDir(p)
	defer func() {
		if err := w.cleanup(p); err != nil {
			t.Errorf("owned checkout cleanup: %v", err)
		}
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Errorf("owned checkout remains: %v", err)
		}
	}()
	started := time.Now()
	if err := prepareReviewCheckout(ctx, source, root, e); err != nil {
		t.Fatalf("exact repository preparation after %s: %v", time.Since(started), err)
	}
	t.Logf("prepared full repository in %s", time.Since(started))
	mergeBase := reviewTestGit(t, source, "merge-base", base, head)
	trees := map[string]string{"base": base, "head": head}
	if mergeBase != base {
		trees["merge-base"] = mergeBase
	}
	for name, sha := range trees {
		entries, err := reviewGit(ctx, source, "ls-tree", "-rlz", "--full-tree", sha)
		if err != nil {
			t.Fatal(err)
		}
		var count int
		var total int64
		for _, entry := range bytes.Split(bytes.TrimSuffix(entries, []byte{0}), []byte{0}) {
			parts := bytes.SplitN(entry, []byte{'\t'}, 2)
			meta := strings.Fields(string(parts[0]))
			if len(parts) != 2 || len(meta) != 4 {
				t.Fatalf("unexpected tree entry: %q", entry)
			}
			if meta[1] != "blob" {
				continue
			}
			n, err := strconv.ParseInt(meta[3], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "input", name, string(parts[1]))
			var digest hash.Hash = sha1.New()
			if len(meta[2]) == 64 {
				digest = sha256.New()
			}
			fmt.Fprintf(digest, "blob %d\x00", n)
			var copied int64
			var copyErr error
			if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
				// The head is a real worktree, so a tracked symlink stays a
				// symlink; its blob is the link target, not the file it names.
				target, err := os.Readlink(path)
				copyErr = err
				written, _ := io.WriteString(digest, target)
				copied = int64(written)
			} else {
				f, err := os.Open(path)
				if err != nil {
					t.Fatalf("missing tracked file %s/%s: %v", name, parts[1], err)
				}
				copied, copyErr = io.Copy(digest, f)
				f.Close()
			}
			if copyErr != nil || copied != n || fmt.Sprintf("%x", digest.Sum(nil)) != meta[2] {
				t.Fatalf("tracked content changed %s/%s: %v", name, parts[1], copyErr)
			}
			count++
			total += n
		}
		t.Logf("verified %s: %d tracked blobs, %d bytes (all blob hashes match)", name, count, total)
	}
	var diskBytes int64
	if err := filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			diskBytes += info.Size()
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("prepared directory including Git objects: %d logical bytes; verification elapsed %s", diskBytes, time.Since(started))
	if reviewTestGit(t, source, "status", "--porcelain") != before || reviewTestGit(t, source, "rev-parse", "HEAD") != beforeHead {
		t.Fatal("source checkout was modified")
	}
}

func TestReviewCheckoutLargeTrackedDependenciesRemainBounded(t *testing.T) {
	repo := t.TempDir()
	reviewTestGit(t, repo, "init", "--bare")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	gitInput := func(input []byte, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
		cmd.Stdin = bytes.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	blob := gitInput(make([]byte, reviewTreeBlobLimit), "hash-object", "-w", "--stdin")
	oversized := gitInput(make([]byte, reviewTreeBlobLimit+1), "hash-object", "-w", "--stdin")
	// 33 files of 16 MiB is 528 MiB: above the former 512 MiB snapshot limit
	// that rejected real repositories, well under the current one.
	var entries strings.Builder
	for i := 0; i < 33; i++ {
		fmt.Fprintf(&entries, "100644 blob %s\tdependency%02d.bin\n", blob, i)
	}
	sha := gitInput([]byte(fmt.Sprintf("040000 tree %s\tvendor\n", gitInput([]byte(entries.String()), "mktree"))), "mktree")
	dest := filepath.Join(t.TempDir(), "export")
	if err := exportReviewTree(ctx, repo, sha, dest); err != nil {
		t.Fatalf("528 MiB tracked dependency tree rejected: %v", err)
	}
	files, err := os.ReadDir(filepath.Join(dest, "vendor"))
	if err != nil || len(files) != 33 {
		t.Fatalf("tracked dependencies omitted: %d %v", len(files), err)
	}
	for _, file := range files {
		info, err := file.Info()
		if err != nil || info.Size() != reviewTreeBlobLimit {
			t.Fatalf("tracked dependency truncated: %s %v", file.Name(), err)
		}
	}

	assets := gitInput([]byte(fmt.Sprintf("100644 blob %s\thuge.bin\n", oversized)), "mktree")
	sha = gitInput([]byte(fmt.Sprintf("040000 tree %s\tassets\n", assets)), "mktree")
	err = exportReviewTree(ctx, repo, sha, filepath.Join(t.TempDir(), "export"))
	want := fmt.Sprintf(`file "assets/huge.bin" at commit %.12s is larger than the 16 MiB per-file review limit`, sha)
	if reviewFailureReason(err) != want {
		t.Fatalf("oversized file reason = %q (err %v), want %q", reviewFailureReason(err), err, want)
	}

	// A pull request controls tracked filenames. Terminal escapes, C1 controls
	// and format characters in one must reach the diagnostic, the server
	// reason and the runner status line only as visible escapes.
	hostile := "a\x1b]0;owned\x07\x1b[31mred\u009b2J\u202ecod.bin"
	sha = gitInput([]byte(fmt.Sprintf("100644 blob %s\t%s\n", oversized, hostile)), "mktree")
	err = exportReviewTree(ctx, repo, sha, filepath.Join(t.TempDir(), "export"))
	reason := reviewFailureReason(err)
	want = fmt.Sprintf(`file "a\x1b]0;owned\a\x1b[31mred\u009b2J\u202ecod.bin" at commit %.12s is larger than the 16 MiB per-file review limit`, sha)
	if reason != want {
		t.Fatalf("hostile path reason = %q (err %v), want %q", reason, err, want)
	}
	status := reviewExecutionDiagnostic{Stage: "checkout", Category: "execution_failed", Reason: reason}.failure().Error()
	for _, r := range status {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			t.Fatalf("runner status line carries raw %U: %q", r, status)
		}
	}
}

// The snapshot limits are exact, and a violation names the commit and the
// limit as a reportable reason instead of failing the review silently.
func TestReviewCheckoutSnapshotLimitsAreExactAndReported(t *testing.T) {
	if reviewTreeByteLimit != 800<<20 || reviewTreeFileLimit != 25000 || reviewTreeBlobLimit != 16<<20 {
		t.Fatalf("snapshot limits = %d bytes, %d files, %d bytes per file", reviewTreeByteLimit, reviewTreeFileLimit, reviewTreeBlobLimit)
	}
	repo := t.TempDir()
	reviewTestGit(t, repo, "init", "--bare")
	ctx := context.Background()
	gitInput := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	blob := gitInput("0123456789", "hash-object", "-w", "--stdin")
	sha := gitInput(fmt.Sprintf("100644 blob %s\ta.txt\n100644 blob %s\tb.txt\n100644 blob %s\tc.txt\n", blob, blob, blob), "mktree")
	for _, tc := range []struct {
		name   string
		bytes  int64
		files  int
		reason string
	}{
		{"exact limits", 30, 3, ""},
		{"one byte over", 29, 3, fmt.Sprintf("the repository snapshot at commit %.12s is larger than the 0 MiB review limit", sha)},
		{"one file over", 30, 2, fmt.Sprintf("the repository snapshot at commit %.12s has 3 files, more than the 2-file review limit", sha)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "export")
			err := exportReviewTreeWithin(ctx, repo, sha, dest, tc.bytes, tc.files)
			if tc.reason == "" {
				if err != nil {
					t.Fatalf("tree within limits rejected: %v", err)
				}
				files, err := os.ReadDir(dest)
				if err != nil || len(files) != 3 {
					t.Fatalf("exported %d files (%v), want 3", len(files), err)
				}
				return
			}
			if got := reviewFailureReason(err); got != tc.reason {
				t.Fatalf("reason = %q (err %v), want %q", got, err, tc.reason)
			}
		})
	}
}

func TestReviewFetchRejectsOversizedHistoryBeforeExport(t *testing.T) {
	source, _ := reviewTestRepo(t)
	data := make([]byte, 128<<10)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(source, "deleted-history.bin")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	reviewTestGit(t, source, "add", ".")
	reviewTestGit(t, source, "commit", "-m", "historical large object")
	reviewTestGit(t, source, "rm", "deleted-history.bin")
	reviewTestGit(t, source, "commit", "-m", "small current snapshot")
	head := reviewTestGit(t, source, "rev-parse", "HEAD")
	objects := t.TempDir()
	reviewTestGit(t, objects, "init", "--bare")
	if err := fetchReviewObjects(context.Background(), objects, source, head, 64<<10); err == nil || !strings.Contains(err.Error(), "Git objects exceed") {
		t.Fatalf("unbounded historical objects acquired: %v", err)
	}
}
