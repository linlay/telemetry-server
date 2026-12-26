package gateway

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/linlay/error-hub-server/internal/modules/feedback"
	"github.com/linlay/error-hub-server/internal/modules/profile"
	"github.com/linlay/error-hub-server/internal/modules/usage"
	"github.com/linlay/error-hub-server/internal/platform"
)

func telemetryError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, platform.ErrInvalidJSON):
		writeError(w, 400, "Invalid telemetry input")
	case errors.Is(err, sql.ErrNoRows):
		writeError(w, 404, "Not found")
	case errors.Is(err, feedback.ErrConflict):
		writeError(w, 409, "Feedback ID already used")
	case errors.Is(err, profile.ErrCapacity):
		w.Header().Set("Retry-After", "3600")
		writeError(w, 429, "Storage capacity reached")
	default:
		storageFailure(w)
	}
}

func (h *Hub) intakeProject(w http.ResponseWriter, r *http.Request) (Project, bool) {
	p, ok := h.collector(r.Header.Get("X-Project-ID"))
	if !ok || !p.Enabled || len(r.Header.Values("X-Project-ID")) != 1 {
		writeError(w, 404, "Collector not available")
		return Project{}, false
	}
	if len(r.Header.Values("Content-Type")) != 1 || len(r.Header.Values("Content-Encoding")) > 0 ||
		!validReportHeaders(r, "X-Project-Name") || len(r.Header.Values("X-Environment")) != 0 ||
		len(r.Header.Values("X-Brand")) != 0 || r.URL.ForceQuery {
		telemetryError(w, platform.ErrInvalidJSON)
		return Project{}, false
	}
	return p, true
}

// Profiles and daily usage do not accept client credentials. A service
// project still needs its own service token and instance ID.
func (h *Hub) installation(w http.ResponseWriter, r *http.Request, p Project) (string, bool) {
	device, forbidden := "X-Device-ID", "X-Instance-ID"
	if p.Kind == "service" {
		device, forbidden = forbidden, device
		if _, ok := h.authorizeReport(w, r, p, "", p.gateway.reportNow()); !ok {
			return "", false
		}
	} else if len(r.Header.Values("Authorization")) != 0 {
		invalidCredential(w)
		return "", false
	}
	id := r.Header.Get(device)
	if len(r.Header.Values(device)) != 1 || len(r.Header.Values(forbidden)) != 0 || !profile.ValidID.MatchString(id) {
		telemetryError(w, platform.ErrInvalidJSON)
		return "", false
	}

	return id, true
}

