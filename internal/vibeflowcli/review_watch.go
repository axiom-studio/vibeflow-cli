package vibeflowcli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

type reviewWatchOptions struct {
	Project          string
	ProjectID        int64
	Repository       string
	RepositoryLinkID int64
	GitProvider      string
	Provider         string
	Model            string
	Kind             string
	Name             string
	// SlotKind is "question" or "review" for one slot of a split listener,
	// "" for the single shared slot.
	SlotKind string
	// SlotLabel names this slot's tmux window while it listens (\"answer 1\").
	SlotLabel    string
	Once         bool
	PollInterval time.Duration
	Timeout      time.Duration
}

type reviewReceipt struct {
	JobID     string             `json:"job_id"`
	RequestID string             `json:"request_id"`
	ClaimKind string             `json:"claim_kind,omitempty"` // Sent with the claim when the slot names a kind.
	ClaimedAt int64              `json:"claimed_at,omitempty"` // Unix ms when the server handed over the job.
	Execution *reviewExecution   `json:"execution,omitempty"`
	Result    json.RawMessage    `json:"result,omitempty"`
	Failure   string             `json:"failure,omitempty"`
	Completed bool               `json:"completed"`
	Capacity  *reviewReservation `json:"capacity,omitempty"`
}

type reviewRunnerState struct {
	ID      string         `json:"id"`
	OwnerID int64          `json:"owner_id"`
	Cursor  string         `json:"cursor,omitempty"`
	Pending *reviewReceipt `json:"pending,omitempty"`
}

// Idle status for an approved runner whose server lacks repository routing.
const reviewLegacyRoutingNotice = "Repository-request routing requires a server upgrade; running with legacy review routing."

type reviewWatch struct {
	repositoryRequests bool // Registered with repository_review_v1 for this run.
	questions          bool // Registered with question_v1, with the server's consent.
	categories         bool // The server accepts a finding category (finding_category_v1).
	coverage           bool // The server accepts coverage and the incomplete outcome (coverage_v1).
	client             *Client
	cfg                *Config
	options            reviewWatchOptions
	root               string
	state              reviewRunnerState
	output             io.Writer
	providerReady      bool
	onReady            func()
	onStatus           func(string)
	harnessFatal       error // Set when the harness cannot run on this machine until the user acts.
	capacity           *reviewCapacity
	slot               *os.File
	tty                *reviewTerminal                       // Set when the harness runs interactively in this terminal.
	interrupted        bool                                  // The user closed the interactive harness before its result.
	stopBrowse         func()                                // Ends the idle key handling of tty.
	progress           *reviewAttemptProgress                // The running attempt's progress, in a console slot (#5598).
	tracing            atomic.Pointer[reviewAttemptProgress] // Where traced server calls go (#5602).
	lastClaim          atomic.Pointer[string]                // A claim traced before its attempt's reporter existed.
	suspectJobs        map[string]bool                       // Reviews in a row whose harness output looked like a login or access failure the status check did not confirm (#7697).
}

// veraBrowseHint tells the user how to reach the history pane from the listener.
const veraBrowseHint = "↑/↓ browse reviews · Enter opens a review · Ctrl-C stops Vera"

// browse turns the idle mode of a listener's terminal on or off: no echo, and
// browse keys go to the history pane beside it.
func (w *reviewWatch) browse(on bool) {
	if w.tty == nil {
		return
	}
	if w.stopBrowse != nil {
		w.stopBrowse()
		w.stopBrowse = nil
	}
	if on {
		pane := os.Getenv("TMUX_PANE")
		w.stopBrowse = w.tty.browse(func(input []byte) { forwardVeraKeys(execVeraTmux, pane, input) })
	}
}

// listening says the runner is idle again.
func (w *reviewWatch) listening() {
	w.nameWindow(w.options.SlotLabel)
	line := reviewListeningLine
	if !w.questions {
		line = reviewListeningNoQuestionsLine
	}
	fmt.Fprintln(w.output, line)
	if w.tty != nil {
		fmt.Fprintln(w.output, veraBrowseHint)
	}
}

// An interactive harness that exits sooner than this without a result could
// not start its review (a crash, or a login or trust screen answered no).
const reviewQuickExit = 15 * time.Second

// reviewWaitNotice is when a waiting interactive review points at the pane.
const reviewWaitNotice = 60 * time.Second

func reviewUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func saveReviewJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".review-write-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func reviewWatchCmd() *cobra.Command {
	o := reviewWatchOptions{Kind: "local", PollInterval: 5 * time.Second}
	var background, status, history, isolated bool
	var stop, managed, serverURL, detail string
	answerSlots, reviewSlots := -1, -1
	var dashboard bool
	cmd := &cobra.Command{Use: "review-watch", Short: "Run fresh PR reviews in disposable worktrees while this runner is online", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		// Flags parsed; runtime failures print their message, not the usage text.
		cmd.SilenceUsage, cmd.SilenceErrors = true, true // main prints the error once.
		if managed != "" {
			return runReviewBackground(cmd.Context(), managed)
		}
		if status {
			return reviewBackgroundStatusList(cmd.OutOrStdout())
		}
		if stop != "" {
			return stopReviewBackground(cmd.Context(), stop, cmd.OutOrStdout())
		}
		if background && (!cmd.Flags().Changed("repo") || !cmd.Flags().Changed("project") || !cmd.Flags().Changed("repository-link")) {
			return fmt.Errorf("background runners require explicit --repo, --project, and --repository-link")
		}
		path := flagConfigPath
		if path == "" {
			path = ConfigPath()
		}
		load := LoadConfig
		if background {
			load = loadReviewBackgroundConfig
		}
		cfg, err := load(path)
		if err != nil {
			return err
		}
		if background {
			if token := os.Getenv("VIBEFLOW_TOKEN"); token != "" && token != cfg.APIToken {
				return fmt.Errorf("background runner credentials must come from the selected config file")
			}
			if origin := os.Getenv("VIBEFLOW_URL"); origin != "" {
				cfg.ServerURL = origin
			}
		}
		if serverURL != "" {
			cfg.ServerURL = serverURL
		}
		if o.Provider == "" {
			o.Provider = cfg.DefaultProvider
		}
		if o.Project == "" {
			o.Project = cfg.DefaultProject
		}
		if o.Repository == "" {
			o.Repository, err = os.Getwd()
			if err != nil {
				return err
			}
		}
		o.Repository, err = filepath.Abs(o.Repository)
		if err != nil {
			return err
		}
		if o.Name == "" {
			o.Name, _ = os.Hostname()
		}
		if history || detail != "" {
			// The read-only list beside a Vera listener, or one review from
			// it; neither registers.
			o.ProjectID, err = strconv.ParseInt(o.Project, 10, 64)
			if err != nil || o.ProjectID <= 0 || o.RepositoryLinkID <= 0 || cfg.APIToken == "" {
				return fmt.Errorf("review history needs a numeric --project, --repository-link, and a connected config")
			}
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer cancel()
			if detail != "" {
				return runReviewDetail(ctx, cfg, o, detail)
			}
			return runReviewHistory(ctx, cfg, o)
		}
		if o.RepositoryLinkID <= 0 || o.Project == "" || (o.Kind != "local" && o.Kind != "shared") || (o.Timeout != 0 && (o.Timeout < time.Minute || o.Timeout > time.Hour)) {
			return fmt.Errorf("provide --project and --repository-link; timeout must be 0 or 1m to 1h")
		}
		// Heartbeats ride on each idle poll, so a long interval makes the server
		// mark this runner offline and route its work to shared runners.
		if o.PollInterval < time.Second || o.PollInterval > time.Minute {
			return fmt.Errorf("interval must be between 1s and 60s; the server treats a runner as offline after 2 minutes")
		}
		if !validReviewGitProvider(o.GitProvider) {
			return fmt.Errorf("review repository integration must be github, bitbucket, azure_devops or gitlab")
		}
		if strings.TrimSpace(o.Name) == "" || strings.ContainsAny(o.Name+o.Model, "\x00\r\n\t") || len(o.Name) > 100 || len(o.Model) > 200 {
			return fmt.Errorf("invalid runner name or model; runner names must be 1 to 100 bytes")
		}
		if _, _, err := reviewHarnessArgs(o.Provider, "", ""); err != nil {
			return err
		}
		if cfg.APIToken == "" {
			return fmt.Errorf("connect VibeFlow before starting a review runner")
		}
		if background && isolated {
			// The managed runner is another process that reloads config.yaml, so a
			// one-run flag would be silently dropped there (issue #6311).
			return fmt.Errorf("--isolated applies to a foreground run only; for a background runner set review_isolated: true in %s and start it again", path)
		}
		if err := chooseReviewIsolation(cfg, path, o.Provider, isolated, cmd.OutOrStdout()); err != nil {
			return err
		}
		if !background && os.Getenv("VIBEFLOW_TOKEN") != "" {
			// LoadConfig prefers the ambient token; name it, so a stale shell
			// export shows up as more than "HTTP 401".
			fmt.Fprintf(cmd.OutOrStdout(), "Using the VIBEFLOW_TOKEN environment variable instead of api_token in %s.\n", path)
		}
		client := NewClient(cfg.ServerURL, cfg.APIToken)
		o.ProjectID, err = strconv.ParseInt(o.Project, 10, 64)
		if err != nil {
			var projects []Project
			e := client.reviewRequest(cmd.Context(), "GET", "/projects", nil, &projects)
			if e != nil {
				return fmt.Errorf("could not load review projects")
			}
			o.ProjectID = 0
			for _, p := range projects {
				if p.Name == o.Project {
					if o.ProjectID != 0 {
						return fmt.Errorf("project name is ambiguous; use its numeric ID")
					}
					o.ProjectID = p.ID
				}
			}
		}
		if o.ProjectID <= 0 {
			return fmt.Errorf("review project not found")
		}
		if o.SlotKind != "" {
			// A console slot window is one slot; the config's slot counts
			// describe the console it belongs to, not this process.
			if answerSlots > 0 || reviewSlots > 0 {
				return fmt.Errorf("--slot-kind runs one slot; drop --answer-slots and --review-slots")
			}
			answerSlots, reviewSlots = 0, 0
		}
		if answerSlots < 0 && reviewSlots < 0 && (background || o.Once) {
			// Slots run in the foreground listener only; the configured
			// counts (one of each by default) do not apply to these modes.
			answerSlots, reviewSlots = 0, 0
		}
		if answerSlots < 0 {
			answerSlots = cfg.ReviewAnswerSlots
		}
		if reviewSlots < 0 {
			reviewSlots = cfg.ReviewReviewSlots
		}
		slotted := answerSlots > 0 || reviewSlots > 0
		if answerSlots > maxReviewSlots || reviewSlots > maxReviewSlots {
			return fmt.Errorf("--answer-slots and --review-slots must be 0 to %d", maxReviewSlots)
		}
		if dashboard {
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer cancel()
			// The slot windows start alongside; capacity is shared across them.
			if capacity, err := sharedReviewCapacity(RootDir(), cfg.ReviewConcurrency); err != nil {
				fmt.Fprintf(cmd.OutOrStdout(), "Could not check for a job the shared listener held: %v\n", err)
			} else {
				recoverSharedReceipt(ctx, client, cfg, o, capacity, cmd.OutOrStdout(), openReviewTerminal(cmd.OutOrStdout()))
			}
			return runVeraDashboard(ctx, cfg, o, max(answerSlots, 0), max(reviewSlots, 0), cmd.OutOrStdout())
		}
		if o.SlotKind != "" {
			// One slot of a Vera console, in its own tmux window: the ordinary
			// interactive listener, claiming only its kind.
			if (o.SlotKind != "question" && o.SlotKind != "review") || slotted || background || o.Once || o.SlotLabel == "" {
				return fmt.Errorf("--slot-kind must be question or review, with --slot-label, and without slot counts, --background or --once")
			}
		}
		if slotted && (background || o.Once) {
			return fmt.Errorf("answer and review slots run in the foreground listener only; drop --background or --once, or set both slot counts to 0")
		}
		if background {
			return startReviewBackground(cmd.Context(), cfg, path, o, cmd.OutOrStdout())
		}
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer cancel()
		// Every foreground listener on this machine and root, such as each Vera
		// tmux session, shares one review_concurrency limit.
		capacity, err := sharedReviewCapacity(RootDir(), cfg.ReviewConcurrency)
		if err != nil {
			return err
		}
		if slotted {
			return runReviewSlots(ctx, client, cfg, o, capacity, answerSlots, reviewSlots, cmd.OutOrStdout())
		}
		// A terminal (a Vera tmux pane) shows each harness's interactive UI.
		watch := &reviewWatch{client: client, cfg: cfg, options: o, output: cmd.OutOrStdout(), capacity: capacity, tty: openReviewTerminal(cmd.OutOrStdout())}
		return watch.run(ctx)
	}}
	cmd.Flags().StringVar(&o.Project, "project", "", "VibeFlow project name or ID")
	cmd.Flags().StringVar(&o.Repository, "repo", "", "Local checkout for the linked repository (default: current directory)")
	cmd.Flags().Int64Var(&o.RepositoryLinkID, "repository-link", 0, "VibeFlow repository link ID")
	cmd.Flags().StringVar(&o.GitProvider, "git-provider", "github", "Repository integration: github, bitbucket, azure_devops or gitlab")
	cmd.Flags().StringVar(&o.Provider, "provider", "", "Coding harness for Vera: "+strings.Join(reviewHarnessKeys, ", ")+" (default: configured provider); it runs with your normal login and full permissions in a disposable worktree")
	cmd.Flags().StringVar(&o.Model, "model", "", "Model selection; required for gateway reviews")
	cmd.Flags().StringVar(&o.Kind, "runner-kind", "local", "local or explicitly authorized shared runner")
	cmd.Flags().StringVar(&o.Name, "name", "", "Runner name (default: hostname)")
	cmd.Flags().DurationVar(&o.PollInterval, "interval", o.PollInterval, "Idle API polling interval, 1s to 60s; each poll also heartbeats the runner, no LLM runs while idle")
	cmd.Flags().DurationVar(&o.Timeout, "timeout", o.Timeout, "Shorten the attempt limit below the server's round deadline, 1m to 1h; 0 follows the server deadline, which it may extend for a large diff")
	cmd.Flags().BoolVar(&history, "history", false, "Show this repository's reviews as a scrollable read-only list (Vera's right-hand pane)")
	_ = cmd.Flags().MarkHidden("history")
	cmd.Flags().StringVar(&detail, "review-detail", "", "Show one review's recorded result and findings (opened from Vera's history pane)")
	_ = cmd.Flags().MarkHidden("review-detail")
	cmd.Flags().BoolVar(&o.Once, "once", false, "Check one page of available work and exit after at most one review")
	cmd.Flags().BoolVar(&isolated, "isolated", false, "Run Vera's Claude Code without your hooks, MCP servers, plugins and output style (default: review_isolated, else your own setup)")
	cmd.Flags().StringVar(&o.SlotKind, "slot-kind", "", "Internal: run one console slot that claims only questions or reviews")
	cmd.Flags().StringVar(&o.SlotLabel, "slot-label", "", "Internal: the console slot's tmux window name while idle")
	cmd.Flags().BoolVar(&dashboard, "dashboard", false, "Internal: show the Vera console dashboard for this repository's slots")
	_ = cmd.Flags().MarkHidden("slot-kind")
	_ = cmd.Flags().MarkHidden("slot-label")
	_ = cmd.Flags().MarkHidden("dashboard")
	cmd.Flags().IntVar(&answerSlots, "answer-slots", -1, fmt.Sprintf("Slots that only answer @vibeflow ask questions, 0 to %d (default: review_answer_slots, else 1)", maxReviewSlots))
	cmd.Flags().IntVar(&reviewSlots, "review-slots", -1, fmt.Sprintf("Slots that run reviews and, when idle, questions, 0 to %d (default: review_review_slots, else 1); both 0 keeps one shared slot", maxReviewSlots))
	cmd.Flags().BoolVar(&background, "background", false, "Run this explicit binding in the background independently of the TUI")
	cmd.Flags().BoolVar(&status, "status", false, "Show managed review runners in this root")
	cmd.Flags().StringVar(&stop, "stop", "", "Stop and disable a detached runner ID")
	cmd.Flags().StringVar(&managed, "managed-runner", "", "Internal managed runner binding ID")
	cmd.Flags().StringVar(&serverURL, "server-url", "", "VibeFlow server URL (pinned for background runners)")
	_ = cmd.Flags().MarkHidden("managed-runner")
	cmd.MarkFlagsMutuallyExclusive("background", "status", "stop", "managed-runner")
	return cmd
}

// newProgress reports a console slot's attempt progress; nil outside a slot,
// where nothing reads it.
func (w *reviewWatch) newProgress(p *reviewReceipt) *reviewAttemptProgress {
	if w.options.SlotLabel == "" {
		return nil
	}
	var run veraTmux
	pane := os.Getenv("TMUX_PANE")
	if pane != "" {
		run = execVeraTmux
	}
	r := newReviewAttemptProgress(run, pane, reviewProgressLogPath(w.client.baseURL, w.options), w.options.SlotLabel, veraJobWindowName(p), w.options.Provider, nil)
	r.jobID = p.JobID
	if p.Execution != nil {
		r.attempt = p.Execution.Attempt.ID
	}
	if w.cfg != nil {
		if path, err := exec.LookPath(w.cfg.Providers[w.options.Provider].Binary); err == nil {
			r.binary = path
		}
	}
	return r
}

func (w *reviewWatch) prefix() string {
	return fmt.Sprintf("/projects/%d/pr-review-runners/%s", w.options.ProjectID, w.state.ID)
}

// reportRepositorySize sends the head's measured size to the cloud, which
// answers from the organization's plan. A refusal stops the attempt with the
// cloud's reason, which the PR then shows. Only servers that ask for the
// report get it; one that still lacks the endpoint (404 or 405) does not
// limit by plan, so the review goes on.
func (w *reviewWatch) reportRepositorySize(ctx context.Context, p *reviewReceipt, headSHA string, bytes int64, files int) error {
	var answer struct {
		Allowed bool   `json:"allowed"`
		Reason  string `json:"reason"`
	}
	body := map[string]any{"head_sha": headSHA, "bytes": bytes, "files": files}
	err := w.client.reviewRequest(ctx, "POST", w.attemptPath(p)+"/repository-size", body, &answer)
	var status *reviewHTTPError
	if errors.As(err, &status) && (status.Status == http.StatusNotFound || status.Status == http.StatusMethodNotAllowed) {
		return nil
	}
	if err != nil {
		return err
	}
	if answer.Allowed {
		return nil
	}
	reason := strings.TrimSpace(answer.Reason)
	if reason == "" {
		reason = "this repository is larger than the organization's plan reviews"
	}
	return reviewReportable("%s", reason)
}

func (w *reviewWatch) attemptPath(p *reviewReceipt) string {
	return w.prefix() + "/jobs/" + url.PathEscape(p.JobID) + "/attempts/" + url.PathEscape(p.Execution.Attempt.ID)
}
func (w *reviewWatch) save() error {
	return saveReviewJSON(filepath.Join(w.root, "state.json"), &w.state)
}
func (w *reviewWatch) workDir(p *reviewReceipt) string {
	return filepath.Join(w.root, "work", p.RequestID)
}

