package vibeflowcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Review credentials belong to the supervisor. These DTOs contain no provider
// secrets and deliberately do not reuse ordinary persona session/cache types.
type reviewRepository struct {
	HeadRepositoryName string `json:"head_repository_name"`
	BaseRepositoryName string `json:"base_repository_name"`
	HeadCloneURL       string `json:"head_clone_url"`
	BaseCloneURL       string `json:"base_clone_url"`
}

type reviewJob struct {
	ID               string `json:"id"`
	Provider         string `json:"provider"`
	ProviderHost     string `json:"provider_host"`
	RepositoryLinkID int64  `json:"repository_link_id"`
	Number           int64  `json:"number,omitempty"` // Pull request number, for local display only.
	HeadSHA          string `json:"head_sha"`
	BaseSHA          string `json:"base_sha"`
	State            string `json:"state"`
	// Draft is the provider's draft flag for the pull request (axiomcloud's
	// PRReviewInput.Draft). A draft is not reviewed: the attempt stops at once.
	Draft bool `json:"draft,omitempty"`
	// PendingQuestions counts queued `@vibeflow ask` questions on the job.
	PendingQuestions int `json:"pending_questions,omitempty"`
}

// reviewQuestion is a developer's `@vibeflow ask` question, carried as data
// beside the prompt. The runner writes it to a file; it never joins the prompt.
type reviewQuestion struct {
	ID          string `json:"id"`
	Question    string `json:"question"`
	AskedBy     string `json:"asked_by,omitempty"`
	CommentID   string `json:"comment_id"`
	RoundNumber int    `json:"round_number"`
	HeadSHA     string `json:"head_sha"`
	BaseSHA     string `json:"base_sha"`
	// Conversation and Review are the server's memory of the pull request:
	// its earlier questions and answers, and Vera's latest verdict. They pass
	// through to the question file unchanged, as data.
	Conversation json.RawMessage `json:"conversation,omitempty"`
	Review       json.RawMessage `json:"review,omitempty"`
	// Discussion is the pull request's own provider conversation, passed
	// through unchanged; DiscussionUnavailable reports that the server could
	// not read it.
	Discussion            json.RawMessage `json:"discussion,omitempty"`
	DiscussionUnavailable bool            `json:"discussion_unavailable,omitempty"`
}

const reviewQuestionCapability = "question_v1"

type reviewExecution struct {
	Version                  int       `json:"version"`
	ProgressReportingVersion int       `json:"progress_reporting_version,omitempty"`
	Review                   reviewJob `json:"review"`
	Prompt                   string    `json:"prompt"`
	// Kind is "question" for an `ask` claim. The attempt's round is then the
	// completed round the answer is about, which may trail the PR's head.
	Kind     string          `json:"kind,omitempty"`
	Question *reviewQuestion `json:"question,omitempty"`
	// PullRequest is the reviewed pull request's title, description, author
	// and provider discussion, passed through unchanged as data (axiomcloud
	// #6189). Older servers omit it.
	PullRequest json.RawMessage `json:"pull_request,omitempty"`
	// VibeflowMCP is the only VibeFlow access the agent gets: a read-only
	// credential for the reviewed project, sent with a claim when the
	// repository shares project context (axiomcloud #5763). Without it the
	// agent runs with no VibeFlow MCP server, never with the user's token.
	VibeflowMCP *reviewMCPCredential `json:"vibeflow_mcp,omitempty"`
	// AllowExecution is the server's decision whether Vera may build the pull
	// request and run its tests: true only when the repository allows it and
	// the PR is a trusted author's, from the repository's own branches
	// (axiomcloud #4504). Older servers omit it; see reviewCheckPolicyFor.
	AllowExecution *bool `json:"allow_execution,omitempty"`
	// RepositorySizeCheck asks the runner to report the head's size before
	// exporting it, so the cloud can apply the organization's plan limit.
	// Older servers omit it and have no endpoint to report to.
	RepositorySizeCheck bool `json:"repository_size_check,omitempty"`
	// budgetDeadline is the attempt's effective deadline, including a local
	// --timeout, set by the watcher before the task is written.
	budgetDeadline time.Time
	// checkRepositorySize, set by the watcher for reviews, reports the head's
	// measured size to the cloud before it is exported; the cloud decides
	// whether the organization's plan reviews it (axiomcloud #7755). Nil
	// skips the check.
	checkRepositorySize func(ctx context.Context, headSHA string, bytes int64, files int) error
	Attempt             struct {
		ID             string `json:"id"`
		RunnerID       string `json:"runner_id"`
		SessionID      string `json:"session_id"`
		LeaseExpiresAt int64  `json:"lease_expires_at"`
		Round          struct {
			ID         string           `json:"id"`
			JobID      string           `json:"job_id"`
			HeadSHA    string           `json:"head_sha"`
			BaseSHA    string           `json:"base_sha"`
			DeadlineAt int64            `json:"deadline_at"`
			Details    reviewRepository `json:"details"`
		} `json:"round"`
	} `json:"attempt"`
}

