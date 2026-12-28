package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// MeasuredReader reads the measured merges the autonomy view's figures are
// computed from: every merged runner PR, newest merge first. It reads only; the
// measurement is written by the dispatcher's poll.
type MeasuredReader interface {
	Recent(ctx context.Context, limit int) ([]dispatcher.Sample, error)
}

// OpenRewriteReader reads the open runner PRs and the lines measured on them so
// far, oldest opened first. It reads only; the measurement is written by the
// dispatcher's poll.
type OpenRewriteReader interface {
	Read(ctx context.Context) ([]dispatcher.OpenRewrite, error)
}

// AutoMergeStore reads and sets the auto-merge settings: the settings/auto-merge
// document the runner's pr-meta reads and the runner auto-merge command sets. The
// Configuration page sets the switch and a project's settings its repository's
// choice; the service sits behind IAP, whose only authorised principal is the owner.
type AutoMergeStore interface {
	Read(ctx context.Context) (store.AutoMergeSetting, error)
	SetEnabled(ctx context.Context, enabled bool, at time.Time) error
	SetRepositoryEnabled(ctx context.Context, repository string, enabled bool) error
	SetRepositoryFrontEndEnabled(ctx context.Context, repository string, enabled bool) error
}

// autonomy serves GET /api/autonomy: the auto-merge state, and the rewrite
// figures, which a repo parameter scopes to one repository.
func (d Deps) autonomy(w http.ResponseWriter, r *http.Request) {
	if d.Measured == nil {
		http.Error(w, "the autonomy view needs a store", http.StatusServiceUnavailable)
		return
	}
	repo, err := scopeRepo(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	measured, err := d.Measured.Recent(r.Context(), measuredShown)
	if err != nil {
		d.Logger.Error("autonomyNotRead", "err", err.Error())
		http.Error(w, "reading the measured merges", http.StatusInternalServerError)
		return
	}
	var listed []dispatcher.PhaseProject
	listedRead := false
	if d.Projects.Projects != nil {
		if read, err := d.Projects.Projects.Listed(r.Context()); err == nil {
			listed, listedRead = read, true
			repositories := make([]string, len(listed))
			for i, p := range listed {
				repositories[i] = p.Repository
			}
			d.seedFrontEndChoices(r.Context(), repositories)
		} else {
			d.Logger.Warn("frontEndProjectsUnread", "err", err.Error())
		}
	}
	setting, readErr := d.autoMergeReading(r.Context())
	open := d.openRewritesReading(r.Context())
	out := renderAutonomy(measured, open, repo, setting, readErr)
	if listedRead && readErr == nil {
		if paths, ok := d.frontEndPathsSetting(); ok {
			out.AutoMerge.FrontEndOff = frontEndOffListed(setting, listed, paths)
		} else {
			out.AutoMerge.FrontEndOff = frontEndOffListed(setting, listed)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// openRewritesReading reads the open runner PRs beside the merged ones. A record
// that cannot be read is logged and serves no open PR, so the merged figures are
// still drawn from what was read.
func (d Deps) openRewritesReading(ctx context.Context) []dispatcher.OpenRewrite {
	if d.OpenRewrites == nil {
		return nil
	}
	open, err := d.OpenRewrites.Read(ctx)
	if err != nil {
		d.Logger.Error("openRewritesUnread", "err", err.Error())
		return nil
	}
	return open
}

// scopeRepo reads the repository a request scopes the figures to: empty when the
// request has no repo parameter, and an error when it names anything but one
// owner/name repository, an empty or repeated parameter included. A query that
// does not parse is an error too, since the pair it drops may be the repo.
func scopeRepo(r *http.Request) (string, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", errors.New("the query does not parse")
	}
	values, named := query["repo"]
	if !named {
		return "", nil
	}
	if len(values) != 1 || len(values[0]) > maxRepository || !store.ValidRepository(values[0]) {
		return "", errors.New("repo is not one owner/name repository")
	}
	return values[0], nil
}

// setAutoMerge serves POST /api/auto-merge. Setting the switch is this
// surface's other write, gated as the peak mode's is: a JSON body names the
// setting and nothing else, and the write reaches the one document its store
// holds.
func (d Deps) setAutoMerge(w http.ResponseWriter, r *http.Request) {
	if d.AutoMerge == nil {
		http.Error(w, "the auto-merge switch needs a store", http.StatusServiceUnavailable)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "the auto-merge switch is set with a JSON body", http.StatusUnsupportedMediaType)
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
		http.Error(w, "the request body is not JSON saying whether auto-merge is enabled", http.StatusBadRequest)
		return
	}
	if err := d.AutoMerge.SetEnabled(r.Context(), *body.Enabled, time.Now()); err != nil {
		d.Logger.Error("autoMergeSwitchNotSet", "err", err.Error())
		http.Error(w, "setting the auto-merge switch", http.StatusInternalServerError)
		return
	}
	d.Logger.Info("autoMergeSwitchSet", "enabled", *body.Enabled)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Enabled bool `json:"enabled"`
	}{*body.Enabled})
}

