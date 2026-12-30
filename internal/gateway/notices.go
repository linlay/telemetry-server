package gateway

import (
	"math"
	"net/http"
	"net/url"
	"strconv"

	"github.com/linlay/error-hub-server/internal/modules/notices"
	"github.com/linlay/error-hub-server/internal/modules/rollout"
	"github.com/linlay/error-hub-server/internal/platform"
)

func desktopProject(p Project) bool {
	return p.Name == "desktop" && p.Kind == "client" && p.Environment == ""
}

func (h *Hub) manageNotices(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	p, ok := h.permittedProject(w, r)
	if !ok {
		return
	}
	if !desktopProject(p) {
		writeError(w, 403, "Desktop project required")
		return
	}
	if r.Method == "GET" {
		before := int64(math.MaxInt64)
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err == nil && len(q) > 0 {
			if len(q) != 1 || len(q["before"]) != 1 {
				writeError(w, 400, "Invalid cursor")
				return
			}
			before, err = strconv.ParseInt(q.Get("before"), 10, 64)
		}
		if err != nil || before < 1 {
			writeError(w, 400, "Invalid cursor")
			return
		}
		list, err := notices.List(r.Context(), h.reader, p.ID, before)
		if err != nil {
			storageFailure(w)
			return
		}
		writeJSON(w, 200, map[string]any{"items": list[:min(len(list), 50)], "more": len(list) > 50})
		return
	}
	body, ok := desktopBody(w, r, 32<<10)
	if !ok {
		return
	}
	var in notices.Change
	if platform.ExactObject(body, "action id revision draft subject confirmAll", &in) != nil {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	identity := h.cfg.SSOPublicKey != nil && h.cfg.SSOIssuer != "" && h.cfg.SSOAudience != ""
	err := notices.Save(r.Context(), h.db, p.ID, current(r).Username, in, h.rollout.JWK() != nil, identity, p.gateway.reportNow())
	switch err {
	case nil:
		w.WriteHeader(204)
	case notices.ErrCapacity:
		writeError(w, 409, "More than 20 simultaneous notices")
	case notices.ErrIdentity:
		writeError(w, 503, "Account verification unavailable")
	case rollout.ErrSigning:
		writeError(w, 503, "Notice signing unavailable")
	case rollout.ErrConflict:
		writeError(w, 409, "Refresh the notice before continuing")
	default:
		telemetryError(w, err)
	}
}

func (h *Hub) noticeClient(w http.ResponseWriter, r *http.Request) {
	p, ok := h.intakeProject(w, r)
	if !ok {
		return
	}
	if !desktopProject(p) {
		writeError(w, 404, "Collector not available")
		return
	}
	g := p.gateway
	now := g.reportNow()
	if r.URL.Path == "/api/v1/notices/receipt" {
		if !g.allowIntake(w, r, &g.receiptLimit, 1200, 120) {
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
		if err := notices.Record(r.Context(), h.db, h.rollout.Signer, p.ID, id, body, now); err != nil {
			telemetryError(w, err)
			return
		}
		w.WriteHeader(204)
		return
	}
	if !g.allowIntake(w, r, &g.noticeLimit, 600, 60) {
		return
	}
	account, ok := h.authorizeReport(w, r, p, "notices:read", now)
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
	if c.Nonce == "" || c.Mode != "desktop_bundled" {
		telemetryError(w, platform.ErrInvalidJSON)
		return
	}
	data, err := notices.Deliver(r.Context(), h.reader, h.rollout.Signer, p.ID, id, subject, c, body, now)
	switch {
	case err == rollout.ErrSigning:
		writeError(w, 503, "Notice signing unavailable")
	case err != nil:
		telemetryError(w, err)
	case data == nil:
		w.WriteHeader(204)
	default:
		writeJSON(w, 200, data)
	}
}
