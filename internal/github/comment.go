// Package github publishes Hotsym results to pull requests and workflow runs.
package github

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/coltonbawkins1-oss/hotsym/internal/profile"
	"github.com/coltonbawkins1-oss/hotsym/internal/types"
)

const (
	// marker identifies the Hotsym comment, so that later runs update it.
	marker           = "<!-- hotsym-report-v1 -->"
	truncationNotice = "\n_Report truncated. The workflow run summary has the full version._\n"

	maxCommentBytes = 65000 // GitHub rejects bodies over 65536 characters
	commentsPerPage = 100   // the API's maximum
	requestTimeout  = 30 * time.Second
)

// PostOrUpdateComment publishes the confirmed regressions of a pull request.
//
// The report is always appended to GITHUB_STEP_SUMMARY if that is set. On the
// pull request, regressions update the existing Hotsym comment or create it.
// Without regressions an existing comment is marked as resolved, and none is
// created.
//
// A 403 response, as given to the read-only tokens of fork pull requests, is
// logged to stderr and is not an error.
func PostOrUpdateComment(ctx context.Context, reports []types.AttributionReport) error {
	env, envErr := loadEnvironment()
	markdown := profile.FormatAttributionMarkdown(reports, env.repoURL(), env.headSHA)

	// The summary needs no API access, so write it whatever else fails.
	summary := markdown
	if summary == "" {
		summary = "### No confirmed performance regressions\n"
	}
	summaryErr := writeStepSummary(summary)

	if envErr != nil {
		return errors.Join(summaryErr, fmt.Errorf("cannot comment on pull request: %w", envErr))
	}

	body := markdown
	if body == "" {
		body = "### Regression Resolved\n\nNo confirmed performance regressions at " + env.headSHA + ".\n"
	}
	err := syncComment(ctx, env, commentBody(body), len(reports) > 0)
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.status == http.StatusForbidden {
		fmt.Fprintf(os.Stderr, "hotsym: warning: pull request comment skipped, as the token lacks permission (expected for pull requests from forks): %v\n", err)
		err = nil
	}
	return errors.Join(summaryErr, err)
}

// syncComment updates the existing Hotsym comment. If there is none, it creates
// one only if create is set.
func syncComment(ctx context.Context, env environment, body string, create bool) error {
	id, found, err := findComment(ctx, env)
	if err != nil {
		return fmt.Errorf("list pull request comments: %w", err)
	}
	payload := map[string]string{"body": body}
	switch {
	case found:
		if err := env.call(ctx, http.MethodPatch, fmt.Sprintf("/issues/comments/%d", id), payload, nil); err != nil {
			return fmt.Errorf("update pull request comment: %w", err)
		}
	case create:
		if err := env.call(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/comments", env.prNumber), payload, nil); err != nil {
			return fmt.Errorf("create pull request comment: %w", err)
		}
	}
	return nil
}

// findComment returns the ID of the Hotsym comment. Anyone can post a comment
// containing the marker, so one written by a bot takes precedence. Others still
// count, because Hotsym may run with a personal access token.
func findComment(ctx context.Context, env environment) (id int64, found bool, err error) {
	for page := 1; ; page++ {
		var comments []struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
			User struct {
				Type string `json:"type"`
			} `json:"user"`
		}
		path := fmt.Sprintf("/issues/%d/comments?per_page=%d&page=%d", env.prNumber, commentsPerPage, page)
		if err := env.call(ctx, http.MethodGet, path, nil, &comments); err != nil {
			return 0, false, err
		}
		for _, c := range comments {
			// Requiring the marker at the top excludes comments quoting a report.
			if !strings.HasPrefix(strings.TrimSpace(c.Body), marker) {
				continue
			}
			if c.User.Type == "Bot" {
				return c.ID, true, nil
			}
			if !found {
				id, found = c.ID, true
			}
		}
		if len(comments) < commentsPerPage {
			return id, found, nil
		}
	}
}