// measuredShown is how many measured merges the autonomy view reads, newest
// first: enough for the tiles, the rolling series, the split by size, model and
// repository a page draws, and the list of every PR behind them. A repository's
// scoped figures filter this same read, so they cover only its merges among these.
const measuredShown = 200

// autonomyResponse is the autonomy endpoint's wire shape: whether auto-merge is
// on, with the rate's verdict and the reason, and the rewrite figures of the
// measured merges and the open runner PRs, or of one repository's when the
// request names it. It carries no ticket text and no credential — the evidence
// is counts, PR numbers and links, run ids and repository names — and no field
// of it sets anything; the switch is set through its own endpoint.
type autonomyResponse struct {
	// AutoMerge is the owner's settings, which gate auto-merge, beside the rate, which does not.
	AutoMerge autoMergeState `json:"auto_merge"`
	// AutoMergeProjects is auto-merge's state for each repository with a saved choice, by name; one it leaves out is off.
	AutoMergeProjects []projectAutoMerge `json:"auto_merge_projects"`
	// Rewrite is the measured merges' own figures and the open PRs', the rates a
	// page draws, or one repository's alone when the request names it.
	Rewrite rewriteView `json:"rewrite"`
	// RepoRate is the named repository's own rate; omitted when the request names none.
	RepoRate *repoRate `json:"repo_rate,omitempty"`
}

// repoRate is one repository's rewrite rate over its own trailing merged PRs,
// read by the rule the pooled rate is. It gates nothing: auto-merge reads the
// pooled rate alone.
type repoRate struct {
	// RateValue is the trailing rate as the view prints it.
	RateValue string `json:"rate_value"`
	// Window is how many trailing merged PRs the rate covers.
	Window int `json:"window"`
	// RateReason is where the rate sits against the guideline, or which condition stopped it being computed.
	RateReason string `json:"rate_reason"`
}

// renderAutonomy renders the auto-merge state and the rewrite figures of the
// measured merges and the open PRs as JSON. The rate and the figures drawn beside
// it cover every measured merge, whoever merged it. A repo scopes the figures,
// open PRs included, to that repository and adds its own rate, and never scopes
// the auto-merge rate, which reads every merge given.
func renderAutonomy(samples []dispatcher.Sample, open []dispatcher.OpenRewrite, repo string, setting store.AutoMergeSetting, readErr error) autonomyResponse {
	out := autonomyResponse{
		AutoMerge:         renderAutoMerge(samples, setting, readErr),
		AutoMergeProjects: renderProjectAutoMerge(setting, readErr),
	}
	shown, shownOpen := samples, open
	if repo != "" {
		shown, shownOpen = dispatcher.ForRepo(samples, repo), openRewritesOfRepo(open, repo)
		out.RepoRate = renderRepoRate(shown)
	}
	out.Rewrite = renderRewrite(shown, shownOpen)
	return out
}

// renderRepoRate renders one repository's merged PRs, newest first, as its own
// trailing rate.
func renderRepoRate(samples []dispatcher.Sample) *repoRate {
	rate := dispatcher.AutoMergeOn(dispatcher.Evidence{Trailing: samples})
	return &repoRate{RateValue: rate.RateText(), Window: dispatcher.TrailingPRs, RateReason: rate.Reason}
}

// autoMergeState is the owner's auto-merge settings beside the rewrite rate's
// standing, computed here so the page decides nothing: auto-merge is on while the
// switch is on and readable, at least one repository's choice is on and no escaped
// PR holds it. The rate is shown against the 20% guideline and holds nothing.
type autoMergeState struct {
	// SwitchOn is the owner's setting, on while no document is stored.
	SwitchOn bool `json:"switch_on"`
	// RateValue is the trailing rate as the view prints it.
	RateValue string `json:"rate_value"`
	// Guideline is the fixed figure the rate is shown against, as the view prints
	// it: 20%. It blocks nothing.
	Guideline string `json:"guideline"`
	// Window is how many trailing merged PRs the rate covers.
	Window int `json:"window"`
	// Effective is whether any repository's pull requests can merge themselves: the
	// switch on and readable, a repository's choice on, no escaped PR holding it.
	Effective bool `json:"effective"`
	// Reason is the first thing that turns auto-merge off: unreadable settings, an
	// escaped PR, the switch off, or no repository's choice being on.
	Reason string `json:"reason"`
	// FrontEndOff names, in name order, the repositories whose front-end changes
	// wait for the owner.
	FrontEndOff []string `json:"front_end_off"`
	// RateReason is the rate's own reason: whether it was read, where it sits
	// against the guideline, or which condition stopped it being computed.
	RateReason string `json:"rate_reason"`
	// EscapedPR, EscapedRepo, EscapedBy and EscapedReason name the auto-merged PR
	// that escaped the owner's reading, zero and empty while none holds.
	EscapedPR     int    `json:"escaped_pr"`
	EscapedRepo   string `json:"escaped_repo"`
	EscapedBy     int    `json:"escaped_by"`
	EscapedReason string `json:"escaped_reason"`
	// EscapeDays is how many days after an auto-merge a revert or a fix still
	// counts as an escape.
	EscapeDays int `json:"escape_days"`
}