func (e *reviewExecution) isQuestion() bool { return e != nil && e.Kind == "question" }

type reviewProgressInput struct {
	HeadSHA          string `json:"head_sha"`
	BaseSHA          string `json:"base_sha"`
	CheckoutPrepared bool   `json:"checkout_prepared"`
	ReviewCompleted  bool   `json:"review_completed"`
	// ChangedLines is the size of ../review.diff, reported with the prepared
	// checkout so the server can scale the round deadline (axiomcloud #6300).
	ChangedLines int `json:"changed_lines,omitempty"`
}

func reviewRenewBody(execution reviewExecution, checkoutPrepared, reviewCompleted bool, changedLines int) any {
	if execution.ProgressReportingVersion != 1 {
		return struct{}{}
	}
	progress := reviewProgressInput{
		HeadSHA:          execution.Attempt.Round.HeadSHA,
		BaseSHA:          execution.Attempt.Round.BaseSHA,
		CheckoutPrepared: checkoutPrepared,
		ReviewCompleted:  reviewCompleted,
	}
	if checkoutPrepared {
		progress.ChangedLines = changedLines
	}
	return struct {
		Progress reviewProgressInput `json:"progress"`
	}{Progress: progress}
}

type reviewBrief struct {
	RoundID string          `json:"round_id"`
	Digest  string          `json:"digest"`
	Content json.RawMessage `json:"content"`
}

type reviewHTTPError struct{ Status int }

var errReviewConnection = errors.New("review API connection failed")

func (e *reviewHTTPError) Error() string { return fmt.Sprintf("review API returned HTTP %d", e.Status) }

// Unlike the legacy convenience methods, every review call is cancellable,
// bounded, redirect-safe, and never echoes a provider error body or URL token.
// reviewRequest is the runner's one way to the review API. A console slot
// sets reviewTrace to log each call's method, path, status and latency for
// the review popup (#5602); tokens only ever travel in the header.
func (c *Client) reviewRequest(ctx context.Context, method, path string, body, out any) error {
	started := time.Now()
	status, err := c.doReviewRequest(ctx, method, path, body, out)
	if c.reviewTrace != nil {
		c.reviewTrace(method, path, status, time.Since(started), err)
	}
	return err
}

// doReviewRequest performs one review API call and reports the HTTP status it
// got, or 0 when no response arrived.
func (c *Client) doReviewRequest(ctx context.Context, method, path string, body, out any) (int, error) {
	base, err := url.Parse(c.baseURL)
	if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || (base.Scheme != "https" && !(base.Scheme == "http" && (base.Hostname() == "127.0.0.1" || base.Hostname() == "localhost" || base.Hostname() == "::1"))) {
		return 0, fmt.Errorf("review server must use HTTPS or loopback HTTP without embedded credentials")
	}
	var data []byte
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return 0, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.baseURL, "/")+"/rest/v1/vibeflow"+path, bytes.NewReader(data))
	if err != nil {
		return 0, fmt.Errorf("invalid review API request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, errReviewConnection
	}
	defer resp.Body.Close()
	status := resp.StatusCode
	if status < 200 || status >= 300 {
		return status, &reviewHTTPError{status}
	}
	if status == http.StatusNoContent || out == nil {
		return status, nil
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, (2<<20)+1))
	if err != nil || len(data) > 2<<20 {
		return status, fmt.Errorf("review API response is incomplete or too large")
	}
	if err = json.Unmarshal(data, out); err != nil {
		return status, fmt.Errorf("invalid review API response")
	}
	return status, nil
}
