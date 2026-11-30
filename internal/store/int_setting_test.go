package store

import (
	"errors"
	"testing"
)

// TestIntSettingValueFromPropagatesAReadError is valueFrom's first guard: a
// failed read is an error, never the setting's default, so a reader falls back
// rather than act on a value the store could not produce.
func TestIntSettingValueFromPropagatesAReadError(t *testing.T) {
	s := intSetting{name: "the setting", def: 3}
	if n, err := s.valueFrom(0, false, errors.New("the read failed")); err == nil {
		t.Fatalf("value = %d, want the read's error", n)
	}
}

// TestIntSettingValueFromHoldsTheSavedValueAndTheDefault covers the other two
// outcomes: the saved value, and def while none is saved.
func TestIntSettingValueFromHoldsTheSavedValueAndTheDefault(t *testing.T) {
	s := intSetting{name: "the setting", def: 3}
	if n, err := s.valueFrom(8, true, nil); err != nil || n != 8 {
		t.Fatalf("value = %d, %v, want the saved 8", n, err)
	}
	if n, err := s.valueFrom(0, false, nil); err != nil || n != 3 {
		t.Fatalf("value = %d, %v, want the default 3", n, err)
	}
}