func validReviewGitProvider(provider string) bool {
	switch provider {
	case "github", "bitbucket", "azure_devops", "gitlab":
		return true
	default:
		return false
	}
}

func reviewProviderSupportsRepositoryRequests(provider string) bool {
	switch provider {
	case "github", "azure_devops", "gitlab":
		return true
	default:
		return false
	}
}

func (w *reviewWatch) run(ctx context.Context) error {
	defer w.releaseCapacity()
	if w.options.SlotLabel != "" {
		// A console slot is the only runner in its process, so its client is
		// its own: trace its server calls into the running attempt's log.
		w.client.reviewTrace = func(method, path string, status int, took time.Duration, err error) {
			if p := w.tracing.Load(); p != nil {
				p.requestEvent(method, path, status, took, err)
				return
			}
			// The claim precedes the attempt it creates: keep it for that
			// attempt's log. Other calls without an attempt are idle polls.
			if bare, _, _ := strings.Cut(path, "?"); strings.HasSuffix(bare, "/claim") {
				line := reviewRequestEventLine(method, path, status, took, err) + " (claim at " + time.Now().Add(-took).Format("15:04:05.000") + ")"
				w.lastClaim.Store(&line)
			}
		}
	}
	identity := fmt.Sprintf("%s\n%d\n%d\n%s\n%s\n%s", w.client.baseURL, w.options.ProjectID, w.options.RepositoryLinkID, w.options.GitProvider, w.options.Kind, w.options.Name)
	digest := sha256.Sum256([]byte(identity))
	// The guard and provider both change cwd. Their private paths must keep
	// referring to the supervisor's root even when the user passed --root .
	var err error
	w.root, err = filepath.Abs(filepath.Join(RootDir(), "review-runners", hex.EncodeToString(digest[:16])))
	if err != nil {
		return fmt.Errorf("could not resolve the review runner directory")
	}
	if err := os.MkdirAll(filepath.Join(w.root, "work"), 0700); err != nil {
		return err
	}
	lock, err := lockReviewFile(filepath.Join(w.root, "runner.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	data, err := os.ReadFile(filepath.Join(w.root, "state.json"))
	if err == nil {
		if len(data) > 2<<20 || json.Unmarshal(data, &w.state) != nil {
			return fmt.Errorf("review runner receipt is invalid; preserve it for recovery")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if w.state.ID == "" {
		w.state.ID = reviewUUID()
		if err = w.save(); err != nil {
			return err
		}
	}
	var registered struct {
		ID               string `json:"id"`
		UserID           int64  `json:"user_id"`
		Provider         string `json:"provider"`
		RepositoryLinkID int64  `json:"repository_link_id"`
	}
	registration := map[string]any{"id": w.state.ID, "kind": w.options.Kind, "name": w.options.Name, "provider": w.options.GitProvider, "repository_link_id": w.options.RepositoryLinkID}
	repositoryRequests := false
	idleStatus := "" // Shown while healthy, so owned and detached runners surface it too.
	var discovery reviewStartupRepositoriesResponse
	err = w.client.reviewRequest(ctx, "GET", fmt.Sprintf("/projects/%d/pr-review-repositories", w.options.ProjectID), nil, &discovery)
	if err != nil && (reviewProviderSupportsRepositoryRequests(w.options.GitProvider) || w.options.SlotKind != "") {
		return reviewServerUpgradeHint(err)
	}
	// Without this, a runner started from the wrong clone goes online and
	// spends every claimed review's attempts failing at checkout.
	if err = reviewCheckoutMatchesLink(ctx, w.options.Repository, w.options.RepositoryLinkID, discovery.Repositories); err != nil {
		return err
	}
	if w.options.SlotKind != "" && !slices.Contains(discovery.SupportedRunnerCapabilities, reviewClaimKindCapability) {
		return fmt.Errorf("this VibeFlow server cannot route work to separate answer and review slots; upgrade the server or run without slots")
	}
	if reviewProviderSupportsRepositoryRequests(w.options.GitProvider) {
		if slices.Contains(discovery.SupportedRunnerCapabilities, "repository_review_v1") {
			repositoryRequests = true
		} else {
			idleStatus = reviewLegacyRoutingNotice
		}
	}
	// Commenter-written question text reaches the harness, so questions are
	// taken only with the server's consent: question_v1, or claim_kind_v1,
	// which a server offers only once it routes question claims (issue #5737).
	w.questions = slices.Contains(discovery.SupportedRunnerCapabilities, reviewQuestionCapability) || slices.Contains(discovery.SupportedRunnerCapabilities, reviewClaimKindCapability)
	w.categories = slices.Contains(discovery.SupportedRunnerCapabilities, reviewFindingCategoryCapability)
	w.coverage = slices.Contains(discovery.SupportedRunnerCapabilities, reviewCoverageCapability)
	capabilities := []string{}
	if repositoryRequests {
		capabilities = append(capabilities, "repository_review_v1")
	}
	if w.questions {
		capabilities = append(capabilities, reviewQuestionCapability)
	}
	// The server offers reviews only to a runner that reports coverage.
	if w.coverage {
		capabilities = append(capabilities, reviewCoverageCapability)
	}
	registration["capabilities"] = capabilities
	if err = w.client.reviewRequest(ctx, "POST", fmt.Sprintf("/projects/%d/pr-review-runners", w.options.ProjectID), registration, &registered); err != nil {
		return reviewServerUpgradeHint(err)
	}
	if registered.ID != w.state.ID || registered.UserID <= 0 || (w.state.OwnerID != 0 && w.state.OwnerID != registered.UserID) {
		return fmt.Errorf("review runner owner changed; use a separate runner name")
	}
	if registered.Provider != w.options.GitProvider || registered.RepositoryLinkID != w.options.RepositoryLinkID {
		return fmt.Errorf("review runner repository scope was not confirmed; upgrade the server and re-register this runner")
	}
	w.state.OwnerID = registered.UserID
	if err = w.save(); err != nil {
		return err
	}
	if repositoryRequests {
		w.repositoryRequests = true
		fmt.Fprintln(w.output, "Repository requests enabled: anyone who comments @vibeflow review on this linked repository can request a review from this runner.")
	}
	if w.questions {
		fmt.Fprintln(w.output, "Questions enabled: collaborators who comment @vibeflow ask on a pull request of this linked repository get answers from this runner, which reads their question text.")
	}
	defer func() {
		if w.state.Pending == nil {
			stopCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			w.client.reviewRequest(stopCtx, "DELETE", w.prefix(), nil, nil)
		}
	}()
	stopHint := "Ctrl-C stops it."
	if w.tty != nil {
		stopHint = "Ctrl-C stops it while listening; during a review Ctrl-C goes to the harness, and Vera then offers to stop."
	}
	setup := "personal setup"
	if reviewIsolated(w.cfg) {
		setup = "isolated"
	}
	fmt.Fprintf(w.output, "Review runner %s is online (%s, %s, %s). %s\n", w.options.Name, w.options.Kind, w.options.Provider, setup, stopHint)
	w.listening()
	w.browse(true)
	defer w.browse(false)
	// An interrupted attempt always fails or replays its saved result. It never
	// resumes the old model conversation or launches a second child for it.
	if w.state.Pending != nil {
		if w.state.Pending.Execution != nil && len(w.state.Pending.Result) == 0 && w.state.Pending.Failure == "" {
			w.state.Pending.Failure = "Review supervisor stopped before saving a result"
			if err = w.save(); err != nil {
				return err
			}
		}
	}
	backoff := w.options.PollInterval
	var unavailableSince time.Time // One line when an outage starts and one when it ends.
	status := idleStatus
	if status != "" {
		if w.onStatus != nil {
			w.onStatus(status)
		}
		fmt.Fprintln(w.output, status)
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		err = w.poll(ctx)
		if ctx.Err() != nil {
			return nil
		}
		nextStatus := status
		if err == nil {
			nextStatus = idleStatus
		}
		if errors.Is(err, errReviewCleanupUnverified) {
			nextStatus = err.Error() // Locally constructed private marker path only.
		} else {
			var response *reviewHTTPError
			if w.state.Pending != nil && errors.As(err, &response) && (response.Status == 401 || response.Status == 403) {
				nextStatus = fmt.Sprintf("Review result pending authorization (HTTP %d)", response.Status)
			}
		}
		// A heartbeat failure must not hide unresolved provider cleanup.
		cleanupErr := w.providerCleanupPending(w.state.Pending)
		quarantined := errors.Is(cleanupErr, errReviewCleanupUnverified)
		if quarantined {
			nextStatus = cleanupErr.Error()
		}
		if status != nextStatus {
			status = nextStatus
			if w.onStatus != nil {
				w.onStatus(status)
			}
			if status != "" {
				fmt.Fprintln(w.output, status)
			}
		}
		if err != nil {
			var response *reviewHTTPError
			retry := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errReviewConnection) || errors.Is(err, errReviewCleanupUnverified) || (errors.As(err, &response) && (response.Status >= 500 || response.Status == 429 || ((w.state.Pending != nil || quarantined) && (response.Status == 401 || response.Status == 403))))
			if w.options.Once || !retry {
				return err
			}
			if unavailableSince.IsZero() {
				unavailableSince = time.Now()
				fmt.Fprintln(w.output, reviewClock()+" Review API unavailable; retrying with backoff up to 1m. The pending receipt is safe.")
			}
		} else {
			if !unavailableSince.IsZero() {
				fmt.Fprintf(w.output, "%s Review API reachable again after %s.\n", reviewClock(), time.Since(unavailableSince).Round(time.Second))
				unavailableSince = time.Time{}
			}
			backoff = w.options.PollInterval
			if w.options.Once {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if err != nil && backoff < time.Minute {
			backoff *= 2
			if backoff > time.Minute {
				backoff = time.Minute
			}
		}
	}
}

// chooseReviewIsolation settles whether Vera runs isolated: --isolated wins
// for this run; otherwise the saved review_isolated; otherwise the personal
// setup, the documented default (issue #6195). It never reads stdin: an
// unanswered question before registration kept a Vera pane's runner off the
// server, invisible in the UI. With nothing saved it says how to choose and
// saves nothing, so config.yaml holds only choices the developer made.
func chooseReviewIsolation(cfg *Config, path, provider string, flag bool, out io.Writer) error {
	if flag {
		if provider != "claude" {
			return fmt.Errorf("--isolated is supported for the claude harness only")
		}
		on := true
		cfg.ReviewIsolated = &on
		return nil
	}
	if cfg.ReviewIsolated == nil && provider == "claude" {
		fmt.Fprintf(out, "Vera uses your personal Claude Code setup (hooks, plugins, output style) by default. To run isolated, pass --isolated or set review_isolated: true in %s; review_isolated: false keeps the default and hides this line.\n", path)
	}
	return nil
}

// reviewServerUpgradeHint explains a 404 from the runner endpoints: the
// server predates PR review runners, which no retry or flag can fix.
func reviewServerUpgradeHint(err error) error {
	var response *reviewHTTPError
	if errors.As(err, &response) && response.Status == http.StatusNotFound {
		return fmt.Errorf("this VibeFlow server does not support PR review runners (HTTP 404); upgrade the VibeFlow backend")
	}
	return err
}

func (w *reviewWatch) poll(ctx context.Context) error {
	// Recovery needs only server authorization, even if the provider was removed
	// or logged out after a completed result was saved.
	pending := w.state.Pending
	cleanupErr := w.providerCleanupPending(pending)
	needsProvider := cleanupErr == nil && (pending == nil || (pending.Execution == nil && len(pending.Result) == 0 && pending.Failure == ""))
	if needsProvider && !w.providerReady {
		if err := preflightReviewProvider(ctx, w.cfg, w.options.Provider, w.options.Model); err != nil {
			return err
		}
		// Headless, a logged-out harness fails fast with a classified message;
		// interactively it would wait on a login screen until the deadline.
		if w.tty != nil {
			if err := checkReviewHarnessLogin(ctx, w.cfg, w.options.Provider); err != nil {
				return err
			}
		}
		w.providerReady = true
	}

	if err := w.client.reviewRequest(ctx, "POST", w.prefix()+"/heartbeat", struct{}{}, nil); err != nil {
		return err
	}
	admitted := true
	admissionErr := cleanupErr
	if admissionErr == nil && w.state.Pending != nil {
		admitted, admissionErr = w.acquireCapacity()
	}
	if w.onReady != nil {
		w.onReady()
		w.onReady = nil
	}
	if admissionErr != nil {
		return admissionErr
	}
	if !admitted {
		return nil
	}
	if w.state.Pending == nil {
		var page struct {
			Reviews []reviewJob `json:"reviews"`
			Next    string      `json:"next_after_id"`
		}
		path := w.prefix() + "/work?limit=100&after_id=" + url.QueryEscape(w.state.Cursor)
		if err := w.client.reviewRequest(ctx, "GET", path, nil, &page); err != nil {
			return err
		}
		if page.Next != "" && page.Next <= w.state.Cursor {
			return fmt.Errorf("review work cursor did not advance")
		}
		if job, kind, ok := reviewSlotPick(w.options, page.Reviews); ok {
			w.state.Pending = &reviewReceipt{JobID: job.ID, RequestID: reviewUUID(), ClaimKind: kind}
			acquired, err := w.acquireCapacity()
			if err != nil || !acquired {
				w.state.Pending = nil
				return err
			}
		}
		w.state.Cursor = page.Next
		if err := w.save(); err != nil {
			return err
		}
	}
	return w.advance(ctx, true)
}

func (w *reviewWatch) advance(ctx context.Context, fresh bool) error {
	defer w.tracing.Store(nil) // idle polls are not part of any attempt's event log
	p := w.state.Pending
	if p == nil {
		return nil
	}
	if p.Completed {
		return w.finishReceipt(p)
	}
	if p.Execution == nil {
		var execution reviewExecution
		claim := map[string]string{"request_id": p.RequestID}
		if p.ClaimKind != "" {
			claim["kind"] = p.ClaimKind
		}
		err := w.client.reviewRequest(ctx, "POST", w.prefix()+"/jobs/"+url.PathEscape(p.JobID)+"/claim", claim, &execution)
		if err != nil {
			if reviewPermanent(err) {
				p.Completed = true
				return w.finishReceipt(p)
			}
			return err
		}
		if execution.Attempt.ID == "" {
			p.Completed = true
			return w.finishReceipt(p)
		}
		if execution.Version != 2 || execution.Review.ID != p.JobID || execution.Attempt.Round.JobID != p.JobID || execution.Attempt.RunnerID != w.state.ID || execution.Prompt == "" || execution.Review.RepositoryLinkID != w.options.RepositoryLinkID || execution.Review.Provider != w.options.GitProvider {
			return fmt.Errorf("review execution identity or version is invalid")
		}
		switch execution.Kind {
		case "":
			if execution.Attempt.Round.HeadSHA != execution.Review.HeadSHA || execution.Attempt.Round.BaseSHA != execution.Review.BaseSHA {
				return fmt.Errorf("review execution identity or version is invalid")
			}
		case "question":
			// The answer is about the reviewed revision in the attempt's round,
			// which the PR may have moved past; the question must name the same one.
			q := execution.Question
			if q == nil || strings.TrimSpace(q.Question) == "" || q.HeadSHA != execution.Attempt.Round.HeadSHA || q.BaseSHA != execution.Attempt.Round.BaseSHA {
				return fmt.Errorf("question execution is missing its question or names another revision")
			}
		default:
			return fmt.Errorf("review execution kind %q is not supported by this runner", execution.Kind)
		}
		p.Execution = &execution
		p.ClaimedAt = time.Now().UnixMilli()
		if err = w.save(); err != nil {
			return err
		}
		// A recovered lost claim response has not started a child, so running it
		// is safe. A persisted claimed attempt takes the failure branch above.
		fresh = true
	}
	if len(p.Result) == 0 && p.Failure == "" && fresh {
		claimed := "Claimed " + reviewPRLabel(p.Execution.Review)
		if p.Execution.isQuestion() {
			claimed = "Claimed a question on " + reviewPRLabel(p.Execution.Review)
		}
		fmt.Fprintf(w.output, "\n%s %s at %.12s; starting a fresh Vera with %s.\n", reviewClock(), claimed, p.Execution.Attempt.Round.HeadSHA, w.options.Provider)
		w.nameWindow(veraJobWindowName(p))
		w.progress = w.newProgress(p)
		if claim := w.lastClaim.Swap(nil); claim != nil && w.progress != nil {
			w.progress.claim = *claim
		}
		w.tracing.Store(w.progress)
		w.progress.appendLog(reviewClock() + " " + w.options.SlotLabel + " · " + claimed)
		result, err := w.execute(ctx, p)
		if err != nil {
			p.Failure = err.Error()
		} else {
			p.Result = result
			w.suspectJobs = nil // a review that worked clears the suspicion
		}
		w.progress.finish(strings.TrimPrefix(reviewOutcomeLine(p), "Result: "))
		w.progress = nil // tracing stays on until advance returns: the result post is logged too
		if err = w.save(); err != nil {
			return err
		}
		fmt.Fprintln(w.output, reviewClock()+" "+reviewOutcomeLine(p))
	}
	// Cleanup precedes network publication, and the exact submission remains
	// durable even if a successful server response is lost.
	if err := w.cleanup(p); err != nil {
		return err
	}
	fmt.Fprintln(w.output, "Review worktree removed.")
	submitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var err error
	if len(p.Result) > 0 && p.Failure == "" {
		err = w.client.reviewRequest(submitCtx, "POST", w.attemptPath(p)+"/result", p.Result, nil)
		var response *reviewHTTPError
		if errors.As(err, &response) && response.Status == 400 {
			p.Failure = "Structured review result was rejected by the server"
			if saveErr := w.save(); saveErr != nil {
				return saveErr
			}
			err = w.client.reviewRequest(submitCtx, "POST", w.attemptPath(p)+"/fail", map[string]string{"reason": p.Failure}, nil)
		}
	} else {
		err = w.client.reviewRequest(submitCtx, "POST", w.attemptPath(p)+"/fail", map[string]string{"reason": p.Failure}, nil)
	}
	var response *reviewHTTPError
	if err != nil && !(errors.As(err, &response) && (response.Status == 404 || response.Status == 409)) {
		return err
	}
	if err != nil {
		fmt.Fprintln(w.output, "Review attempt is no longer accepted; its receipt was retained.")
	} else if p.Failure != "" {
		fmt.Fprintln(w.output, "Failure reported to VibeFlow.")
	} else if p.Execution.isQuestion() {
		fmt.Fprintln(w.output, "Answer sent to VibeFlow; the server posts the reply on the PR.")
	} else {
		fmt.Fprintln(w.output, "Result sent to VibeFlow; the server handles tickets and PR publication.")
	}
	p.Completed = true
	if err := w.finishReceipt(p); err != nil {
		return err
	}
	// Retrying would fail the same way and spend the review's attempts.
	if fatal := w.harnessFatal; fatal != nil {
		w.harnessFatal = nil
		return fatal
	}
	if ctx.Err() != nil {
		return nil // Stopping: no longer listening.
	}
	if w.interrupted {
		w.interrupted = false
		fmt.Fprintln(w.output, "Review interrupted. Press Ctrl-C again within 5 s to stop Vera, or wait to resume listening.")
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(5 * time.Second):
		}
	}
	w.listening()
	return nil
}

// reviewDeadline ends a context at an attempt deadline the server may move
// later during the attempt, which context.WithDeadline cannot do. A cap, when
// set, is the --timeout bound no extension passes.
type reviewDeadline struct {
	mu      sync.Mutex
	at, cap time.Time
	timer   *time.Timer
	cancel  context.CancelCauseFunc
	moved   chan struct{} // One pending signal that at changed.
}

func newReviewDeadline(parent context.Context, at, cap time.Time) (context.Context, *reviewDeadline) {
	ctx, cancel := context.WithCancelCause(parent)
	d := &reviewDeadline{at: at, cap: cap, cancel: cancel, moved: make(chan struct{}, 1)}
	d.timer = time.AfterFunc(time.Until(at), func() { cancel(context.DeadlineExceeded) })
	return ctx, d
}

// extend moves the deadline to at when that is later and not yet passed.
func (d *reviewDeadline) extend(at time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.cap.IsZero() && at.After(d.cap) {
		at = d.cap
	}
	if !at.After(d.at) || !d.timer.Stop() {
		return false
	}
	d.at = at
	d.timer.Reset(time.Until(at))
	select {
	case d.moved <- struct{}{}:
	default:
	}
	return true
}

func (d *reviewDeadline) time() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.at
}

func (d *reviewDeadline) stop() {
	d.timer.Stop()
	d.cancel(nil)
}

func reviewPermanent(err error) bool {
	var e *reviewHTTPError
	return errors.As(err, &e) && (e.Status == 400 || e.Status == 401 || e.Status == 403 || e.Status == 404 || e.Status == 409)
}

func (w *reviewWatch) finishReceipt(p *reviewReceipt) error {
	// Keep one acknowledged receipt; pending submissions are never evicted.
	kept := *p
	kept.Execution = withoutReviewMCPToken(p.Execution) // Spent with its attempt.
	if err := saveReviewJSON(filepath.Join(w.root, "last-receipt.json"), &kept); err != nil {
		return err
	}
	w.state.Pending = nil
	if err := w.save(); err != nil {
		w.state.Pending = p
		return err
	}
	w.releaseCapacity()
	return nil
}

func (w *reviewWatch) cleanup(p *reviewReceipt) error {
	if len(p.RequestID) != 36 || strings.ContainsAny(p.RequestID, "/\\.") {
		return fmt.Errorf("unsafe review receipt directory")
	}
	dir := w.workDir(p)
	if err := w.providerCleanupPending(p); err != nil {
		return err
	}
	if w.tty != nil {
		// Before the directory goes, while its real path still resolves.
		_ = forgetReviewTrust(w.options.Provider, reviewProviderEnv(w.cfg, w.options.Provider), dir)
	}
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil
	}
	// The child guard holds this lock until every provider process has stopped.
	deadline := time.Now().Add(8 * time.Second)
	for {
		lock, err := w.lockReviewCleanup(filepath.Join(dir, "child.lock"), p)
		if err == nil {
			defer lock.Close()
			return removeReviewDir(dir)
		}
		if !errors.Is(err, errReviewLockBusy) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("prior review child is still shutting down; restart the watcher to retry cleanup")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (w *reviewWatch) execute(parent context.Context, p *reviewReceipt) (_ json.RawMessage, failureErr error) {
	started := time.Now()
	stageStarted := started
	diagnostic := reviewExecutionDiagnostic{Version: 1, AttemptID: p.Execution.Attempt.ID, Provider: w.options.Provider, Stage: "brief"}
	setStage := func(stage string) {
		diagnostic.Stage = stage
		stageStarted = time.Now()
		w.progress.setStage(stage)
	}
	deadline, limit := time.UnixMilli(p.Execution.Attempt.Round.DeadlineAt), "server deadline"
	var localCap time.Time
	if w.options.Timeout > 0 {
		localCap = started.Add(w.options.Timeout)
		if localCap.Before(deadline) {
			deadline, limit = localCap, "--timeout"
		}
	}
	if w.output != nil {
		fmt.Fprintf(w.output, "Attempt limit: %s (%s)\n", time.Until(deadline).Round(time.Second), limit)
	}
	deadlineCtx, attemptDeadline := newReviewDeadline(parent, deadline, localCap)
	defer attemptDeadline.stop()
	if w.progress != nil {
		w.progress.deadline = attemptDeadline.time
		w.progress.start()
	}
	ctx, cancel := context.WithCancelCause(deadlineCtx)
	defer cancel(nil)
	var progress atomic.Uint32
	var changedLines int // Written before the checkout milestone, read after it.
	progressSignal := make(chan struct{}, 1)
	markProgress := func(bit uint32) {
		for {
			old := progress.Load()
			if old&bit != 0 || !progress.CompareAndSwap(old, old|bit) {
				if old&bit != 0 {
					return
				}
				continue
			}
			select {
			case progressSignal <- struct{}{}:
			default:
			}
			return
		}
	}
	// This loop cancels the child at the last acknowledged lease expiry, even
	// when renewal fails because the network is offline.
	renewDone := make(chan struct{})
	defer func() { cancel(nil); <-renewDone }()
	go func() {
		defer close(renewDone)
		expiry := time.UnixMilli(p.Execution.Attempt.LeaseExpiresAt)
		w.progress.leaseExpires(expiry)
		sendChangedLines := true // Cleared for this attempt once the server rejects the field.
		for {
			// Renew every 10 seconds, and halfway through a shorter lease:
			// waiting all of it would renew at the moment it expires (#6305).
			delay := 10 * time.Second
			if left := time.Until(expiry); left < 2*delay {
				delay = left / 2
			}
			if delay <= 0 {
				cancel(errReviewLeaseExpired)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			case <-progressSignal:
			}
			callCtx, stop := context.WithDeadline(ctx, expiry)
			var renewed reviewExecution
			milestones := progress.Load()
			renew := func(lines int) error {
				return w.client.reviewRequest(callCtx, "POST", w.attemptPath(p)+"/renew", reviewRenewBody(*p.Execution, milestones&1 != 0, milestones&2 != 0, lines), &renewed)
			}
			err := w.client.reviewRequest(callCtx, "POST", w.prefix()+"/heartbeat", struct{}{}, nil)
			if err == nil {
				lines := 0
				if sendChangedLines && milestones&1 != 0 {
					lines = changedLines // Published by markProgress(1), loaded above.
				}
				err = renew(lines)
				var response *reviewHTTPError
				if lines != 0 && milestones&1 != 0 && errors.As(err, &response) && response.Status == 400 {
					// A server without axiomcloud #173 refuses the unknown field
					// (DisallowUnknownFields); keep the lease without it.
					sendChangedLines = false
					if w.output != nil {
						fmt.Fprintln(w.output, "Server ignores changed_lines; the round keeps its default deadline")
					}
					err = renew(0)
				}
			}
			stop()
			if err != nil {
				if reviewPermanent(err) {
					cancel(errReviewLeaseRejected)
					return
				}
				if !time.Now().Before(expiry) {
					cancel(errReviewLeaseExpired)
					return
				}
				continue
			}
			if renewed.Attempt.ID != p.Execution.Attempt.ID || renewed.Attempt.Round.ID != p.Execution.Attempt.Round.ID {
				cancel(errReviewLeaseIdentity)
				return
			}
			expiry = time.UnixMilli(renewed.Attempt.LeaseExpiresAt)
			w.progress.leaseRenewed(time.Now(), expiry)
			// The server may lengthen the round once it knows the diff size.
			attemptDeadline.extend(time.UnixMilli(renewed.Attempt.Round.DeadlineAt))
		}
	}()
	// Capture the cause before our cleanup defers cancel the execution context.
	// Raw errors and child output are deliberately never persisted or relayed.
	defer func() {
		if failureErr == nil {
			return
		}
		if category := reviewCancellationCategory(ctx); category != "" {
			diagnostic.Category = category
		} else if diagnostic.Category == "" {
			diagnostic.Category = "execution_failed"
			var response *reviewHTTPError
			if errors.As(failureErr, &response) {
				diagnostic.Category = "review_api_error"
				diagnostic.APIErrorStatus = response.Status
			} else if errors.Is(failureErr, errReviewConnection) {
				diagnostic.Category = "review_api_unavailable"
			}
		}
		diagnostic.Reason = reviewFailureReason(failureErr) // Never a raw error: it can name local paths.
		diagnostic.DurationMS = time.Since(started).Milliseconds()
		diagnostic.StageDurationMS = time.Since(stageStarted).Milliseconds()
		diagnostic.RecordedAt = time.Now().UnixMilli()
		w.progress.setFailure(diagnostic)
		path := filepath.Join(w.root, "last-provider-diagnostic.json")
		if err := saveReviewJSON(path, diagnostic); err != nil {
			failureErr = fmt.Errorf("review failed at %s (%s); private diagnostic could not be saved", diagnostic.Stage, diagnostic.Category)
			return
		}
		if w.output != nil { // Local only; the failure reason sent to VibeFlow carries no paths.
			fmt.Fprintf(w.output, "Diagnostic saved to %s\n", path)
		}
		failureErr = diagnostic.failure()
	}()
	// A draft pull request is not ready for review: stop before any checkout
	// or harness instead of spending the attempt (#5603).
	if p.Execution.Review.Draft {
		diagnostic.Category = "pull_request_draft"
		return nil, reviewReportable("the pull request is a draft; mark it ready for review, then request the review again")
	}
	root := w.workDir(p)
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	var brief reviewBrief
	if err := w.client.reviewRequest(ctx, "GET", w.attemptPath(p)+"/brief", nil, &brief); err != nil {
		return nil, err
	}
	if brief.RoundID != p.Execution.Attempt.Round.ID {
		return nil, fmt.Errorf("review brief belongs to another round")
	}
	var content map[string]json.RawMessage
	if json.Unmarshal(brief.Content, &content) != nil {
		return nil, fmt.Errorf("invalid review brief")
	}
	var canonical any
	decoder := json.NewDecoder(bytes.NewReader(brief.Content))
	decoder.UseNumber()
	if err := decoder.Decode(&canonical); err != nil {
		return nil, err
	}
	encoded, _ := json.Marshal(canonical)
	digest := sha256.Sum256(encoded)
	if brief.Digest != hex.EncodeToString(digest[:]) {
		return nil, fmt.Errorf("review brief digest does not match its content")
	}
	setStage("checkout")
	var proxy []reviewGitProxy
	if p.Execution.Review.Provider == "azure_devops" {
		// Azure credentials stay on the server; fetch through this attempt's
		// proxy with the CLI's VibeFlow API token, which the proxy re-authorizes
		// against the live attempt on every request.
		proxy = append(proxy, reviewGitProxy{URL: strings.TrimRight(w.client.baseURL, "/") + "/rest/v1/vibeflow" + w.attemptPath(p) + "/git", Token: w.client.token})
	}
	if !p.Execution.isQuestion() && p.Execution.RepositorySizeCheck {
		p.Execution.checkRepositorySize = func(ctx context.Context, headSHA string, bytes int64, files int) error {
			return w.reportRepositorySize(ctx, p, headSHA, bytes, files)
		}
	}
	if err := prepareReviewCheckout(ctx, w.options.Repository, root, p.Execution, proxy...); err != nil {
		return nil, err
	}
	fmt.Fprintf(w.output, "Review worktree ready: %s\n", filepath.Join(root, "input", "head"))
	if diff, err := os.ReadFile(filepath.Join(root, "input", "review.diff")); err == nil {
		changedLines = reviewChangedLines(diff)
	}
	markProgress(1)
	if err := os.WriteFile(filepath.Join(root, "input", "brief.json"), brief.Content, 0600); err != nil {
		return nil, err
	}
	if p.Execution.isQuestion() {
		// The question is data for the task, kept beside the brief, never in the prompt.
		if err := saveReviewJSON(filepath.Join(root, "input", "question.json"), p.Execution.Question); err != nil {
			return nil, err
		}
	} else if reviewPullRequestPresent(p.Execution.PullRequest) {
		// Like the question, the pull request's own text stays out of the prompt.
		if err := os.WriteFile(filepath.Join(root, "input", "pr.json"), p.Execution.PullRequest, 0600); err != nil {
			return nil, err
		}
	}
	if !p.Execution.isQuestion() {
		// Best effort: a review without this context still runs.
		input := filepath.Join(root, "input")
		if err := writeReviewRules(input); err != nil {
			fmt.Fprintln(w.output, "Could not read the target branch's .vibeflow/review-rules.md; reviewing without repository rules.")
		}
		if err := writeReviewCallers(ctx, input); err != nil {
			fmt.Fprintln(w.output, "Could not list the changed symbols' callers; reviewing without them.")
		}
	}
	var findings []json.RawMessage
	setStage("findings")
	json.Unmarshal(content["findings"], &findings)
	var after string
	json.Unmarshal(content["findings_after_id"], &after)
	for pages := 0; after != ""; pages++ {
		if pages >= 20 {
			return nil, fmt.Errorf("prior findings exceed this review's bounded capacity")
		}
		var page struct {
			Findings []json.RawMessage `json:"findings"`
			Next     string            `json:"next_after_id"`
		}
		if err := w.client.reviewRequest(ctx, "GET", w.attemptPath(p)+"/findings?limit=100&after_id="+url.QueryEscape(after), nil, &page); err != nil {
			return nil, err
		}
		if page.Next != "" && page.Next <= after {
			return nil, fmt.Errorf("review findings cursor did not advance")
		}
		findings = append(findings, page.Findings...)
		after = page.Next
	}
	var findingBytes int
	for _, finding := range findings {
		findingBytes += len(finding)
	}
	if findingBytes > 2<<20 {
		return nil, fmt.Errorf("prior finding evidence exceeds the 2 MiB review input limit")
	}
	if err := saveReviewJSON(filepath.Join(root, "input", "prior-findings.json"), findings); err != nil {
		return nil, err
	}
	setStage("provider_setup")
	relayURL, relayToken := "", ""
	if w.cfg.LLMGatewayEnabled && w.options.Provider == "claude" {
		var closeRelay func()
		var err error
		relayURL, relayToken, closeRelay, err = startReviewRelay(ctx, w.client, w.options.Provider, w.options.Model)
		if err != nil {
			return nil, err
		}
		defer closeRelay()
	}
	p.Execution.budgetDeadline = attemptDeadline.time()
	spec, err := prepareReviewProvider(ctx, w.cfg, w.options.Provider, w.options.Model, root, p.Execution, &brief, relayURL, relayToken)
	if err != nil {
		return nil, err
	}
	spec.DeadlineAt = attemptDeadline.time().UnixMilli()
	interactive := w.tty != nil
	if interactive {
		if err = makeReviewSpecInteractive(spec, w.cfg, w.options.Provider, w.options.Model, root, p.Execution.isQuestion()); err != nil {
			return nil, err
		}
	}
	var extra []*os.File // The guard's descriptors from 3 on.
	if w.slot != nil {
		extra = append(extra, w.slot)
		spec.CapacityFD = 3
		spec.Cleanup = &reviewProviderCleanup{Reservation: *p.Capacity, RequestID: p.RequestID, JobID: p.JobID, AttemptID: p.Execution.Attempt.ID}
	}
	if interactive {
		spec.TerminalFD = 3 + len(extra)
		extra = append(extra, w.tty.files[:]...)
	}
	if err = saveReviewJSON(filepath.Join(root, "child.json"), spec); err != nil {
		return nil, err
	}
	if p.Execution.isQuestion() {
		// Answers are read-only: after every setup step that writes into the
		// worktree, the checked-out files lose write permission. Git's own
		// metadata stays writable so read commands keep working; result files
		// live outside these trees.
		if err := makeReviewTreesReadOnly(filepath.Join(root, "input")); err != nil {
			return nil, err
		}
	}
	executable, err := cliExecutable()
	if err != nil {
		return nil, err
	}
	guard := exec.Command(executable, "review-child", filepath.Join(root, "child.json"))
	guard.ExtraFiles = extra
	setStage("child_guard")
	guard.WaitDelay = 250 * time.Millisecond
	guard.Env = []string{"PATH=" + os.Getenv("PATH")}
	guard.Dir = root
	// Headless harness output is counted and only its tail is kept, in memory,
	// to name failures the user must fix (login, trust); it is never relayed
	// or sent to the server. An interactive harness owns the terminal instead.
	stdout, stderr := reviewByteCounter{limit: 8 << 20}, reviewByteCounter{limit: 64 << 10}
	guard.Stdout = &stdout
	guard.Stderr = &stderr
	if interactive {
		fmt.Fprintf(w.output, "Starting %s in this pane; Vera closes it once the review result is written.\n", w.options.Provider)
		// The harness gets the terminal as it was, and Vera's idle mode back
		// once the harness is gone.
		w.browse(false)
		defer w.browse(true)
		w.tty.save()
	} else {
		fmt.Fprintf(w.output, "Running %s headless; its output is not shown.\n", w.options.Provider)
	}
	pipe, err := guard.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err = guard.Start(); err != nil {
		pipe.Close()
		return nil, fmt.Errorf("could not start review child guard")
	}
	// EOF on this pipe is an independent parent-death signal. The guard owns
	// termination even when this supervisor is killed without running defers.
	if _, err = pipe.Write([]byte{'R'}); err != nil {
		pipe.Close()
		guard.Wait()
		if interactive {
			w.tty.reclaim(false)
		}
		return nil, fmt.Errorf("review child guard failed")
	}
	// Each later deadline follows on the same pipe; a closed pipe ends this.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-attemptDeadline.moved:
			}
			var frame [8]byte
			binary.BigEndian.PutUint64(frame[:], uint64(attemptDeadline.time().UnixMilli()))
			if _, err := pipe.Write(frame[:]); err != nil {
				return
			}
		}
	}()
	resultPath := filepath.Join(root, "result.json")
	var written <-chan struct{} // An interactive harness stays open after writing its result.
	if interactive {
		written = watchReviewResult(ctx, resultPath, p, brief.Digest)
	}
	harnessStarted := time.Now()
	if interactive {
		// A harness stuck on a login or access error fails the attempt with
		// the real cause instead of holding it until the lease ends (#7691).
		watchStuckHarness(ctx, execVeraTmux, os.Getenv("TMUX_PANE"), reviewStuckEvery, reviewStuckAfter, func(category string) {
			cancel(&reviewHarnessStuckError{category: category})
		})
	}
	done := make(chan error, 1)
	go func() { done <- guard.Wait() }()
	notice := time.Duration(0) // A headless harness has no screen to answer.
	if interactive {
		notice = reviewWaitNotice
	}
	finished, err := waitReviewHarness(ctx, done, written, notice, func() { pipe.Close() }, func() {
		fmt.Fprintf(w.output, "\r\nVera is still waiting for %s; if it is showing a login or trust screen, answer it here or press Ctrl-C twice to stop Vera.\r\n", w.options.Provider)
	})
	ran := time.Since(harnessStarted)
	// Before Vera clears the pane: keep what the harness showed (#5601).
	w.progress.saveTranscript(string(stdout.tail) + "\n" + string(stderr.tail))
	diagnostic.StdoutBytes, diagnostic.StderrBytes = stdout.n, stderr.n
	if report, ok := readReviewProcessReport(filepath.Join(root, "child-diagnostic.json")); ok {
		diagnostic.Stage = "provider"
		stageStarted = time.Now().Add(-time.Duration(report.DurationMS) * time.Millisecond)
		diagnostic.ExitCode, diagnostic.Signal = report.ExitCode, report.Signal
		diagnostic.ProviderDurationMS = report.DurationMS
		if report.Category != "completed" && !finished {
			diagnostic.Category = report.Category
		}
	} else if guard.ProcessState != nil && !finished {
		code := guard.ProcessState.ExitCode()
		diagnostic.ExitCode = &code
		diagnostic.Signal = reviewProcessSignal(guard.ProcessState)
		diagnostic.Category = "child_guard_failed"
	}
	w.progress.harnessExit(diagnostic.ExitCode, diagnostic.Signal)
	if interactive {
		// The guard stops the harness with SIGINT, then SIGTERM and SIGKILL.
		w.tty.reclaim(diagnostic.Signal == int(syscall.SIGTERM) || diagnostic.Signal == int(syscall.SIGKILL))
		written, _ := adoptReviewResult(resultPath, p, brief.Digest)
		if written {
			// The harness's screen, including its "resume this session" hint,
			// is not useful once its result is saved; a failure keeps it.
			w.tty.clear()
		}
		if !finished && ctx.Err() == nil && !written {
			// Only the user closes an interactive harness early, unless it
			// could not start its review at all.
			if ran < reviewQuickExit && diagnostic.Signal != int(syscall.SIGINT) {
				exit := ""
				if diagnostic.ExitCode != nil && *diagnostic.ExitCode >= 0 {
					exit = fmt.Sprintf(" (exit code %d)", *diagnostic.ExitCode)
				}
				w.harnessFatal = fmt.Errorf("Vera stopped: %s exited within %d s without a review%s; it may need a login or a trust answer (%s). The review stays queued; start Vera again when %s works", w.options.Provider, int(reviewQuickExit.Seconds()), exit, reviewHarnessLoginHint(w.options.Provider), w.options.Provider)
			} else {
				w.interrupted = true
				diagnostic.Category = "cancelled"
			}
			return nil, diagnostic.failure()
		}
	}
	var stuck *reviewHarnessStuckError
	if errors.As(context.Cause(ctx), &stuck) && !reviewFileExists(resultPath) {
		diagnostic.Category = stuck.category
		w.harnessOutputProblem(ctx, p.JobID, stuck.category, fmt.Sprintf(" (it sat on an error screen for %d s)", int(reviewStuckAfter.Seconds())))
		return nil, diagnostic.failure()
	}
	if category := classifyReviewHarnessOutput(string(stdout.tail) + "\n" + string(stderr.tail)); category != "" && ctx.Err() == nil && (err != nil || !reviewFileExists(resultPath)) {
		diagnostic.Category = category
		w.harnessOutputProblem(ctx, p.JobID, category, "")
		return nil, diagnostic.failure()
	}
	if err != nil || ctx.Err() != nil {
		return nil, diagnostic.failure()
	}
	setStage("result")
	diagnostic.Category = "invalid_result"
	if _, stray := adoptReviewResult(resultPath, p, brief.Digest); stray != "" {
		fmt.Fprintf(w.output, "%s wrote result.json at %s instead of %s; using it.\n", w.options.Provider, stray, resultPath)
	}
	// Every harness writes its result to the same file; a missing file after
	// exit is an invalid result.
	result, reported, err := readReviewResult(resultPath, p, brief.Digest)
	if err != nil {
		return nil, err
	}
	if result == nil {
		if reported {
			diagnostic.Category = "provider_reported_failure"
		}
		return nil, diagnostic.failure()
	}
	if kept, demoted := demoteUnverifiedReviewBlockers(result); demoted > 0 {
		fmt.Fprintf(w.output, "Published %d unverified blocker(s) as advisories.\n", demoted)
		result = kept
	}
	if kept, dropped := dropInvalidReviewSuggestions(result, p.Execution.Attempt.Round.HeadSHA); dropped > 0 {
		fmt.Fprintf(w.output, "Dropped %d suggestion(s) the server would reject; their findings are kept.\n", dropped)
		result = kept
	}
	if !w.categories {
		result = stripReviewFindingCategories(result)
	}
	if !p.Execution.isQuestion() {
		if result, err = w.checkReviewCoverage(result, filepath.Join(root, "input", "manifest.json")); err != nil {
			return nil, err
		}
	}
	markProgress(2)
	return result, nil
}

// dropInvalidReviewSuggestions removes each suggestion the server would
// reject, mirroring its validPRReviewSuggestion: the server refuses the whole
// result over one bad suggestion, which would lose a finished review.
func dropInvalidReviewSuggestions(result json.RawMessage, headSHA string) (json.RawMessage, int) {
	var top map[string]json.RawMessage
	var findings []map[string]json.RawMessage
	if json.Unmarshal(result, &top) != nil || json.Unmarshal(top["new_findings"], &findings) != nil {
		return result, 0
	}
	dropped := 0
	for _, f := range findings {
		raw, ok := f["suggestion"]
		if !ok || string(raw) == "null" {
			continue
		}
		var path string
		var line int
		var s struct {
			Revision    string  `json:"revision"`
			Path        string  `json:"path"`
			Side        string  `json:"side"`
			StartLine   int     `json:"start_line"`
			EndLine     int     `json:"end_line"`
			Replacement *string `json:"replacement"`
		}
		_ = json.Unmarshal(f["path"], &path)
		_ = json.Unmarshal(f["line"], &line)
		if json.Unmarshal(raw, &s) == nil && s.Revision == headSHA && s.Path == path && s.Side == "RIGHT" && s.StartLine >= 1 && s.StartLine <= line && line <= s.EndLine && s.EndLine-s.StartLine < 100 && s.Replacement != nil && len(*s.Replacement) <= 16<<10 && !strings.ContainsRune(*s.Replacement, 0) {
			continue
		}
		delete(f, "suggestion")
		dropped++
	}
	if dropped == 0 {
		return result, 0
	}
	top["new_findings"], _ = json.Marshal(findings)
	out, _ := json.Marshal(top)
	return out, dropped
}

// reviewFindingCategoryCapability is advertised by a server that stores a
// finding category; an older one rejects the unknown field.
const reviewFindingCategoryCapability = "finding_category_v1"

// stripReviewFindingCategories removes each new finding's category, for a
// server that would reject the whole result over the unknown field.
func stripReviewFindingCategories(result json.RawMessage) json.RawMessage {
	var top map[string]json.RawMessage
	var findings []map[string]json.RawMessage
	if json.Unmarshal(result, &top) != nil || json.Unmarshal(top["new_findings"], &findings) != nil {
		return result
	}
	stripped := false
	for _, f := range findings {
		if _, ok := f["category"]; ok {
			delete(f, "category")
			stripped = true
		}
	}
	if !stripped {
		return result
	}
	top["new_findings"], _ = json.Marshal(findings)
	out, _ := json.Marshal(top)
	return out
}

// readReviewResult reads a harness's result.json. A complete envelope returns
// no error: result is set for a result matching the claimed revision and
// brief, and reported marks an explicit failure_reason instead.
func readReviewResult(path string, p *reviewReceipt, digest string) (result json.RawMessage, reported bool, err error) {
	output, err := reviewReadBounded(path, 1<<20) // Coverage can name 3000 files.
	if err != nil {
		return nil, false, fmt.Errorf("review harness wrote no bounded result file")
	}
	var envelope struct {
		Result  json.RawMessage `json:"result"`
		Failure string          `json:"failure_reason"`
	}
	if json.Unmarshal(output, &envelope) != nil {
		return nil, false, fmt.Errorf("review provider returned invalid JSON")
	}
	if envelope.Failure != "" || len(envelope.Result) == 0 || bytes.Equal(envelope.Result, []byte("null")) {
		return nil, envelope.Failure != "", nil
	}
	var identity struct {
		Version int    `json:"schema_version"`
		Head    string `json:"head_sha"`
		Base    string `json:"base_sha"`
		Digest  string `json:"brief_digest"`
	}
	if json.Unmarshal(envelope.Result, &identity) != nil || identity.Version != 1 || identity.Head != p.Execution.Attempt.Round.HeadSHA || identity.Base != p.Execution.Attempt.Round.BaseSHA || identity.Digest != digest {
		return nil, false, fmt.Errorf("review result does not match the claimed revision and brief")
	}
	return envelope.Result, false, nil
}

// reviewStrayResults are where a harness that wrote result.json relative to
// its cwd (the checkout) leaves it, relative to the attempt's root.
var reviewStrayResults = []string{"input/head/result.json", "input/head/*/result.json", "input/result.json"}

// adoptReviewResult reports whether path holds a complete envelope for this
// attempt, first moving one from a stray location into place. A stray file
// counts only when it names this attempt's revision and brief, so the
// repository's own result.json files are never taken (issue #5733).
func adoptReviewResult(path string, p *reviewReceipt, digest string) (ok bool, stray string) {
	if _, _, err := readReviewResult(path, p, digest); err == nil {
		return true, ""
	}
	root := filepath.Dir(path)
	for _, pattern := range reviewStrayResults {
		matches, _ := filepath.Glob(filepath.Join(root, pattern))
		for _, candidate := range matches {
			if _, _, err := readReviewResult(candidate, p, digest); err == nil && os.Rename(candidate, path) == nil {
				return true, candidate
			}
		}
	}
	return false, ""
}

// watchReviewResult closes its channel once result.json holds a complete
// envelope for this attempt; a partly written file is read again later.
func watchReviewResult(ctx context.Context, path string, p *reviewReceipt, digest string) <-chan struct{} {
	written := make(chan struct{})
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(250 * time.Millisecond):
			}
			if ok, _ := adoptReviewResult(path, p, digest); ok {
				close(written)
				return
			}
		}
	}()
	return written
}

