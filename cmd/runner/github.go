package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

const (
	defaultGitHubAPI = "https://api.github.com"
	maxPullBytes     = 1 << 20
	maxCommentsBytes = 4 << 20
	maxFilesBytes    = 8 << 20
	maxTreeBytes     = 4 << 20
	maxGitHubError   = 512
	commentsPerPage  = 100
	statusesPerPage  = 100
	maxCommentPages  = 5
	filesPerPage     = 100
	// maxFilePages reaches the 3,000 files GitHub lists for one pull request.
	maxFilePages = 30
)

// pullRequests calls GitHub's REST API for the pull requests of one repository.
type pullRequests struct {
	// API is the REST root; empty means GitHub's own.
	API    string
	Token  string
	Repo   string
	Client *http.Client
}

// pull is the part of a pull request the review reads.
type pull struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	State  string `json:"state"`
	Draft  bool   `json:"draft"`
	Merged bool   `json:"merged"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Head struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"base"`
	// AutoMerge is set when auto-merge is requested on the pull request; GitHub
	// answers null when it is not.
	AutoMerge *struct{} `json:"auto_merge"`
	// ChangedFiles is how many files the pull request changes.
	ChangedFiles int `json:"changed_files"`
}

// hasLabel reports whether the pull request carries label.
func (p pull) hasLabel(label string) bool {
	for _, l := range p.Labels {
		if l.Name == label {
			return true
		}
	}
	return false
}

// comment is one issue comment on a pull request.
type comment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
}

