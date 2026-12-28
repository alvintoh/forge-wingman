package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// maxPhaseName bounds the phase a start request names, which is stored as sent.
const maxPhaseName = 200

// maxLinearProjectName bounds the Linear project an add names, which is stored as sent.
const maxLinearProjectName = 200

// maxRepository is GitHub's longest owner (39) and name (100) around the "/".
const maxRepository = 140

// ProjectLister reads the owner's listed projects.
type ProjectLister interface {
	Listed(ctx context.Context) ([]dispatcher.PhaseProject, error)
}

// SnapshotReader reads the phase snapshots the dispatcher writes, keyed by
// lower-cased repository. The surface holds no Linear credential: Linear is
// read by the dispatcher alone.
type SnapshotReader interface {
	Snapshots(ctx context.Context) (map[string]dispatcher.PhaseSnapshot, error)
}

// ReachReader reads each repository's last read, keyed by lower-cased repository.
type ReachReader interface {
	Reads(ctx context.Context) (map[string]dispatcher.RepoReach, error)
}

// LoadReader reads each repository's queue load, keyed by lower-cased repository.
type LoadReader interface {
	RepoLoads(ctx context.Context) (map[string]store.RepoLoad, error)
}

// ActivityReader reads when a repository's newest run row was updated.
type ActivityReader interface {
	LastActivity(ctx context.Context, repository string) (time.Time, error)
}

// StartRequester records the owner's request to start a project's phase.
type StartRequester interface {
	RequestStart(ctx context.Context, repository, phase string, at time.Time) error
}

// PauseSetter sets whether a project's phase is paused.
type PauseSetter interface {
	Set(ctx context.Context, repository string, paused bool, at time.Time) error
}

// ProjectAdder lists a project under its repository, refusing one already listed.
type ProjectAdder interface {
	Add(ctx context.Context, linearProject, repository string, at time.Time) error
}

// ProjectRemover unlists the project under a repository, reporting false when
// none lists it.
type ProjectRemover interface {
	Remove(ctx context.Context, repository string) (bool, error)
}

// LinearNameReader reads the Linear project names the dispatcher last recorded.
type LinearNameReader interface {
	Names(ctx context.Context) ([]string, error)
}

// ProjectStores are the stores behind the projects endpoints; every one is
// needed, and a surface without them answers 503.
type ProjectStores struct {
	Projects  ProjectLister
	Snapshots SnapshotReader
	Reaches   ReachReader
	Loads     LoadReader
	Activity  ActivityReader
	Starts    StartRequester
	Pauses    PauseSetter
	Adds      ProjectAdder
	Removes   ProjectRemover
	Names     LinearNameReader
	Blockers  ClearBlockersSetter
}

func (p ProjectStores) ready() bool {
	return p.Projects != nil && p.Snapshots != nil && p.Reaches != nil && p.Loads != nil && p.Activity != nil &&
		p.Starts != nil && p.Pauses != nil && p.Adds != nil && p.Removes != nil && p.Names != nil && p.Blockers != nil
}

type projectReach struct {
	Status    dispatcher.ReachStatus `json:"status"`
	Reason    dispatcher.ReachReason `json:"reason,omitempty"`
	CheckedAt time.Time              `json:"checked_at,omitzero"`
}

type projectQueue struct {
	InFlight int `json:"in_flight"`
	Held     int `json:"held"`
}

type projectEntry struct {
	Repository    string    `json:"repository"`
	LinearProject string    `json:"linear_project"`
	AddedAt       time.Time `json:"added_at"`
	Paused        bool      `json:"paused"`
	// AutoMerge and FrontEnd are the project's saved choices, whatever the main
	// switch or an escaped pull request holds, and null when the choices cannot be read.
	AutoMerge     *bool                     `json:"auto_merge"`
	FrontEnd      *bool                     `json:"front_end"`
	ClearBlockers bool                      `json:"clear_blockers"`
	Reach         projectReach              `json:"reach"`
	Snapshot      *dispatcher.PhaseSnapshot `json:"snapshot"`
	Queue         projectQueue              `json:"queue"`
	LastActivity  time.Time                 `json:"last_activity,omitzero"`
	// SortKey is the later of the last activity and the time the project was added.
	SortKey          time.Time `json:"sort_key"`
	StartPhase       string    `json:"start_phase,omitempty"`
	StartRequestedAt time.Time `json:"start_requested_at,omitzero"`
	StartRefusal     string    `json:"start_refusal,omitempty"`
}

// projectsResponse lists every project, newest first by sort key; the view takes
// the first three and offers the Total behind "See all".
type projectsResponse struct {
	Total    int            `json:"total"`
	Projects []projectEntry `json:"projects"`
}

