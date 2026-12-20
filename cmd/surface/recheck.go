package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/webhook"
)

// recheckWakeTimeout bounds the wake: its record and the run request together.
const recheckWakeTimeout = 10 * time.Second

// recheckPendingFor is how long a wake no poll has answered counts as pending;
// an older one is stale and a recheck wakes again.
const recheckPendingFor = 5 * time.Minute

// Waker starts one dispatcher poll.
type Waker interface {
	Wake(ctx context.Context) error
}

// PollTimesReader reads when the dispatcher last polled and was last asked to.
type PollTimesReader interface {
	Times(ctx context.Context) (dispatcher.PollTimes, error)
}

// Recheck wakes the dispatcher so it reads every repository again with its own
// token. Without a Waker the recheck route answers 503.
type Recheck struct {
	Waker Waker
	Polls PollTimesReader
	// Now is the clock a wake is timed by; nil is time.Now.
	Now func() time.Time
}

func (c Recheck) ready() bool {
	return c.Waker != nil && c.Polls != nil
}

func (c Recheck) now() time.Time {
	if c.Now == nil {
		return time.Now()
	}
	return c.Now()
}

// recheckResponse is the recheck endpoint's wire shape: whether this request
// woke the dispatcher, whether a wake was already pending, and when the wake
// was asked for, so a reach checked after it is the dispatcher's answer.
type recheckResponse struct {
	Woke    bool      `json:"woke"`
	Pending bool      `json:"pending,omitempty"`
	WakeAt  time.Time `json:"wake_at,omitzero"`
}

// recheckProjects serves POST /api/projects/recheck. It wakes the dispatcher
// only while a listed project is not reachable and no wake is pending, and
// reads nothing from GitHub itself. Like the other writes it requires a JSON
// content type, which a page that is not the surface cannot send cross-origin
// without a preflight.
func (d Deps) recheckProjects(w http.ResponseWriter, r *http.Request) {
	if !d.Projects.ready() || !d.Recheck.ready() {
		http.Error(w, "the recheck needs its stores and the dispatcher's run endpoint", http.StatusServiceUnavailable)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "a recheck is requested with a JSON content type", http.StatusUnsupportedMediaType)
		return
	}
	ctx := r.Context()
	unreachable, err := d.anyUnreachable(ctx)
	if err != nil {
		d.Logger.Error("recheckNotRead", "err", err.Error())
		http.Error(w, "reading the projects", http.StatusInternalServerError)
		return
	}
	if !unreachable {
		writeJSON(w, http.StatusOK, recheckResponse{})
		return
	}
	times, err := d.Recheck.Polls.Times(ctx)
	if err != nil {
		d.Logger.Error("recheckNotRead", "err", err.Error())
		http.Error(w, "reading the poll times", http.StatusInternalServerError)
		return
	}
	at := d.Recheck.now()
	if times.WakeRequested.After(times.LastPoll) && at.Sub(times.WakeRequested) < recheckPendingFor {
		writeJSON(w, http.StatusOK, recheckResponse{Pending: true, WakeAt: times.WakeRequested})
		return
	}
	wakeCtx, cancel := context.WithTimeout(ctx, recheckWakeTimeout)
	defer cancel()
	switch err := d.Recheck.Waker.Wake(wakeCtx); {
	case errors.Is(err, webhook.ErrWakeNotRecorded):
		d.Logger.Warn("recheckWakeNotRecorded", "err", err.Error())
	case err != nil:
		d.Logger.Error("recheckWakeFailed", "err", err.Error())
		http.Error(w, "waking the dispatcher", http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, recheckResponse{Woke: true, WakeAt: at})
}

// anyUnreachable reports whether a listed project's reach, read as the projects
// view reads it, is anything but reachable.
func (d Deps) anyUnreachable(ctx context.Context) (bool, error) {
	listed, err := d.Projects.Projects.Listed(ctx)
	if err != nil {
		return false, err
	}
	if len(listed) == 0 {
		return false, nil
	}
	reaches, err := d.Projects.Reaches.Reads(ctx)
	if err != nil {
		return false, err
	}
	for _, p := range listed {
		if reachOf(reaches, strings.ToLower(p.Repository), p.AddedAt).Status != dispatcher.ReachReachable {
			return true, nil
		}
	}
	return false, nil
}
