package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
	"github.com/linlay/error-hub-server/internal/modules/profile"
	"github.com/linlay/error-hub-server/internal/modules/rollout"
	"github.com/linlay/error-hub-server/internal/platform"
)

func rolloutResponse(w http.ResponseWriter, data any, err error) {
	switch {
	case errors.Is(err, rollout.ErrSigning), errors.Is(err, rollout.ErrSnapshot):
		writeError(w, 503, "Rollout signing unavailable")
	case errors.Is(err, rollout.ErrConflict):
		writeError(w, 409, "Refresh the draft before continuing")
	case err != nil:
		telemetryError(w, err)
	case data == nil:
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSON(w, 200, data)
	}
}

func (h *Hub) pullRollout(w http.ResponseWriter, r *http.Request) {
	p, ok := h.intakeProject(w, r)
	if !ok {
		return
	}
	g := p.gateway
	if !g.allowIntake(w, r, &g.rolloutLimit, 600, 60) {
		return
	}
	now := g.reportNow()
	account, ok := h.authorizeReport(w, r, p, "rollout:read", now)
	if !ok {
		return
	}
	subject := ""
	if account != nil {
		subject = account.Subject
	}
	id, c, body, ok := clientContext(w, r, p)
	if !ok {
		return
	}
	data, err := h.rollout.Serve(p.ID, r.Header.Get("X-Project-ID"), id, subject, c, body, now)
	rolloutResponse(w, data, err)
}

func clientContext(w http.ResponseWriter, r *http.Request, p Project) (string, rollout.Context, []byte, bool) {
	var c rollout.Context
	header, other := "X-Device-ID", "X-Instance-ID"
	if p.Kind == "service" {
		header, other = other, header
	}
	id := r.Header.Get(header)
	body, ok := desktopBody(w, r, 4096)
	if !ok {
		return "", c, nil, false
	}

	if len(r.Header.Values(header)) != 1 || len(r.Header.Values(other)) != 0 || !profile.ValidID.MatchString(id) ||
		platform.ExactObject(body, rollout.Fields, &c) != nil || !c.Valid() || p.Kind == "service" && c.Mode != "standalone_linux" {
		telemetryError(w, platform.ErrInvalidJSON)
		return "", c, nil, false
	}
	return id, c, body, true
}

func (h *Hub) manageRollout(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	p, ok := h.permittedProject(w, r)
	if !ok {
		return
	}
	view := chi.URLParam(r, "view")
	ctx := r.Context()
	if r.Method == "GET" {
		if view == "key" {
			writeJSON(w, 200, map[string]any{"publicKey": h.rollout.PublicKey(), "jwk": h.rollout.JWK()})
			return
		}
		if view == "quality" {
			q, err := url.ParseQuery(r.URL.RawQuery)
			if err != nil || len(q) != 1 || len(q["version"]) != 1 || !profile.ValidVersion(q.Get("version")) {
				telemetryError(w, platform.ErrInvalidJSON)
				return
			}
			version := q.Get("version")
			since := p.gateway.reportNow().UTC().AddDate(0, 0, -30)
			total, fatal, err := p.gateway.desktopErrors.VersionQuality(ctx, version, since)
			if err != nil {
				storageFailure(w)
				return
			}
			var feedback int
			err = h.reader.QueryRowContext(ctx, "SELECT count(*) FROM feedback WHERE project_id=? AND created_at>=? AND json_extract(context,'$.version')=?", p.ID, since.UnixMilli(), version).Scan(&feedback)
			rolloutResponse(w, map[string]int{"events": total, "fatal": fatal, "feedback": feedback}, err)
			return
		}
		if view != "status" && view != "flags" && view != "channels" {
			writeError(w, 404, "Not found")
			return
		}
		s, err := h.rollout.Status(ctx, h.reader, p.ID)
		switch view {
		case "flags":
			rolloutResponse(w, s.Flags, err)
		case "channels":
			rolloutResponse(w, s.Channels, err)
		default:
			rolloutResponse(w, s, err)
		}
		return
	}
	raw, ok := desktopBody(w, r, 32<<10)
	if !ok {
		return
	}
	actor := current(r).Username
	switch {
	case (r.Method == "PUT" || r.Method == "DELETE") && (view == "flags" || view == "channels"):
		var in struct {
			Key, Revision string
			Value         json.RawMessage
		}
		if platform.ExactObject(raw, "key revision value", &in) != nil || in.Revision == "" || (r.Method == "PUT") != (in.Value != nil) {
			telemetryError(w, platform.ErrInvalidJSON)
			return
		}
		err := h.rollout.Edit(ctx, h.db, p.ID, actor, view, in.Key, in.Revision, in.Value)
		rolloutResponse(w, nil, err)
	case r.Method == "POST" && (view == "publish" || view == "rollback"):
		var in struct{ Revision string }
		if platform.ExactObject(raw, "revision", &in) != nil || in.Revision == "" {
			telemetryError(w, platform.ErrInvalidJSON)
			return
		}
		entry, err := h.rollout.Publish(ctx, h.db, p.ID, actor, in.Revision, view == "rollback")
		rolloutResponse(w, entry, err)
	case r.Method == "POST" && view == "simulate":
		var in struct {
			rollout.Context
			DeviceID, Subject, Revision string
		}
		if platform.ExactObject(raw, rollout.Fields+" deviceId subject revision", &in) != nil || !in.Valid() ||
			!profile.ValidID.MatchString(in.DeviceID) || in.Subject != "" && !rollout.ValidSubject(in.Subject) ||
			p.Kind == "service" && (in.Mode != "standalone_linux" || in.Subject != "") {
			telemetryError(w, platform.ErrInvalidJSON)
			return
		}
		s, err := h.rollout.Status(ctx, h.reader, p.ID)
		if err != nil {
			telemetryError(w, err)
			return
		}
		if in.Revision != s.Revision {
			rolloutResponse(w, nil, rollout.ErrConflict)
			return
		}
		rolloutResponse(w, s.Evaluate(p.ID, in.DeviceID, in.Subject, in.Context), nil)
	default:
		writeError(w, 404, "Not found")
	}
}