func (h *Hub) collectUsage(w http.ResponseWriter, r *http.Request) {
	p, ok := h.intakeProject(w, r)
	if !ok {
		return
	}
	g := p.gateway
	if !g.allowIntake(w, r, &g.usageLimit, 600, 60) {
		return
	}
	id, ok := h.installation(w, r, p)
	if !ok {
		return
	}
	body, ok := desktopBody(w, r, 4096)
	if !ok {
		return
	}
	data, err := usage.Parse(body, g.reportNow())
	if err != nil || p.Kind == "service" && data.Mode != "standalone_linux" {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	if err = usage.Save(r.Context(), h.db, p.ID, id, data); err != nil {
		telemetryError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Hub) usage(w http.ResponseWriter, r *http.Request) {
	p, ok := h.permittedProject(w, r)
	if !ok {
		return
	}
	view := chi.URLParam(r, "view")
	if view != "summary" && view != "modules" {
		writeError(w, 404, "Not found")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(r.URL.RawQuery) > 256 {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	data, err := usage.Query(r.Context(), h.reader, p.ID, view, q, p.gateway.reportNow())
	if err != nil {
		telemetryError(w, err)
		return
	}
	writeJSON(w, 200, data)
}

func (h *Hub) collectProfile(w http.ResponseWriter, r *http.Request) {
	p, ok := h.intakeProject(w, r)
	if !ok {
		return
	}
	g := p.gateway
	if !g.allowIntake(w, r, &g.profileLimit, 600, 60) {
		return
	}
	id, ok := h.installation(w, r, p)
	if !ok {
		return
	}
	body, ok := desktopBody(w, r, 4096)
	if !ok {
		return
	}
	data, err := profile.Parse(body)
	if err != nil || p.Kind == "service" && data.Mode != "standalone_linux" {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	if err = profile.Save(r.Context(), h.db, p.ID, id, data, g.reportNow()); err != nil {
		telemetryError(w, err)
		return
	}
	w.WriteHeader(204)
}

func (h *Hub) collectFeedback(w http.ResponseWriter, r *http.Request) {
	p, ok := h.intakeProject(w, r)
	if !ok {
		return
	}
	devices := r.Header.Values("X-Device-ID")
	validDevice := len(devices) == 0
	if fixedClient(r.Header.Get("X-Project-ID")) {
		validDevice = len(devices) == 1 && profile.ValidID.MatchString(devices[0])
	}
	if p.Kind != "client" || len(r.Header.Values("X-Instance-ID")) != 0 || !validDevice {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	g := p.gateway
	if !g.allowIntake(w, r, &g.feedbackLimit, 60, 10) {
		return
	}
	now := g.reportNow()
	account, ok := h.authorizeReport(w, r, p, "feedback:write", now)
	if !ok {
		return
	}
	body, ok := desktopBody(w, r, 16<<10)
	if !ok {
		return
	}
	data, err := feedback.Parse(body)
	if err != nil {
		telemetryError(w, err)
		return
	}
	if data.RequireAuth && account == nil {
		invalidCredential(w)
		return
	}
	var identity feedback.Identity
	if account != nil {
		identity = feedback.Identity{Issuer: account.Issuer, Subject: account.Subject, Name: account.Name}
	}
	if err = feedback.Submit(r.Context(), h.db, p.ID, data, identity, now); err != nil {
		telemetryError(w, err)
		return
	}
	writeJSON(w, 201, map[string]string{"feedbackId": data.ID})
}

func (h *Hub) profiles(w http.ResponseWriter, r *http.Request) {
	view := chi.URLParam(r, "view")
	if view == "devices" {
		h.profileDevices(w, r)
		return
	}
	p, ok := h.permittedProject(w, r)
	if !ok {
		return
	}
	if view != "summary" && view != "versions" && view != "toolchains" {
		writeError(w, 404, "Not found")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(r.URL.RawQuery) > 256 {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	for k, v := range q {
		if (k != "days" && k != "deploymentMode") || len(v) != 1 {
			telemetryError(w, platform.ErrInvalidJSON)
			return
		}
	}
	days := 30
	if q.Has("days") {
		days, _ = strconv.Atoi(q.Get("days"))
	}
	data, err := profile.Query(r.Context(), h.reader, p.ID, q.Get("deploymentMode"), view, days, p.gateway.reportNow())
	if err != nil {
		telemetryError(w, err)
		return
	}
	writeJSON(w, 200, data)
}

func (h *Hub) profileDevices(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.RawQuery) > 1024 {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	isAdmin := current(r).Project == ""
	if !isAdmin {
		for _, restricted := range []string{"scope", "departmentId", "includeSubtree", "userQuery", "binding"} {
			if q.Has(restricted) {
				writeError(w, 403, "Admin required")
				return
			}
		}
	}
	var projectID string
	now := h.now()
	if q.Has("scope") {
		if len(q["scope"]) != 1 || q.Get("scope") != "all" || len(r.Header.Values("X-Project-ID")) != 0 {
			telemetryError(w, platform.ErrInvalidJSON)
			return
		}
	} else {
		p, ok := h.permittedProject(w, r)
		if !ok {
			return
		}
		projectID = p.ID
		now = p.gateway.reportNow()
	}
	dq, err := profile.ParseDeviceQuery(q, projectID, isAdmin)
	if err != nil {
		telemetryError(w, err)
		return
	}
	data, err := profile.QueryDevices(r.Context(), h.reader, dq, now)
	if err != nil {
		telemetryError(w, err)
		return
	}
	writeJSON(w, 200, data)
}

func (h *Hub) feedback(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	p, ok := h.permittedProject(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	if id != "" && !profile.ValidID.MatchString(id) {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	ctx := r.Context()
	var data any
	var err error
	switch {
	case r.Method == http.MethodPut:
		raw, ok := desktopBody(w, r, 256)
		if !ok {
			return
		}
		var input struct{ Status string }
		if platform.ExactObject(raw, "status", &input) != nil {
			telemetryError(w, platform.ErrInvalidJSON)
			return
		}
		err = feedback.Update(ctx, h.db, p.ID, id, current(r).Username, input.Status)
		data = map[string]string{"status": input.Status}
	case id == "":
		q, parseErr := url.ParseQuery(r.URL.RawQuery)
		if parseErr != nil || len(r.URL.RawQuery) > 512 {
			telemetryError(w, platform.ErrInvalidJSON)
			return
		}
		data, err = feedback.List(ctx, h.reader, p.ID, q, h.now())
	case strings.HasSuffix(r.URL.Path, "/history"):
		data, err = feedback.History(ctx, h.reader, p.ID, id)
	default:
		data, err = feedback.Get(ctx, h.reader, p.ID, id)
	}
	if err != nil {
		telemetryError(w, err)
		return
	}
	writeJSON(w, 200, data)
}

func (h *Hub) overview(w http.ResponseWriter, r *http.Request) {
	p, ok := h.permittedProject(w, r)
	if !ok {
		return
	}
	now := p.gateway.reportNow().UTC()
	ctx := r.Context()
	counts := map[string]int{}
	var active, open int
	if h.reader.QueryRowContext(ctx, "SELECT count(*) FROM client_profile WHERE project_id=? AND last_seen>?", p.ID, now.AddDate(0, 0, -7).UnixMilli()).Scan(&active) != nil {
		storageFailure(w)
		return
	}
	counts["devices"] = active
	if current(r).Project == "" {
		if h.reader.QueryRowContext(ctx, "SELECT count(*) FROM feedback WHERE project_id=? AND status='open'", p.ID).Scan(&open) != nil {
			storageFailure(w)
			return
		}
		counts["feedback"] = open
		counts["flags"] = h.rollout.Active(p.ID)
	}
	unresolved, err := p.gateway.desktopErrors.OpenFatal(ctx)
	if err != nil {
		storageFailure(w)
		return
	}
	counts["unresolved"] = unresolved
	stats, err := p.gateway.desktopErrors.DailyStats(ctx, now)
	if err != nil {
		storageFailure(w)
		return
	}
	first := now.AddDate(0, 0, -6).Format(time.DateOnly)
	counts["events"], counts["fatal"] = 0, 0
	for _, day := range stats {
		if day.Day >= first {
			counts["events"] += day.Total
			counts["fatal"] += day.Fatal
		}
	}
	writeJSON(w, 200, counts)
}
