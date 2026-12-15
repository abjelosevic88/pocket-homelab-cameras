package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/abjelosevic88/pocket-homelab-cameras/internal/capture"
	"github.com/abjelosevic88/pocket-homelab-cameras/internal/onvif"
	"github.com/abjelosevic88/pocket-homelab-cameras/internal/store"
)

// Turning a camera (pan, tilt, zoom) and the places it remembers, over
// ONVIF. Only the camera's owner turns it; people it is shared with watch.

// ptzHold is how long a camera keeps turning after the last "move": the
// page repeats the move while the button is held, so a lost "stop" (a
// closed lid, a dropped connection) never leaves the camera turning.
const ptzHold = 1200 * time.Millisecond

type ptzState struct {
	mu      sync.Mutex
	clients map[int64]*ptzClient
}

type ptzClient struct {
	key   string
	c     *onvif.Client
	timer *time.Timer
	// a camera that did not answer is not asked again for a while (the page
	// asks every time it opens)
	failed error
	until  time.Time
}

// ptzLogin is where a camera answers and what it is signed in with.
func ptzLogin(c *store.Camera) (host, user, pass string) {
	host, user, pass = c.Host, c.Username, c.Password
	for _, addr := range []string{c.MainURL, c.SubURL, c.SnapshotURL} {
		if host == "" {
			host = capture.HostOf(addr)
		}
		if user == "" {
			if u, err := url.Parse(addr); err == nil && u.User != nil {
				user = u.User.Username()
				pass, _ = u.User.Password()
			}
		}
	}
	return host, user, pass
}

func (s *Server) ptzFor(c *store.Camera) *ptzClient {
	host, user, pass := ptzLogin(c)
	key := host + "\x00" + user + "\x00" + pass
	s.ptz.mu.Lock()
	defer s.ptz.mu.Unlock()
	if s.ptz.clients == nil {
		s.ptz.clients = map[int64]*ptzClient{}
	}
	pc := s.ptz.clients[c.ID]
	if pc == nil || pc.key != key {
		pc = &ptzClient{key: key, c: &onvif.Client{Host: host, User: user, Pass: pass}}
		s.ptz.clients[c.ID] = pc
	}
	return pc
}

// ptzCamera is the person's own camera for a turn request (nil: answered).
func (s *Server) ptzCamera(w http.ResponseWriter, r *http.Request) (*store.Camera, *ptzClient) {
	ctx := r.Context()
	c, err := s.store.GetOwnCamera(ctx, actorID(ctx), idParam(r, "id"))
	if err != nil {
		s.fail(w, err, "camera")
		return nil, nil
	}
	if c.Kind == "demo" {
		writeErr(w, http.StatusConflict, "a demo camera cannot be turned")
		return nil, nil
	}
	return c, s.ptzFor(c)
}

func ptzFail(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	if errors.Is(err, onvif.ErrNoPTZ) || errors.Is(err, onvif.ErrNoONVIF) {
		status = http.StatusConflict
	}
	writeErr(w, status, err.Error())
}

// handlePTZ says whether the camera can be turned and the places it remembers.
func (s *Server) handlePTZ(w http.ResponseWriter, r *http.Request) {
	c, pc := s.ptzCamera(w, r)
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	s.ptz.mu.Lock()
	failed, until := pc.failed, pc.until
	s.ptz.mu.Unlock()
	var info onvif.Info
	var err error
	if failed != nil && time.Now().Before(until) && !queryBool(r, "again") {
		err = failed
	} else if info, err = pc.c.Info(ctx); err != nil && r.Context().Err() == nil {
		s.ptz.mu.Lock()
		pc.failed, pc.until = err, time.Now().Add(5*time.Minute)
		s.ptz.mu.Unlock()
	}
	if err != nil {
		// trouble: a camera that can be turned, were it not for this (a refused password, say)
		trouble := !errors.Is(err, onvif.ErrNoPTZ) && !errors.Is(err, onvif.ErrNoONVIF)
		writeJSON(w, http.StatusOK, map[string]any{"supported": false, "why": err.Error(), "trouble": trouble, "presets": []onvif.Preset{}})
		return
	}
	presets, _ := pc.c.Presets(ctx)
	if presets == nil {
		presets = []onvif.Preset{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"supported": true, "zoom": info.Zoom, "max_presets": info.MaxPresets, "presets": presets})
}

// handlePTZMove starts (or keeps) the camera turning; it stops by itself a
// moment after the last one.
func (s *Server) handlePTZMove(w http.ResponseWriter, r *http.Request) {
	c, pc := s.ptzCamera(w, r)
	if c == nil {
		return
	}
	var in struct {
		X, Y, Z float64
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	s.engine.quiet(c.ID, ptzHold+3*time.Second) // the whole picture moves: that is not an event
	if err := pc.c.Move(ctx, in.X, in.Y, in.Z); err != nil {
		ptzFail(w, err)
		return
	}
	s.ptz.mu.Lock()
	if pc.timer != nil {
		pc.timer.Stop()
	}
	id := c.ID
	pc.timer = time.AfterFunc(ptzHold, func() {
		sctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		_ = pc.c.Stop(sctx)
		s.engine.quiet(id, 3*time.Second)
	})
	s.ptz.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePTZStop(w http.ResponseWriter, r *http.Request) {
	c, pc := s.ptzCamera(w, r)
	if c == nil {
		return
	}
	s.ptz.mu.Lock()
	if pc.timer != nil {
		pc.timer.Stop()
		pc.timer = nil
	}
	s.ptz.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	s.engine.quiet(c.ID, 3*time.Second)
	if err := pc.c.Stop(ctx); err != nil {
		ptzFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handlePTZSavePreset remembers where the camera looks now.
func (s *Server) handlePTZSavePreset(w http.ResponseWriter, r *http.Request) {
	c, pc := s.ptzCamera(w, r)
	if c == nil {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	_ = decode(r, &in)
	name := cleanText(in.Name, 40)
	if name == "" {
		writeErr(w, http.StatusBadRequest, "give the place a name")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if _, err := pc.c.SavePreset(ctx, name); err != nil {
		ptzFail(w, err)
		return
	}
	presets, _ := pc.c.Presets(ctx)
	if presets == nil {
		presets = []onvif.Preset{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"presets": presets})
}

func (s *Server) handlePTZGoto(w http.ResponseWriter, r *http.Request) {
	c, pc := s.ptzCamera(w, r)
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	s.engine.quiet(c.ID, 12*time.Second) // a turn across the room takes a while
	if err := pc.c.Goto(ctx, strings.TrimSpace(chi.URLParam(r, "token"))); err != nil {
		ptzFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePTZRemovePreset(w http.ResponseWriter, r *http.Request) {
	c, pc := s.ptzCamera(w, r)
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := pc.c.RemovePreset(ctx, strings.TrimSpace(chi.URLParam(r, "token"))); err != nil {
		ptzFail(w, err)
		return
	}
	presets, _ := pc.c.Presets(ctx)
	if presets == nil {
		presets = []onvif.Preset{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"presets": presets})
}
