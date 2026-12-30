package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// RemoveRuns records the owner's request to take a running run off the
// running list; the dispatcher does the stopping and the hold.
type RemoveRuns interface {
	RecordRemove(ctx context.Context, id, by string, at time.Time) (string, error)
}

// removeTimeout bounds one removal request.
const removeTimeout = 10 * time.Second

// The refusal the removal endpoint gives a run that is not in the running list.
const refusedNotRunning = "not-running"

// removeStatus is the removal endpoint's answer: the request's state, or that
// it was already recorded or the run already removed.
type removeStatus struct {
	Status string `json:"status"`
}

// removeRefusal is the removal endpoint's answer to a run it will not remove.
type removeRefusal struct {
	Reason string `json:"reason"`
}

// removeRun serves POST /api/runs/{run}/remove: it records the owner's request
// to remove the run from the running list, so the dispatcher cancels its
// workflow, holds its ticket and frees its slot. The web app reaches GitHub
// only through the dispatcher; the request itself changes nothing on GitHub.
func (d Deps) removeRun(w http.ResponseWriter, r *http.Request) {
	owner := requestEmail(r)
	if owner == nil || *owner == "" {
		http.Error(w, "a removal is made by a signed-in owner", http.StatusUnauthorized)
		return
	}
	if d.Removes == nil {
		http.Error(w, "removing needs a run store", http.StatusServiceUnavailable)
		return
	}
	// A JSON body is what a page other than this one cannot send cross-origin
	// without a preflight, so it keeps a cross-site form post from removing a
	// run with the session cookie IAP establishes.
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "a removal is requested with a JSON body", http.StatusUnsupportedMediaType)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), removeTimeout)
	defer cancel()
	run := r.PathValue("run")
	status, err := d.Removes.RecordRemove(ctx, run, *owner, time.Now())
	switch {
	case err == nil:
		d.Logger.Info("ownerRemovalRecorded", "run", run, "by", *owner, "status", status)
		writeJSON(w, http.StatusOK, removeStatus{Status: status})
	case errors.Is(err, runner.ErrRecordNotFound):
		http.Error(w, "no such run", http.StatusNotFound)
	case errors.Is(err, store.ErrRunNotRunning):
		d.Logger.Info("ownerRemovalRefused", "run", run, "reason", refusedNotRunning)
		writeJSON(w, http.StatusConflict, removeRefusal{Reason: refusedNotRunning})
	default:
		d.Logger.Error("ownerRemovalNotRecorded", "run", run, "err", err.Error())
		http.Error(w, "recording the removal", http.StatusInternalServerError)
	}
}