func (g pullRequests) pull(ctx context.Context, number int) (pull, error) {
	var p pull
	err := g.call(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", g.Repo, number), "", nil, maxPullBytes, &p)
	return p, err
}

// diff is the diff from base to head, at most limit bytes, and whether it was cut.
func (g pullRequests) diff(ctx context.Context, base, head string, limit int) (string, bool, error) {
	var raw []byte
	err := g.call(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/compare/%s...%s", g.Repo, base, head), "application/vnd.github.diff", nil, limit+1, &raw)
	if err != nil {
		return "", false, err
	}
	if len(raw) > limit {
		return "", true, nil
	}
	return string(raw), false, nil
}

// comments are the pull request's issue comments, up to maxCommentPages pages.
func (g pullRequests) comments(ctx context.Context, number int) ([]comment, error) {
	var all []comment
	for page := 1; page <= maxCommentPages; page++ {
		var batch []comment
		path := fmt.Sprintf("/repos/%s/issues/%d/comments?per_page=%d&page=%d", g.Repo, number, commentsPerPage, page)
		if err := g.call(ctx, http.MethodGet, path, "", nil, maxCommentsBytes, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < commentsPerPage {
			break
		}
	}
	return all, nil
}

// changedFile is one file a pull request changes; Previous is its old path when
// the change renames it.
type changedFile struct {
	Name     string `json:"filename"`
	Previous string `json:"previous_filename"`
}

// files are the files the pull request changes, up to maxFilePages pages.
func (g pullRequests) files(ctx context.Context, number int) ([]changedFile, error) {
	var all []changedFile
	for page := 1; page <= maxFilePages; page++ {
		var batch []changedFile
		path := fmt.Sprintf("/repos/%s/pulls/%d/files?per_page=%d&page=%d", g.Repo, number, filesPerPage, page)
		if err := g.call(ctx, http.MethodGet, path, "", nil, maxFilesBytes, &batch); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(batch, func(f changedFile) bool { return f.Name == "" }) {
			return nil, fmt.Errorf("GitHub's listing of %s holds a file with no name", path)
		}
		all = append(all, batch...)
		if len(batch) < filesPerPage {
			break
		}
	}
	return all, nil
}

// tree is what the git tree at ref, a ref or a sha, holds directly. A reply that
// carries no listing, or one GitHub cut short, is an error, never an empty tree.
func (g pullRequests) tree(ctx context.Context, ref string) ([]treeEntry, error) {
	var listing struct {
		Tree      []treeEntry `json:"tree"`
		Truncated bool        `json:"truncated"`
	}
	path := fmt.Sprintf("/repos/%s/git/trees/%s", g.Repo, ref)
	if err := g.call(ctx, http.MethodGet, path, "", nil, maxTreeBytes, &listing); err != nil {
		return nil, err
	}
	if listing.Tree == nil || listing.Truncated {
		return nil, fmt.Errorf("GitHub's listing of %s is missing or cut short", path)
	}
	return listing.Tree, nil
}

// blob is the content of the git blob sha, cut at maxPullBytes.
func (g pullRequests) blob(ctx context.Context, sha string) ([]byte, error) {
	var raw []byte
	err := g.call(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/git/blobs/%s", g.Repo, sha), "application/vnd.github.raw+json", nil, maxPullBytes, &raw)
	return raw, err
}

func (g pullRequests) createComment(ctx context.Context, number int, body string) error {
	return g.call(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/issues/%d/comments", g.Repo, number), "", map[string]string{"body": body}, maxPullBytes, nil)
}

func (g pullRequests) editComment(ctx context.Context, id int64, body string) error {
	return g.call(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/issues/comments/%d", g.Repo, id), "", map[string]string{"body": body}, maxPullBytes, nil)
}

// addLabel puts label on the pull request; GitHub keeps a label already there.
func (g pullRequests) addLabel(ctx context.Context, number int, label string) error {
	return g.call(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/issues/%d/labels", g.Repo, number), "",
		map[string][]string{"labels": {label}}, maxPullBytes, nil)
}

// removeLabel takes label off the pull request. GitHub answers 404 for a label
// the pull request does not carry, which leaves it as asked, so that is done.
func (g pullRequests) removeLabel(ctx context.Context, number int, label string) error {
	err := g.call(ctx, http.MethodDelete, fmt.Sprintf("/repos/%s/issues/%d/labels/%s", g.Repo, number, url.PathEscape(label)), "", nil, maxPullBytes, nil)
	if apiErr := (*apiError)(nil); errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound {
		return nil
	}
	return err
}

func (g pullRequests) setStatus(ctx context.Context, sha string, s commitStatus) error {
	return g.call(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/statuses/%s", g.Repo, sha), "", s, maxPullBytes, nil)
}

// commitStatusEntry is one commit status as the statuses API returns it: what a
// review posted, and when, which orders it against the others.
type commitStatusEntry struct {
	State       string    `json:"state"`
	Description string    `json:"description"`
	Context     string    `json:"context"`
	CreatedAt   time.Time `json:"created_at"`
}

// statuses are sha's commit statuses, latest first, the order the API answers
// them in.
func (g pullRequests) statuses(ctx context.Context, sha string) ([]commitStatusEntry, error) {
	var out []commitStatusEntry
	err := g.call(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/commits/%s/statuses?per_page=%d", g.Repo, sha, statusesPerPage), "", nil, maxPullBytes, &out)
	return out, err
}

// apiError is GitHub's answer to a request that did not succeed: the request,
// the status it answered, and what it said.
type apiError struct {
	Method string
	Path   string
	Status string
	Code   int
	Detail string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("GitHub answered %s %s with %s: %s", e.Method, e.Path, e.Status, e.Detail)
}

// call sends one request and decodes a 2xx reply of at most limit bytes into
// out: raw bytes into a *[]byte, JSON into anything else, nothing when nil.
func (g pullRequests) call(ctx context.Context, method, path, accept string, body any, limit int, out any) error {
	var reqBody io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding %s %s: %w", method, path, err)
		}
		reqBody = bytes.NewReader(raw)
	}
	api := g.API
	if api == "" {
		api = defaultGitHubAPI
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(api, "/")+path, reqBody)
	if err != nil {
		return fmt.Errorf("building %s %s: %w", method, path, err)
	}
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("Authorization", "Bearer "+g.Token)
	req.Header.Set("X-GitHub-Api-Version", dispatcher.GitHubAPIVersion)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := g.Client
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		// A *url.Error carries the URL it failed on, and a followed redirect's is
		// a signed one.
		if urlErr := (*url.Error)(nil); errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, int64(limit)))
	if err != nil {
		return fmt.Errorf("reading %s %s: %w", method, path, err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return &apiError{Method: method, Path: path, Status: res.Status, Code: res.StatusCode,
			Detail: cell(strings.ToValidUTF8(string(raw[:min(len(raw), maxGitHubError)]), ""))}
	}
	switch o := out.(type) {
	case nil:
		return nil
	case *[]byte:
		*o = raw
		return nil
	default:
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decoding %s %s: %w", method, path, err)
		}
		return nil
	}
}