// renderAutoMerge renders the auto-merge settings beside the rewrite rate's
// standing over the merged PRs, each computed here so the page decides
// nothing.
func renderAutoMerge(samples []dispatcher.Sample, setting store.AutoMergeSetting, readErr error) autoMergeState {
	rate := dispatcher.AutoMergeOn(dispatcher.Evidence{Trailing: samples})
	effective, reason := autoMergeEffective(setting, readErr, setting.AnyRepositoryOn())
	return autoMergeState{
		SwitchOn:      setting.Enabled && readErr == nil,
		RateValue:     rate.RateText(),
		Guideline:     rateText(dispatcher.RateGuideline),
		Window:        dispatcher.TrailingPRs,
		Effective:     effective,
		Reason:        reason,
		FrontEndOff:   frontEndOff(setting, readErr),
		RateReason:    rate.Reason,
		EscapedPR:     setting.Escaped.PR,
		EscapedRepo:   setting.Escaped.Repo,
		EscapedBy:     setting.Escaped.By,
		EscapedReason: setting.Escaped.Reason,
		EscapeDays:    int(dispatcher.EscapeWindow / (24 * time.Hour)),
	}
}

// frontEndOff names the repositories whose front-end changes wait for the owner,
// in name order, empty when none or when the settings could not be read.
func frontEndOff(setting store.AutoMergeSetting, readErr error) []string {
	if readErr != nil {
		return []string{}
	}
	off := make([]string, 0, len(setting.FrontEnd))
	for _, repository := range slices.Sorted(maps.Keys(setting.FrontEnd)) {
		if !setting.FrontEnd[repository] {
			off = append(off, repository)
		}
	}
	return off
}

// frontEndOffListed names the listed projects whose front-end changes wait for
// the owner, in name order, using the unseeded default before the seed runs.
func frontEndOffListed(setting store.AutoMergeSetting, listed []dispatcher.PhaseProject, frontEndPaths ...string) []string {
	paths, known := "", false
	if len(frontEndPaths) > 0 {
		paths, known = frontEndPaths[0], true
	}
	off := make([]string, 0, len(listed))
	for _, project := range listed {
		key := strings.ToLower(project.Repository)
		if !setting.FrontEndChoiceOn(project.Repository, paths, known) {
			off = append(off, key)
		}
	}
	slices.Sort(off)
	return off
}

// autoMergeEffective reports whether auto-merge is on where chosen is whether the
// repositories asked about have their choice on, and the first thing that turns it off.
func autoMergeEffective(setting store.AutoMergeSetting, readErr error, chosen bool) (bool, string) {
	// The escape latch is named before the switch, as pr-meta and the inbox
	// name it: the latch is the fact that holds auto-merge off until the owner
	// switches it on again, whether or not the switch is already off.
	switch {
	case readErr != nil:
		return false, dispatcher.AutoMergeReasonSwitchUnread
	case setting.Escaped.PR > 0:
		return false, dispatcher.AutoMergeReasonEscaped
	case !setting.Enabled:
		return false, dispatcher.AutoMergeReasonSwitchOff
	case !chosen:
		return false, dispatcher.AutoMergeReasonRepositoryOff
	}
	return true, dispatcher.AutoMergeReasonOn
}

// projectAutoMerge is auto-merge's state for one repository.
type projectAutoMerge struct {
	// Repository is the lower-case owner/name.
	Repository string `json:"repository"`
	// Effective is whether this repository's pull requests can merge themselves.
	Effective bool `json:"effective"`
	// Reason is autoMergeState's Reason read for this repository alone.
	Reason string `json:"reason"`
}

// renderProjectAutoMerge renders the state of every repository with a saved
// choice, in name order, and an empty list when there is none.
func renderProjectAutoMerge(setting store.AutoMergeSetting, readErr error) []projectAutoMerge {
	out := make([]projectAutoMerge, 0, len(setting.Repositories))
	for _, repository := range slices.Sorted(maps.Keys(setting.Repositories)) {
		effective, reason := autoMergeEffective(setting, readErr, setting.RepositoryOn(repository))
		out = append(out, projectAutoMerge{Repository: repository, Effective: effective, Reason: reason})
	}
	return out
}

// autoMergeReading reads the owner's auto-merge settings, returning the stored
// ones and why they could not be read. A settings read that fails is logged and
// holds auto-merge off, so the view never reports it on from what nobody read.
func (d Deps) autoMergeReading(ctx context.Context) (store.AutoMergeSetting, error) {
	if d.AutoMerge == nil {
		return store.AutoMergeSetting{}, errors.New("the surface holds no auto-merge store")
	}
	setting, err := d.AutoMerge.Read(ctx)
	if err != nil {
		d.Logger.Warn("autoMergeSettingsUnread", "err", err.Error())
	}
	return setting, err
}