func reviewChildCmd() *cobra.Command {
	return &cobra.Command{Use: "review-child <private-spec>", Hidden: true, Args: cobra.ExactArgs(1), SilenceUsage: true, RunE: func(cmd *cobra.Command, args []string) error {
		path := args[0]
		lock, err := lockReviewFile(filepath.Join(filepath.Dir(path), "child.lock"))
		if err != nil {
			return err
		}
		defer lock.Close()
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if len(data) > 128<<10 {
			return fmt.Errorf("review child spec too large")
		}
		var spec reviewChildSpec
		if json.Unmarshal(data, &spec) != nil {
			return fmt.Errorf("invalid review child spec")
		}
		capacity, err := retainReviewCapacityFD(spec.CapacityFD, spec.Cleanup)
		if err != nil {
			return err
		}
		if capacity != nil {
			defer capacity.Close()
		}
		signalCtx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stopSignals()
		ctx, deadline := newReviewDeadline(signalCtx, time.UnixMilli(spec.DeadlineAt), time.Time{})
		defer deadline.stop()
		supervisor := cmd.InOrStdin()
		if closer, ok := supervisor.(io.Closer); ok {
			defer closer.Close()
		}
		ready := make(chan error, 1)
		go func() {
			first := make([]byte, 1)
			if _, err := io.ReadFull(supervisor, first); err != nil || first[0] != 'R' {
				ready <- fmt.Errorf("review supervisor is unavailable")
				return
			}
			ready <- nil
			// Each later deadline arrives as 8 big-endian bytes of Unix
			// milliseconds; EOF means the supervisor is gone.
			var frame [8]byte
			for {
				if _, err := io.ReadFull(supervisor, frame[:]); err != nil {
					break
				}
				deadline.extend(time.UnixMilli(int64(binary.BigEndian.Uint64(frame[:]))))
			}
			deadline.stop()
		}()
		select {
		case err := <-ready:
			if err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		child := exec.Command(spec.Binary, spec.Args...)
		child.Dir = spec.Dir
		child.Env = spec.Env
		if spec.Interactive {
			// The harness's own UI, in the foreground of the runner's terminal.
			tty, err := reviewTerminalFiles(spec.TerminalFD)
			if err != nil {
				return err
			}
			for _, f := range tty {
				defer f.Close()
			}
			child.Stdin, child.Stdout, child.Stderr = tty[0], tty[1], tty[2]
			child.SysProcAttr = reviewForegroundAttr(tty[0])
		} else {
			input, err := os.Open(spec.InputFile)
			if err != nil {
				return err
			}
			defer input.Close()
			child.Stdin = input
			child.Stdout = cmd.OutOrStdout()
			child.Stderr = cmd.ErrOrStderr()
		}
		marker := filepath.Join(filepath.Dir(path), "provider-cleanup-pending.json")
		if spec.Cleanup != nil {
			if filepath.Base(filepath.Dir(path)) != spec.Cleanup.RequestID {
				return fmt.Errorf("invalid review cleanup identity")
			}
			if err := saveReviewJSON(marker, spec.Cleanup); err != nil {
				return err
			}
		}
		started := time.Now()
		err = runReviewProcess(ctx, child)
		if spec.Cleanup != nil && !errors.Is(err, errReviewCleanupUnverified) {
			if removeErr := os.Remove(marker); removeErr != nil {
				return fmt.Errorf("could not confirm provider cleanup: %w", removeErr)
			}
			dir, openErr := os.Open(filepath.Dir(path))
			if openErr != nil {
				return openErr
			}
			syncErr := dir.Sync()
			dir.Close()
			if syncErr != nil {
				return syncErr
			}
		}
		report := describeReviewProcess(ctx, child, err, started)
		if saveErr := saveReviewJSON(filepath.Join(filepath.Dir(path), "child-diagnostic.json"), report); saveErr != nil {
			return fmt.Errorf("could not retain private review process diagnostic")
		}
		if err != nil {
			return fmt.Errorf("review child stopped (%s)", report.Category)
		}
		return nil
	}}
}

type reviewByteCounter struct {
	n, limit int
	tail     []byte // Last 8 KiB, for local failure classification only.
}

func (c *reviewByteCounter) Write(p []byte) (int, error) {
	c.n = min(c.n+len(p), c.limit)
	c.tail = append(c.tail, p...)
	if len(c.tail) > 8<<10 {
		c.tail = append([]byte(nil), c.tail[len(c.tail)-8<<10:]...)
	}
	return len(p), nil
}

func reviewFileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// classifyReviewHarnessOutput names failures that need the user, not a retry.
func classifyReviewHarnessOutput(output string) string {
	text := strings.ToLower(output)
	for _, marker := range []string{"not running in a trusted directory", "workspace is not trusted", "folder is not trusted", "trust this folder"} {
		if strings.Contains(text, marker) {
			return "untrusted_workspace"
		}
	}
	for _, marker := range []string{"not logged in", "authentication required", "please run 'agent login'", "please log in", "please login", "invalid access token", "token expired", "invalid api key", "invalid_api_key", "unauthorized", "401", "login required", "no credentials"} {
		if strings.Contains(text, marker) {
			return "authentication_required"
		}
	}
	for _, marker := range []string{"ineligibletiererror", "no longer supported", "403", "access denied", "forbidden"} {
		if strings.Contains(text, marker) {
			return "access_denied"
		}
	}
	return ""
}

func reviewHarnessProblem(category string) string {
	switch category {
	case "untrusted_workspace":
		return "refused the review worktree as untrusted"
	case "access_denied":
		return "was refused access by its model service"
	}
	return "is not logged in"
}

func reviewHarnessLoginHint(provider string) string {
	switch provider {
	case "claude":
		return "run claude and use /login"
	case "codex":
		return "run codex login"
	case "gemini":
		return "run gemini to sign in, or set GEMINI_API_KEY"
	case "qwen":
		return "run qwen and sign in again, or refresh its API key"
	case "copilot":
		return "run copilot and use /login"
	case "cursor":
		return "run agent login"
	case "kiro":
		return "run kiro-cli login"
	}
	return "sign in to the harness"
}

func reviewReadBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("review result exceeds size limit")
	}
	return data, err
}

