package main

import (
	"encoding/json"
	"errors"
	"strings"
)

// InspectRuntime exposes only the editable greeting. Never export the
// framework handle, internal caches or application credentials.
func (a *greeterAtom) InspectRuntime() (json.RawMessage, error) {
	return json.Marshal(map[string]string{"greeting": a.greeting})
}

// UpdateRuntime validates the complete view before publishing a change.
func (a *greeterAtom) UpdateRuntime(b json.RawMessage) error {
	var v map[string]string
	if json.Unmarshal(b, &v) != nil || len(v) != 1 || strings.TrimSpace(v["greeting"]) == "" || len(v["greeting"]) > 80 {
		return errors.New("expected a greeting of 1–80 bytes")
	}
	a.greeting = v["greeting"]
	return nil
}