// commentBody prepends the marker, collapses attribution sections into
// <details> blocks, and truncates safely under GitHub's 65,536-character limit.
func commentBody(markdown string) string {
	parts := strings.Split(markdown, "\n#### ")
	summary := parts[0]

	var b strings.Builder
	b.WriteString(marker)
	b.WriteByte('\n')
	b.WriteString(summary)

	// Fallback if the summary table itself exceeds the limit.
	limit := maxCommentBytes - len(truncationNotice)
	if b.Len() > limit {
		raw := b.String()
		cut := strings.LastIndexByte(raw[:limit], '\n') + 1
		if cut <= 0 {
			cut = limit
		}
		return raw[:cut] + truncationNotice
	}

	omitted := 0
	for i, section := range parts[1:] {
		heading, rest, _ := strings.Cut(section, "\n")
		rest = strings.TrimSpace(rest)

		// Skip sections with no actionable attribution.
		if rest == "" || strings.Contains(rest, "No function in this module could be attributed.") {
			continue
		}

		block := fmt.Sprintf("\n\n<details>\n<summary>Attribution: %s</summary>\n\n%s\n\n</details>", strings.TrimSpace(heading), rest)
		if b.Len()+len(block) > limit {
			omitted = len(parts[1:]) - i
			break
		}
		b.WriteString(block)
	}

	if omitted > 0 {
		b.WriteString(truncationNotice)
	} else {
		b.WriteByte('\n')
	}
	return b.String()
}

func writeStepSummary(markdown string) error {
	name := os.Getenv("GITHUB_STEP_SUMMARY")
	if name == "" {
		return nil
	}
	// Append, since the file may hold output from earlier commands of the step.
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open step summary: %w", err)
	}
	_, err = f.WriteString(markdown + "\n")
	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("write step summary: %w", err)
	}
	return nil
}

// --- Environment ---

// environment is the GitHub Actions context of a pull request run.
type environment struct {
	token     string
	repo      string // owner/repo
	prNumber  int
	headSHA   string
	serverURL string
	apiURL    string
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// loadEnvironment reads the environment set by GitHub Actions. If it returns an
// error, the fields that could be read are still set.
func loadEnvironment() (environment, error) {
	env := environment{
		token: os.Getenv("GITHUB_TOKEN"),
		repo:  os.Getenv("GITHUB_REPOSITORY"),
		// These differ on GitHub Enterprise Server.
		serverURL: strings.TrimRight(cmp.Or(os.Getenv("GITHUB_SERVER_URL"), "https://github.com"), "/"),
		apiURL:    strings.TrimRight(cmp.Or(os.Getenv("GITHUB_API_URL"), "https://api.github.com"), "/"),
	}
	var errs []error
	if env.token == "" {
		errs = append(errs, errors.New("GITHUB_TOKEN is not set"))
	}
	if !repoPattern.MatchString(env.repo) {
		errs = append(errs, fmt.Errorf("GITHUB_REPOSITORY must be owner/repo, got %q", env.repo))
		env.repo = ""
	}
	if err := env.loadEvent(os.Getenv("GITHUB_EVENT_PATH")); err != nil {
		errs = append(errs, err)
	}
	return env, errors.Join(errs...)
}

func (e *environment) loadEvent(name string) error {
	if name == "" {
		return errors.New("GITHUB_EVENT_PATH is not set")
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return fmt.Errorf("read GITHUB_EVENT_PATH: %w", err)
	}
	var event struct {
		PullRequest struct {
			Number int `json:"number"`
			Head   struct {
				SHA string `json:"sha"`
			} `json:"head"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return fmt.Errorf("parse GITHUB_EVENT_PATH: %w", err)
	}
	if event.PullRequest.Number <= 0 || event.PullRequest.Head.SHA == "" {
		return errors.New("event payload has no pull request number and head SHA (was the workflow triggered by pull_request?)")
	}
	e.prNumber = event.PullRequest.Number
	e.headSHA = event.PullRequest.Head.SHA
	return nil
}

// repoURL returns the repository's web address, or "" if it is unknown.
func (e environment) repoURL() string {
	if e.repo == "" {
		return ""
	}
	return e.serverURL + "/" + e.repo
}

// --- API client ---

// apiError is a response with a status other than 2xx.
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("GitHub API returned %d %s: %s", e.status, http.StatusText(e.status), e.message)
}

var httpClient = &http.Client{Timeout: requestTimeout}

// call sends a request to a path below the repository's API root. It encodes in
// as the JSON request body and decodes the response into out, unless nil.
func (e environment) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.apiURL+"/repos/"+e.repo+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "hotsym")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		var reply struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &reply) != nil || reply.Message == "" {
			reply.Message = strings.TrimSpace(string(data))
		}
		return &apiError{status: resp.StatusCode, message: reply.Message}
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}