// removeReviewDir deletes a finished review, including its worktree. Tools run
// by the harness may leave read-only directories, so it retries after making
// every directory writable.
// makeReviewTreesReadOnly removes write permission from the head worktree's
// files and the base and merge-base snapshots. Symlinks and the worktree's
// .git pointer are left alone; removeReviewDir restores directory access.
func makeReviewTreesReadOnly(input string) error {
	for _, name := range []string{"head", "base", "merge-base"} {
		top := filepath.Join(input, name)
		if _, err := os.Lstat(top); os.IsNotExist(err) {
			continue
		}
		err := filepath.WalkDir(top, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink != 0 || (name == "head" && path == filepath.Join(top, ".git")) {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			return os.Chmod(path, info.Mode().Perm()&^0222)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func removeReviewDir(dir string) error {
	if os.RemoveAll(dir) == nil {
		return nil
	}
	filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
			os.Chmod(path, 0700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

const reviewListeningLine = "Listening for @vibeflow review requests and questions; no model runs while idle."

// reviewListeningNoQuestionsLine is the idle line on a server that has not
// agreed to send questions.
const reviewListeningNoQuestionsLine = "Listening for @vibeflow review requests; no model runs while idle."

func reviewPRLabel(job reviewJob) string {
	if job.Number > 0 {
		return fmt.Sprintf("PR #%d", job.Number)
	}
	return "review " + job.ID
}

// reviewClock prefixes the listener's lifecycle lines, so a pane read hours
// later still says when each review ran.
func reviewClock() string { return time.Now().Format("15:04") }

// reviewOutcomeLine summarizes a finished attempt for the runner's own output.
func reviewOutcomeLine(p *reviewReceipt) string {
	if p.Failure != "" {
		return "Result: failed - " + p.Failure
	}
	var result struct {
		Outcome  string            `json:"outcome"`
		Findings []json.RawMessage `json:"new_findings"`
		Answer   string            `json:"answer"`
		Evidence []json.RawMessage `json:"evidence"`
	}
	_ = json.Unmarshal(p.Result, &result)
	if p.Execution.isQuestion() {
		return fmt.Sprintf("Result: answered with %d citations.", len(result.Evidence))
	}
	if result.Outcome == "changes_requested" {
		return fmt.Sprintf("Result: changes requested with %d new findings.", len(result.Findings))
	}
	return "Result: clean."
}

// waitReviewHarness waits until the guard exits, the attempt ends, or an
// interactive harness has written its result, which stop then closes. After
// notice (when set) it calls say once. finished reports a written result.
func waitReviewHarness(ctx context.Context, done <-chan error, written <-chan struct{}, notice time.Duration, stop, say func()) (finished bool, err error) {
	var noticed <-chan time.Time
	if notice > 0 {
		timer := time.NewTimer(notice)
		defer timer.Stop()
		noticed = timer.C
	}
	for {
		select {
		case err = <-done:
			stop()
			return false, err
		case <-ctx.Done():
			stop()
			return false, <-done
		case <-written:
			stop() // The guard stops the harness: SIGINT, SIGTERM, then SIGKILL.
			<-done
			return true, nil
		case <-noticed:
			noticed = nil
			say()
		}
	}
}
