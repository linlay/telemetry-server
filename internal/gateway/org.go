package gateway

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/linlay/error-hub-server/internal/modules/org"
	"github.com/linlay/error-hub-server/internal/modules/profile"
	"github.com/linlay/error-hub-server/internal/platform"
)

var shortDeviceIDPattern = regexp.MustCompile(`^[a-f0-9]{12}$`)

func (h *Hub) collectOrgBinding(w http.ResponseWriter, r *http.Request) {
	p, ok := h.collector(r.Header.Get("X-Project-ID"))
	if !ok || !p.Enabled || len(r.Header.Values("X-Project-ID")) != 1 {
		writeError(w, 404, "Collector not available")
		return
	}
	deviceID := r.Header.Get("X-Device-ID")
	if p.Kind != "client" || r.ContentLength != 0 || len(r.Header.Values("Authorization")) > 1 ||
		strings.Contains(r.Header.Get("Authorization"), ",") || r.URL.RawQuery != "" || r.URL.ForceQuery ||
		len(r.Header.Values("X-Device-ID")) != 1 || len(r.Header.Values("X-Instance-ID")) != 0 || !profile.ValidID.MatchString(deviceID) ||
		len(r.Header.Values("Content-Encoding")) > 0 || !validReportHeaders(r, "X-Project-Name") ||
		len(r.Header.Values("X-Environment")) != 0 || len(r.Header.Values("X-Brand")) != 0 {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	g := p.gateway
	if !g.allowIntake(w, r, &g.bindingLimit, 300, 30) {
		return
	}
	now := g.reportNow()
	scheme, raw, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if r.Method == http.MethodPost && r.Header.Get("X-Project-ID") == "desktop" && strings.EqualFold(scheme, "DesktopIdentity") {
		id, valid := h.cfg.bindingEmployee(raw, now)
		if !valid {
			w.Header().Set("WWW-Authenticate", "DesktopIdentity")
			writeError(w, 401, "Invalid binding credential")
			return
		}
		err := org.BindEmployee(r.Context(), h.db, p.ID, deviceID, id, now)
		switch {
		case errors.Is(err, org.ErrBindingDenied):
			writeError(w, 403, "Binding not authorized")
		case errors.Is(err, org.ErrProfileRequired):
			writeError(w, 409, "Device profile required")
		case err != nil:
			storageFailure(w)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
		return
	}
	account, ok := h.authorizeReport(w, r, p, "org:bind", now)
	if !ok {
		return
	}
	if account == nil {
		invalidCredential(w)
		return
	}
	if r.Method == http.MethodDelete {
		if err := org.Unbind(r.Context(), h.db, p.ID, deviceID, account.Issuer, account.Subject, now); err != nil {
			storageFailure(w)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	out, err := org.Bind(r.Context(), h.db, p.ID, deviceID, account.Issuer, account.Subject, now)
	if errors.Is(err, org.ErrUserInactive) {
		writeError(w, 403, "Organization user inactive")
		return
	}
	if err != nil {
		telemetryError(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (h *Hub) collectOrgUsage(w http.ResponseWriter, r *http.Request) {
	p, ok := h.intakeProject(w, r)
	if !ok {
		return
	}
	if p.Kind != "client" {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	g := p.gateway
	if !g.allowIntake(w, r, &g.orgUsageLimit, 600, 60) {
		return
	}
	now := g.reportNow()
	account, ok := h.authorizeReport(w, r, p, "org:usage", now)
	if !ok {
		return
	}
	if account == nil {
		invalidCredential(w)
		return
	}
	deviceID := r.Header.Get("X-Device-ID")
	if len(r.Header.Values("X-Device-ID")) != 1 || len(r.Header.Values("X-Instance-ID")) != 0 || !profile.ValidID.MatchString(deviceID) {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	body, ok := desktopBody(w, r, 8192)
	if !ok {
		return
	}
	fixedDesktop := p.Kind == "client" && p.Environment == "" && p.Name == "desktop"
	report, err := org.ParseOrgUsage(body, fixedDesktop, now)
	if err != nil {
		telemetryError(w, err)
		return
	}
	err = org.SaveOrgUsage(r.Context(), h.db, p.ID, deviceID, account.Issuer, account.Subject, report, now)
	if errors.Is(err, org.ErrBindingRequired) || errors.Is(err, org.ErrUserInactive) {
		writeError(w, 403, "Organization usage attribution not authorized")
		return
	}
	if err != nil {
		telemetryError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Hub) adminOrgScope(w http.ResponseWriter, r *http.Request, q url.Values) (string, bool) {
	if q.Has("scope") {
		if len(q["scope"]) != 1 || q.Get("scope") != "all" || len(r.Header.Values("X-Project-ID")) != 0 {
			telemetryError(w, platform.ErrInvalidJSON)
			return "", false
		}
		return "", true
	}
	p, ok := h.permittedProject(w, r)
	if !ok {
		return "", false
	}
	return p.ID, true
}

func (h *Hub) adminOrgDepartments(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	if r.URL.RawQuery != "" {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	data, err := org.ListDepartments(r.Context(), h.reader, h.cfg.SSOIssuer)
	if err != nil {
		storageFailure(w)
		return
	}
	writeJSON(w, 200, data)
}

func (h *Hub) adminOrgImport(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	raw, ok := desktopBody(w, r, 2*org.MaxImportBytes+4096)
	if !ok {
		return
	}
	var in struct {
		Mode           string `json:"mode"`
		DepartmentsCSV string `json:"departmentsCsv"`
		UsersCSV       string `json:"usersCsv"`
	}
	if platform.ExactObject(raw, "mode departmentsCsv usersCsv", &in) != nil {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	db := h.reader
	if in.Mode == "commit" {
		db = h.db
	}
	res, err := org.Import(r.Context(), db, current(r).Username, h.cfg.SSOIssuer, in.Mode, in.DepartmentsCSV, in.UsersCSV, h.now())
	if err != nil {
		telemetryError(w, err)
		return
	}
	if in.Mode == "commit" && !res.Valid {
		writeJSON(w, 400, res)
		return
	}
	writeJSON(w, 200, res)
}

func (h *Hub) adminOrgUsers(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	if len(r.URL.RawQuery) > 1024 {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	projectID, ok := h.adminOrgScope(w, r, q)
	if !ok {
		return
	}
	dq, err := org.ParseDirectoryQuery(q, projectID)
	if err != nil {
		telemetryError(w, err)
		return
	}
	now := h.now()
	if projectID != "" {
		if p, found := h.lookup(projectID); found {
			now = p.gateway.reportNow()
		}
	}
	data, err := org.QueryUsers(r.Context(), h.reader, dq, now)
	if err != nil {
		telemetryError(w, err)
		return
	}
	writeJSON(w, 200, data)
}

func (h *Hub) adminOrgUserDetail(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	if r.URL.RawQuery != "" {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	data, err := org.GetUserDetail(r.Context(), h.reader, chi.URLParam(r, "id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, 404, "Not found")
		return
	}
	if err != nil {
		storageFailure(w)
		return
	}
	writeJSON(w, 200, data)
}

func (h *Hub) adminOrgRevokeBinding(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	project := chi.URLParam(r, "project")
	device := chi.URLParam(r, "deviceId")
	if _, ok := h.lookup(project); !ok || !shortDeviceIDPattern.MatchString(device) {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	err := org.AdminUnbind(r.Context(), h.db, current(r).Username, project, device, h.now())
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, 404, "Not found")
		return
	}
	if err != nil {
		storageFailure(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Hub) adminOrgUsage(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	view := chi.URLParam(r, "view")
	if view != "matrix" && view != "members" && view != "calendar" {
		writeError(w, 404, "Not found")
		return
	}
	if len(r.URL.RawQuery) > 1024 {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	projectID, ok := h.adminOrgScope(w, r, q)
	if !ok {
		return
	}
	uq, err := org.ParseUsageQuery(q, projectID)
	if err != nil {
		telemetryError(w, err)
		return
	}
	now := h.now()
	if projectID != "" {
		if p, found := h.lookup(projectID); found {
			now = p.gateway.reportNow()
		}
	}
	var data any
	switch view {
	case "matrix":
		data, err = org.QueryUsageMatrix(r.Context(), h.reader, uq, now)
	case "members":
		data, err = org.QueryUsageMembers(r.Context(), h.reader, uq, now)
	case "calendar":
		data, err = org.QueryUsageCalendar(r.Context(), h.reader, uq, now)
	}
	if err != nil {
		telemetryError(w, err)
		return
	}
	writeJSON(w, 200, data)
}
