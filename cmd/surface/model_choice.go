package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// ModelChoiceStore reads and sets the owner's model for each phase.
type ModelChoiceStore interface {
	Value(ctx context.Context) (runner.ModelChoice, []runner.Phase, error)
	Set(ctx context.Context, models map[runner.Phase]string, at time.Time) error
}

// modelChoiceResponse is the model-choice endpoint's wire shape.
type modelChoiceResponse struct {
	Plan    string   `json:"plan"`
	Build   string   `json:"build"`
	Review  string   `json:"review"`
	Options []string `json:"options"`
	// Invalid names the phases whose stored model is no longer a valid choice.
	Invalid []string `json:"invalid"`
}

// writeModelChoice answers with the choice and the models it may be set to.
func writeModelChoice(w http.ResponseWriter, c runner.ModelChoice, invalid []runner.Phase) {
	names := []string{}
	for _, p := range invalid {
		names = append(names, string(p))
	}
	writeJSON(w, http.StatusOK, modelChoiceResponse{Plan: c.Plan, Build: c.Build, Review: c.Review, Options: runner.ChoiceModels(), Invalid: names})
}

// modelChoice serves GET /api/model-choice: each phase's saved model, or its default.
func (d Deps) modelChoice(w http.ResponseWriter, r *http.Request) {
	if d.ModelChoice == nil {
		http.Error(w, "the model choice needs a store", http.StatusServiceUnavailable)
		return
	}
	c, invalid, err := d.ModelChoice.Value(r.Context())
	if err != nil {
		d.Logger.Error("modelChoiceNotRead", "err", err.Error())
		http.Error(w, "reading the model choice", http.StatusInternalServerError)
		return
	}
	writeModelChoice(w, c, invalid)
}

// setModelChoice serves POST /api/model-choice, gated as the poll interval's
// write is: a JSON body names the models to set and nothing else.
func (d Deps) setModelChoice(w http.ResponseWriter, r *http.Request) {
	if d.ModelChoice == nil {
		http.Error(w, "the model choice needs a store", http.StatusServiceUnavailable)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "the model choice is set with a JSON body", http.StatusUnsupportedMediaType)
		return
	}
	var body struct {
		Models map[string]*string `json:"models"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "the request body is not JSON with a models object", http.StatusBadRequest)
		return
	}
	models := make(map[runner.Phase]string, len(body.Models))
	for phase, model := range body.Models {
		if model == nil {
			http.Error(w, "the "+phase+" model is not a string", http.StatusBadRequest)
			return
		}
		models[runner.Phase(phase)] = *model
	}
	if err := d.ModelChoice.Set(r.Context(), models, time.Now()); err != nil {
		if errors.Is(err, runner.ErrModelChoice) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		d.Logger.Error("modelChoiceNotSet", "err", err.Error())
		http.Error(w, "setting the model choice", http.StatusInternalServerError)
		return
	}
	d.Logger.Info("modelChoiceSet", "phases", len(models))
	chosen := make([]string, 0, len(models))
	for _, model := range models {
		chosen = append(chosen, model)
	}
	d.clearMarkers(r.Context(), chosen)
	c, invalid, err := d.ModelChoice.Value(r.Context())
	if err != nil {
		d.Logger.Error("modelChoiceNotRead", "err", err.Error())
		http.Error(w, "reading the model choice", http.StatusInternalServerError)
		return
	}
	writeModelChoice(w, c, invalid)
}
