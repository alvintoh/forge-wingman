package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// RemoveRuns records the owner's request to remove a running build, at the
// attempt the page showed.
type RemoveRuns interface {
	RecordRemove(ctx context.Context, id string, attempt int, by string, at time.Time) (string, error)
}

// refusedNotRunning answers a removal of a run that holds no slot, with status 409.
const refusedNotRunning = "not-running"

// maxRemoveBodyBytes bounds a removal's body, which names one attempt.
const maxRemoveBodyBytes = 1 << 10

// removeStatus is the remove endpoint's answer: the request it recorded, or how
// an earlier one stands.
type removeStatus struct {
	Status string `json:"status"`
}

// removeRefusal is the remove endpoint's answer to a run it will not remove.
type removeRefusal struct {
	Reason string `json:"reason"`
}

// removeRun serves POST /api/runs/{run}/remove: it records that the owner asked
// to remove a running build, then wakes the dispatcher, which puts the ticket on
// hold, cancels the GitHub run and frees the slot. This surface asks nothing of
// GitHub or Linear.
//
// The run comes from the path and the owner from the IAP assertion, never from
// the request body.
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
	// As in cancelRun: another site's page cannot send a JSON body without a preflight.
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "a removal is requested with a JSON body", http.StatusUnsupportedMediaType)
		return
	}
	var body struct {
		Attempt *int `json:"attempt"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRemoveBodyBytes)).Decode(&body); err != nil ||
		body.Attempt == nil || *body.Attempt < 0 {
		http.Error(w, "the request body is not JSON naming the attempt it saw", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), cancelTimeout)
	defer cancel()
	run := r.PathValue("run")
	status, err := d.Removes.RecordRemove(ctx, run, *body.Attempt, *owner, time.Now())
	switch {
	case err == nil:
		d.Logger.Info("ownerRemovedRun", "run", run, "attempt", *body.Attempt, "by", *owner, "status", status)
		if status == store.RemoveRequested {
			d.wakeForRemoval(ctx, run)
		}
		writeJSON(w, http.StatusOK, removeStatus{Status: status})
	case errors.Is(err, runner.ErrRecordNotFound):
		http.Error(w, "no such run", http.StatusNotFound)
	case errors.Is(err, store.ErrRunNotRunning):
		d.refuseRemoval(w, run, refusedNotRunning)
	case errors.Is(err, store.ErrAttemptMoved):
		d.refuseRemoval(w, run, refusedAttemptMoved)
	default:
		d.Logger.Error("ownerRemoveNotRecorded", "run", run, "err", err.Error())
		http.Error(w, "recording the removal", http.StatusInternalServerError)
	}
}

func (d Deps) refuseRemoval(w http.ResponseWriter, run, reason string) {
	d.Logger.Info("ownerRemoveRefused", "run", run, "reason", reason)
	writeJSON(w, http.StatusConflict, removeRefusal{Reason: reason})
}

// wakeForRemoval starts a poll so a recorded removal need not wait for the next
// scheduled one. The removal stands whether or not the wake is sent.
func (d Deps) wakeForRemoval(ctx context.Context, run string) {
	if d.Recheck.Waker == nil {
		return
	}
	if err := d.Recheck.Waker.Wake(ctx); err != nil {
		d.Logger.Warn("removalWakeFailed", "run", run, "err", err.Error())
	}
}
