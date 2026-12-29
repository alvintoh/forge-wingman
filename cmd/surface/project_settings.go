package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// ClearBlockersSetter sets whether a listed project's blockers start by
// themselves and its merged tickets are marked Done.
type ClearBlockersSetter interface {
	SetClearBlockers(ctx context.Context, repository string, clearBlockers bool) error
}

// projectSettings is what a settings request names; a nil setting is not named.
type projectSettings struct {
	repository    string
	autoMerge     *bool
	clearBlockers *bool
}

// projectSettingsResponse is the settings endpoint's wire shape: both saved
// values, whichever the request named.
type projectSettingsResponse struct {
	Repository string `json:"repository"`
	// AutoMerge is null when the saved choices cannot be read.
	AutoMerge     *bool `json:"auto_merge"`
	ClearBlockers bool  `json:"clear_blockers"`
}

// setProjectSettings serves POST /api/projects/settings. It saves only the
// settings the body names. They live in two documents, so when one save fails the
// other may stand, and the request can be sent again: each save sets a value.
func (d Deps) setProjectSettings(w http.ResponseWriter, r *http.Request) {
	if !d.Projects.ready() || d.AutoMerge == nil {
		http.Error(w, "the project settings need their stores", http.StatusServiceUnavailable)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "a project's settings are set with a JSON body", http.StatusUnsupportedMediaType)
		return
	}
	named, err := decodeProjectSettings(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	listed, err := d.Projects.Projects.Listed(r.Context())
	if err != nil {
		d.Logger.Error("projectSettingsNotChecked", "repo", named.repository, "err", err.Error())
		http.Error(w, "checking the project", http.StatusInternalServerError)
		return
	}
	// The auto-merge choices are kept apart from the listed projects, so their
	// store cannot refuse a repository no project lists.
	i := slices.IndexFunc(listed, func(p dispatcher.PhaseProject) bool { return strings.EqualFold(p.Repository, named.repository) })
	if i < 0 {
		http.Error(w, "no listed project names that repository", http.StatusNotFound)
		return
	}
	project := listed[i]
	if named.clearBlockers != nil {
		switch err := d.Projects.Blockers.SetClearBlockers(r.Context(), project.Repository, *named.clearBlockers); {
		case errors.Is(err, store.ErrRepositoryNotListed):
			http.Error(w, "no listed project names that repository", http.StatusNotFound)
			return
		case err != nil:
			d.Logger.Error("projectClearBlockersNotSet", "repo", project.Repository, "err", err.Error())
			http.Error(w, "setting whether blockers are cleared", http.StatusInternalServerError)
			return
		}
		project.ClearBlockers = *named.clearBlockers
		d.Logger.Info("projectClearBlockersSet", "repo", project.Repository, "clear_blockers", project.ClearBlockers)
	}
	autoMerge := named.autoMerge
	if autoMerge != nil {
		if err := d.AutoMerge.SetRepositoryEnabled(r.Context(), project.Repository, *autoMerge); err != nil {
			d.Logger.Error("projectAutoMergeNotSet", "repo", project.Repository, "err", err.Error())
			http.Error(w, "setting the project's auto-merge", http.StatusInternalServerError)
			return
		}
		d.Logger.Info("projectAutoMergeSet", "repo", project.Repository, "auto_merge", *autoMerge)
	} else {
		setting, readErr := d.autoMergeReading(r.Context())
		autoMerge = autoMergeChoice(setting, readErr, project.Repository)
	}
	writeJSON(w, http.StatusOK, projectSettingsResponse{
		Repository: project.Repository, AutoMerge: autoMerge, ClearBlockers: project.ClearBlockers,
	})
}

// decodeProjectSettings reads one JSON object naming an owner/name repository and
// at least one setting. Its errors are written to be answered with.
func decodeProjectSettings(body io.Reader) (projectSettings, error) {
	// A raw value keeps a null apart from a setting the body does not name.
	var fields struct {
		Repository    string          `json:"repository"`
		AutoMerge     json.RawMessage `json:"auto_merge"`
		ClearBlockers json.RawMessage `json:"clear_blockers"`
	}
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&fields); err != nil || !errors.Is(dec.Decode(&struct{}{}), io.EOF) {
		return projectSettings{}, errors.New("the request body is not one JSON object naming a repository, auto_merge and clear_blockers alone")
	}
	if len(fields.Repository) > maxRepository || !store.ValidRepository(fields.Repository) {
		return projectSettings{}, errors.New("repository is not owner/name")
	}
	autoMerge, autoMergeErr := settingOf(fields.AutoMerge)
	clearBlockers, clearBlockersErr := settingOf(fields.ClearBlockers)
	switch {
	case autoMergeErr != nil || clearBlockersErr != nil:
		return projectSettings{}, errors.New("auto_merge and clear_blockers are each true or false")
	case autoMerge == nil && clearBlockers == nil:
		return projectSettings{}, errors.New("the request names neither auto_merge nor clear_blockers")
	}
	return projectSettings{repository: fields.Repository, autoMerge: autoMerge, clearBlockers: clearBlockers}, nil
}

// autoMergeChoice is repository's saved auto-merge choice, false when none was
// ever saved and nil when the choices could not be read.
func autoMergeChoice(setting store.AutoMergeSetting, readErr error, repository string) *bool {
	if readErr != nil {
		return nil
	}
	on := setting.RepositoryOn(repository)
	return &on
}

// settingOf reads a setting's raw value, nil when the body does not name it.
func settingOf(raw json.RawMessage) (*bool, error) {
	if raw == nil {
		return nil, nil
	}
	var on *bool
	if err := json.Unmarshal(raw, &on); err != nil {
		return nil, err
	}
	if on == nil {
		return nil, errors.New("null is not a boolean")
	}
	return on, nil
}
