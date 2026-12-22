package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// stubMarkers records what a save asked to clear.
type stubMarkers struct {
	marks   map[string]string
	cleared [][]string
	readErr error
}

func (s *stubMarkers) Read(context.Context) (map[string]string, error) { return s.marks, s.readErr }

func (s *stubMarkers) ClearOnSave(_ context.Context, chosen []string) error {
	s.cleared = append(s.cleared, chosen)
	return nil
}

func markersMux(markers ModelMarkerStore, choice ModelChoiceStore, poll PollIntervalStore) *http.ServeMux {
	return newMux(Deps{Logger: discardLogger(), ModelMarkers: markers, ModelChoice: choice, PollInterval: poll})
}

func TestConfigListsEachMarkerByModel(t *testing.T) {
	marks := map[string]string{"opencode-go/glm-9": "new", "opencode-go/glm-5.3": "price_changed"}
	rec := httptest.NewRecorder()
	markersMux(&stubMarkers{marks: marks}, nil, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	var got struct {
		Markers map[string]string `json:"markers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Markers) != 2 || got.Markers["opencode-go/glm-9"] != "new" {
		t.Fatalf("markers = %v, %v, want both marks by model id", got.Markers, err)
	}
}

func TestConfigListsNoMarkersWhenTheyCannotBeRead(t *testing.T) {
	rec := httptest.NewRecorder()
	markersMux(&stubMarkers{readErr: errors.New("down")}, nil, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"markers":{}`) {
		t.Fatalf("answered %d %s, want 200 with an empty markers object", rec.Code, rec.Body.String())
	}
}

func post(mux *http.ServeMux, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestModelChoiceSaveClearsTheChosenModelsMarks(t *testing.T) {
	markers := &stubMarkers{}
	choice := &stubModelChoice{}
	rec := post(markersMux(markers, choice, nil), "/api/model-choice", `{"models":{"build":"opencode-go/glm-5.3"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("save answered %d %s", rec.Code, rec.Body.String())
	}
	if len(markers.cleared) != 1 || !slices.Equal(markers.cleared[0], []string{"opencode-go/glm-5.3"}) {
		t.Fatalf("cleared %v, want the chosen model", markers.cleared)
	}
}

func TestRefusedSaveClearsNothing(t *testing.T) {
	markers := &stubMarkers{}
	choice := &stubModelChoice{}
	if rec := post(markersMux(markers, choice, nil), "/api/model-choice", `{"models":{"build":"opencode-go/not-offered"}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("save answered %d, want 400", rec.Code)
	}
	if len(markers.cleared) != 0 {
		t.Fatalf("a refused save cleared %v", markers.cleared)
	}
}

func TestAnyConfigurationSaveClearsPriceChangedMarks(t *testing.T) {
	markers := &stubMarkers{}
	rec := post(markersMux(markers, nil, &stubPollInterval{}), "/api/poll-interval", `{"poll_minutes":10}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("save answered %d %s", rec.Code, rec.Body.String())
	}
	if len(markers.cleared) != 1 || len(markers.cleared[0]) != 0 {
		t.Fatalf("cleared %v, want one clear naming no chosen model", markers.cleared)
	}
	markers.cleared = nil
	if rec := post(markersMux(markers, nil, &stubPollInterval{}), "/api/poll-interval", `{"poll_minutes":0}`); rec.Code < 400 {
		t.Fatalf("an out-of-range save answered %d", rec.Code)
	}
	if len(markers.cleared) != 0 {
		t.Fatalf("a refused save cleared %v", markers.cleared)
	}
}