// projects serves GET /api/projects.
func (d Deps) projects(w http.ResponseWriter, r *http.Request) {
	if !d.Projects.ready() {
		http.Error(w, "the projects view needs its stores", http.StatusServiceUnavailable)
		return
	}
	out, err := d.readProjects(r.Context())
	if err != nil {
		d.Logger.Error("projectsNotRead", "err", err.Error())
		http.Error(w, "reading the projects", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (d Deps) readProjects(ctx context.Context) (projectsResponse, error) {
	listed, err := d.Projects.Projects.Listed(ctx)
	if err != nil {
		return projectsResponse{}, err
	}
	repositories := make([]string, len(listed))
	for i, p := range listed {
		repositories[i] = p.Repository
	}
	d.seedFrontEndChoices(ctx, repositories)
	snapshots, err := d.Projects.Snapshots.Snapshots(ctx)
	if err != nil {
		return projectsResponse{}, err
	}
	reaches, err := d.Projects.Reaches.Reads(ctx)
	if err != nil {
		return projectsResponse{}, err
	}
	loads, err := d.Projects.Loads.RepoLoads(ctx)
	if err != nil {
		return projectsResponse{}, err
	}
	setting, settingErr := d.autoMergeReading(ctx)
	out := projectsResponse{Total: len(listed), Projects: make([]projectEntry, 0, len(listed))}
	for _, p := range listed {
		key := strings.ToLower(p.Repository)
		activity, err := d.Projects.Activity.LastActivity(ctx, p.Repository)
		if err != nil {
			return projectsResponse{}, err
		}
		entry := projectEntry{
			Repository: p.Repository, LinearProject: p.LinearProject, AddedAt: p.AddedAt, Paused: p.Paused,
			AutoMerge: autoMergeChoice(setting, settingErr, p.Repository), FrontEnd: d.frontEndChoiceFor(setting, settingErr, p.Repository), ClearBlockers: p.ClearBlockers,
			Reach: reachOf(reaches, key, p.AddedAt), LastActivity: activity,
			Queue:      projectQueue{InFlight: loads[key].InFlight, Held: loads[key].Held},
			SortKey:    later(activity, p.AddedAt),
			StartPhase: p.StartPhase, StartRequestedAt: p.StartRequestedAt, StartRefusal: p.StartRefusal,
		}
		if snap, ok := snapshots[key]; ok {
			entry.Snapshot = withLists(snap)
		}
		out.Projects = append(out.Projects, entry)
	}
	slices.SortStableFunc(out.Projects, func(a, b projectEntry) int { return b.SortKey.Compare(a.SortKey) })
	return out, nil
}

// withLists gives the snapshot's lists to the page as arrays: Firestore reads an empty
// array back as nil, which would encode as null and which the page cannot take.
func withLists(snap dispatcher.PhaseSnapshot) *dispatcher.PhaseSnapshot {
	if snap.Phases == nil {
		snap.Phases = []dispatcher.PhaseProgress{}
	}
	if snap.InFlight == nil {
		snap.InFlight = []dispatcher.PhaseTicket{}
	}
	if snap.Eligible == nil {
		snap.Eligible = []string{}
	}
	if snap.AlsoStarts == nil {
		snap.AlsoStarts = []string{}
	}
	if snap.Waiting == nil {
		snap.Waiting = []dispatcher.WaitingTicket{}
	}
	return &snap
}

// reachOf reads the record kept for key against when the project was added.
func reachOf(reaches map[string]dispatcher.RepoReach, key string, addedAt time.Time) projectReach {
	var record *dispatcher.RepoReach
	if r, ok := reaches[key]; ok {
		record = &r
	}
	out := projectReach{Status: dispatcher.ReachState(record, addedAt)}
	if record != nil {
		out.Reason, out.CheckedAt = record.Reason, record.CheckedAt
	}
	return out
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// startProject serves POST /api/projects/start. It records a request and
// delegates nothing: the dispatcher re-reads Linear on its next poll and
// delegates only if the phase is still the one named here. Like the other writes
// it requires a JSON body, which a page that is not the surface cannot send
// cross-origin without a preflight.
func (d Deps) startProject(w http.ResponseWriter, r *http.Request) {
	if !d.Projects.ready() {
		http.Error(w, "the projects view needs its stores", http.StatusServiceUnavailable)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "a phase is started with a JSON body", http.StatusUnsupportedMediaType)
		return
	}
	var body struct {
		Repository string `json:"repository"`
		Phase      string `json:"phase"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !store.ValidRepository(body.Repository) ||
		strings.TrimSpace(body.Phase) == "" || len(body.Phase) > maxPhaseName {
		http.Error(w, "the request body is not JSON naming a repository and a phase", http.StatusBadRequest)
		return
	}
	code, msg, err := d.checkStart(r.Context(), body.Repository, body.Phase)
	switch {
	case err != nil:
		d.Logger.Error("projectStartNotChecked", "repo", body.Repository, "err", err.Error())
		http.Error(w, "checking the project", http.StatusInternalServerError)
		return
	case code != 0:
		http.Error(w, msg, code)
		return
	}
	switch err := d.Projects.Starts.RequestStart(r.Context(), body.Repository, body.Phase, time.Now()); {
	case errors.Is(err, store.ErrRepositoryNotListed):
		http.Error(w, "no listed project names that repository", http.StatusNotFound)
		return
	case err != nil:
		d.Logger.Error("projectStartNotRequested", "repo", body.Repository, "err", err.Error())
		http.Error(w, "requesting the start", http.StatusInternalServerError)
		return
	}
	d.Logger.Info("projectStartRequested", "repo", body.Repository, "phase", body.Phase)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(struct {
		Repository string `json:"repository"`
		Phase      string `json:"phase"`
	}{body.Repository, body.Phase})
}

// checkStart is the status and message refusing a start, or zero when it may be
// requested: the project must be listed (404), its repository readable and the
// phase still the snapshot's current one (409).
func (d Deps) checkStart(ctx context.Context, repository, phase string) (int, string, error) {
	listed, err := d.Projects.Projects.Listed(ctx)
	if err != nil {
		return 0, "", err
	}
	i := slices.IndexFunc(listed, func(p dispatcher.PhaseProject) bool { return strings.EqualFold(p.Repository, repository) })
	if i < 0 {
		return http.StatusNotFound, "no listed project names that repository", nil
	}
	key := strings.ToLower(repository)
	reaches, err := d.Projects.Reaches.Reads(ctx)
	if err != nil {
		return 0, "", err
	}
	if reach := reachOf(reaches, key, listed[i].AddedAt); reach.Status != dispatcher.ReachReachable {
		if reach.Status == dispatcher.ReachChecking {
			return http.StatusConflict, "the repository has not been checked yet", nil
		}
		return http.StatusConflict, "the dispatcher cannot read the repository", nil
	}
	snapshots, err := d.Projects.Snapshots.Snapshots(ctx)
	if err != nil {
		return 0, "", err
	}
	switch snap, ok := snapshots[key]; {
	case !ok || snap.Unreadable:
		return http.StatusConflict, "the project's phases have not been read", nil
	case snap.Current != phase:
		return http.StatusConflict, "the current phase is no longer the one named", nil
	}
	return 0, "", nil
}

// stopProject serves POST /api/projects/stop.
func (d Deps) stopProject(w http.ResponseWriter, r *http.Request) { d.setPause(w, r, true) }

// resumeProject serves POST /api/projects/resume.
func (d Deps) resumeProject(w http.ResponseWriter, r *http.Request) { d.setPause(w, r, false) }

// setPause writes the project's pause for a stop or a resume. Repeating one is
// not an error: the write sets a value and does not toggle it.
func (d Deps) setPause(w http.ResponseWriter, r *http.Request, paused bool) {
	if !d.Projects.ready() {
		http.Error(w, "the projects view needs its stores", http.StatusServiceUnavailable)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "a pause is set with a JSON body", http.StatusUnsupportedMediaType)
		return
	}
	var body struct {
		Repository string `json:"repository"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !store.ValidRepository(body.Repository) {
		http.Error(w, "the request body is not JSON naming a repository", http.StatusBadRequest)
		return
	}
	switch err := d.Projects.Pauses.Set(r.Context(), body.Repository, paused, time.Now()); {
	case errors.Is(err, store.ErrRepositoryNotListed):
		http.Error(w, "no listed project names that repository", http.StatusNotFound)
		return
	case err != nil:
		d.Logger.Error("projectPauseNotSet", "repo", body.Repository, "paused", paused, "err", err.Error())
		http.Error(w, "setting the pause", http.StatusInternalServerError)
		return
	}
	d.Logger.Info("projectPauseSet", "repo", body.Repository, "paused", paused)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(struct {
		Repository string `json:"repository"`
	}{body.Repository})
}

// linearProjectListed reports whether a listed project already carries the Linear
// project's name; Linear names are compared without regard to case.
func linearProjectListed(listed []dispatcher.PhaseProject, name string) bool {
	return slices.ContainsFunc(listed, func(p dispatcher.PhaseProject) bool { return strings.EqualFold(p.LinearProject, name) })
}

type optionsResponse struct {
	Names []string `json:"names"`
}

// projectOptions serves GET /api/projects/options: the Linear project names the
// dispatcher last recorded, less those that already have a listed repository.
func (d Deps) projectOptions(w http.ResponseWriter, r *http.Request) {
	if !d.Projects.ready() {
		http.Error(w, "the projects view needs its stores", http.StatusServiceUnavailable)
		return
	}
	out, err := d.readOptions(r.Context())
	if err != nil {
		d.Logger.Error("projectOptionsNotRead", "err", err.Error())
		http.Error(w, "reading the Linear projects", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (d Deps) readOptions(ctx context.Context) (optionsResponse, error) {
	names, err := d.Projects.Names.Names(ctx)
	if err != nil {
		return optionsResponse{}, err
	}
	listed, err := d.Projects.Projects.Listed(ctx)
	if err != nil {
		return optionsResponse{}, err
	}
	out := optionsResponse{Names: make([]string, 0, len(names))}
	for _, name := range names {
		if !linearProjectListed(listed, name) {
			out.Names = append(out.Names, name)
		}
	}
	return out, nil
}

// addProject serves POST /api/projects/add. It lists the project and nothing
// else: the dispatcher reads the repository on its next poll, so the project
// reads checking until then. The check that the Linear project has no listed
// repository reads and then writes, so two adds in the same instant can both pass.
func (d Deps) addProject(w http.ResponseWriter, r *http.Request) {
	if !d.Projects.ready() {
		http.Error(w, "the projects view needs its stores", http.StatusServiceUnavailable)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "a project is added with a JSON body", http.StatusUnsupportedMediaType)
		return
	}
	var body struct {
		LinearProject string `json:"linear_project"`
		Repository    string `json:"repository"`
	}
	err := json.NewDecoder(r.Body).Decode(&body)
	// The name is trimmed before it is compared and stored, so a padded " Roadmap " is the listed
	// "Roadmap" and cannot slip past the conflict check; a padded repository is refused as not owner/name.
	linearProject := strings.TrimSpace(body.LinearProject)
	if err != nil || !store.ValidRepository(body.Repository) || len(body.Repository) > maxRepository ||
		linearProject == "" || len(linearProject) > maxLinearProjectName {
		http.Error(w, "the request body is not JSON naming a Linear project and an owner/name repository", http.StatusBadRequest)
		return
	}
	listed, err := d.Projects.Projects.Listed(r.Context())
	if err != nil {
		d.Logger.Error("projectAddNotChecked", "repo", body.Repository, "err", err.Error())
		http.Error(w, "checking the listed projects", http.StatusInternalServerError)
		return
	}
	if linearProjectListed(listed, linearProject) {
		http.Error(w, "that Linear project already has a listed repository", http.StatusConflict)
		return
	}
	switch err := d.Projects.Adds.Add(r.Context(), linearProject, body.Repository, time.Now()); {
	case errors.Is(err, store.ErrRepositoryListed):
		http.Error(w, "that repository is already listed", http.StatusConflict)
		return
	case err != nil:
		d.Logger.Error("projectAddNotMade", "repo", body.Repository, "err", err.Error())
		http.Error(w, "adding the project", http.StatusInternalServerError)
		return
	}
	d.Logger.Info("projectAdded", "repo", body.Repository)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(struct {
		LinearProject string `json:"linear_project"`
		Repository    string `json:"repository"`
	}{linearProject, body.Repository})
}

// removeProject serves POST /api/projects/remove. It unlists the project as
// `runner project-remove` does, and its pause and clear-blockers setting go with it; the dispatcher then
// holds the project's queued runs until it is listed again, and a run already
// claimed runs to its end.
func (d Deps) removeProject(w http.ResponseWriter, r *http.Request) {
	if !d.Projects.ready() {
		http.Error(w, "the projects view needs its stores", http.StatusServiceUnavailable)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "a project is removed with a JSON body", http.StatusUnsupportedMediaType)
		return
	}
	var body struct {
		Repository string `json:"repository"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Repository) > maxRepository || !store.ValidRepository(body.Repository) {
		http.Error(w, "the request body is not JSON naming a repository", http.StatusBadRequest)
		return
	}
	removed, err := d.Projects.Removes.Remove(r.Context(), body.Repository)
	switch {
	case err != nil:
		d.Logger.Error("projectRemoveNotMade", "repo", body.Repository, "err", err.Error())
		http.Error(w, "removing the project", http.StatusInternalServerError)
		return
	case !removed:
		http.Error(w, "no listed project names that repository", http.StatusNotFound)
		return
	}
	d.Logger.Info("projectRemoved", "repo", body.Repository)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(struct {
		Repository string `json:"repository"`
	}{body.Repository})
}
