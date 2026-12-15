package server

import (
	"net/http/httptest"
	"testing"
)

// Only a camera's owner turns it: not the people it is shared with, not a
// Pocket Core link; and a demo camera has nothing to turn.
func TestTurningIsTheOwners(t *testing.T) {
	a := newApp(t, nil)
	c := a.ok(a.alice, "POST", "/api/v1/cameras", map[string]any{"name": "Garden", "kind": "demo"})
	cid := id(c)
	a.ok(a.alice, "PUT", "/api/v1/cameras/"+cid+"/shares", map[string]any{"shares": []map[string]any{{"user_id": a.ids["Bob"], "notify": true}}})
	a.ok(a.bob, "GET", "/api/v1/cameras/"+cid, nil) // Bob watches it
	for _, p := range []struct{ method, path string }{
		{"GET", "/ptz"}, {"POST", "/ptz/move"}, {"POST", "/ptz/stop"}, {"POST", "/ptz/presets"}, {"POST", "/ptz/presets/1/go"}, {"DELETE", "/ptz/presets/1"},
	} {
		a.expect(404, a.bob, p.method, "/api/v1/cameras/"+cid+p.path, map[string]any{"x": 1, "name": "Door"})
		a.expect(409, a.alice, p.method, "/api/v1/cameras/"+cid+p.path, map[string]any{"x": 1, "name": "Door"})
	}
	for _, p := range []struct{ method, path string }{{"GET", "/ptz"}, {"POST", "/ptz/move"}, {"POST", "/ptz/presets/1/go"}} {
		r := httptest.NewRequest(p.method, "/api/v1/cameras/3"+p.path, nil)
		if linkAllows([]string{"cameras:read", "cameras:write"}, r) {
			t.Errorf("a link may %s %s", p.method, p.path)
		}
	}
}
