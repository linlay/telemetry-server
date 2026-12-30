// Package desktoperrors implements the v1 event contract.
package desktoperrors

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/linlay/error-hub-server/internal/modules/profile"
	"github.com/linlay/error-hub-server/internal/platform"
)

const (
	MaxBytes  = 32 << 10
	retention = 30 * 24 * time.Hour
)

var (
	ErrInvalid     = errors.New("invalid desktop error request")
	idPattern      = regexp.MustCompile("^[0-9a-f]{32}$")
	buildPattern   = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
	versionPattern = regexp.MustCompile(`^[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}$`)
	// Only bundled entry points and chunks. No source paths, URLs or filenames from a user's filesystem.
	entryPattern = regexp.MustCompile(`^(dist-electron/(main|preload)/([\w-]+/)*[\w-][\w.-]*\.[cm]?js)$`)
	chunkPattern = regexp.MustCompile(`^(dist-renderer/assets/[\w-][\w.-]{0,200})-[\w-]{8}\.js$`)
	webPattern   = regexp.MustCompile(`^(js/(main|[0-9]{1,10}))\.[a-f0-9]{8}(\.chunk)?\.js$`)

	// Limit untrusted client fields to fixed values, even for signed-in users.
	systems    = strings.Fields("darwin win32 linux ios android")
	hosts      = strings.Fields("desktop browser mobile server")
	processes  = strings.Fields("main renderer preload webclient worker service plugin gpu utility native")
	severities = strings.Fields("warning error fatal")
	modules    = strings.Fields(platform.Modules)
	actions    = strings.Fields(`startup restore shutdown open-window navigate render ipc sign-in refresh-session
		start-service stop-service health-check connect request send-message open-document save-document
		browser-action install uninstall sync check-update download verify-package apply-update share export load-pet unknown`)
	codes = strings.Fields(`UNCAUGHT_EXCEPTION UNHANDLED_REJECTION RENDER_FAILED LOAD_FAILED PROCESS_CRASHED
		PROCESS_KILLED PROCESS_EXITED OUT_OF_MEMORY LAUNCH_FAILED UNRESPONSIVE SERVICE_UNAVAILABLE AUTHENTICATION_FAILED
		PERMISSION_DENIED NETWORK_FAILED UPDATE_CHECKSUM_MISMATCH TIMEOUT OPERATION_FAILED UNKNOWN_ERROR`)
	errorTypes = strings.Fields(`Error TypeError RangeError ReferenceError SyntaxError URIError EvalError
		AggregateError DOMException TimeoutError AbortError`)
	statuses = strings.Fields("open investigating resolved regressed")
)

type Frame struct {
	File   string `json:"file"`
	Line   int32  `json:"line"`
	Column int32  `json:"column"`
}

type DeviceLink struct {
	ProjectID      string `json:"projectId"`
	InstallationID string `json:"installationId"`
	DeviceName     string `json:"deviceName,omitempty"`
	UserID         string `json:"userId,omitempty"`
	UserName       string `json:"userName,omitempty"`
}

// Event is the only projection exposed in Admin. Device IDs are input-only.
type Event struct {
	DeploymentMode string           `json:"deploymentMode,omitempty"`
	Message        string           `json:"message,omitempty"`
	AuthMode       string           `json:"authMode"`
	Account        *Account         `json:"account,omitempty"`
	EventID        string           `json:"eventId"`
	OccurredAt     int64            `json:"occurredAt"`
	Version        string           `json:"version"`
	BuildID        string           `json:"buildId,omitempty"`
	Host           string           `json:"host,omitempty"`
	HostVersion    string           `json:"hostVersion,omitempty"`
	OS             string           `json:"os"`
	Arch           string           `json:"arch"`
	Process        string           `json:"process,omitempty"`
	Module         string           `json:"module"`
	Action         string           `json:"action"`
	Code           string           `json:"code"`
	Severity       string           `json:"severity"`
	ErrorType      string           `json:"errorType"`
	Frames         []Frame          `json:"frames"`
	Breadcrumbs    []string         `json:"breadcrumbs"`
	DeviceRef      string           `json:"deviceRef,omitempty"`
	DeviceLink     *DeviceLink      `json:"deviceLink,omitempty"`
	OSVersion      string           `json:"osVersion,omitempty"`
	Hardware       profile.Hardware `json:"hardware,omitempty"`
}

type Report struct {
	Event
	DeviceID string `json:"-"`
}

func exactObject(data []byte, fields string, dst any) error {
	if platform.ExactObject(data, fields, dst) != nil {
		return ErrInvalid
	}
	return nil
}

func (f *Frame) UnmarshalJSON(data []byte) error {
	type plain Frame
	if exactObject(data, "file line column", (*plain)(f)) != nil || f.Line <= 0 || f.Column <= 0 ||
		len(f.File) > 240 || strings.Contains(f.File, "..") {
		return ErrInvalid
	}
	return nil
}

type Account struct {
	Ref     string `json:"ref"`
	Issuer  string `json:"-"`
	Subject string `json:"subject"`
	Name    string `json:"name,omitempty"`
}

var ErrAuthRequired = errors.New("authentication required")

type envelope struct {
	DeploymentMode *string         `json:"deploymentMode"`
	EventID        string          `json:"eventId"`
	OccurredAt     int64           `json:"occurredAt"`
	RequireAuth    bool            `json:"requireAuth"`
	App            json.RawMessage `json:"app"`
	Runtime        json.RawMessage `json:"runtime"`
	Error          json.RawMessage `json:"error"`
	Breadcrumbs    []string        `json:"breadcrumbs"`
}

// Fixed client projects submit only the public failure and component version.
// Keep the service and custom-project protocol independent.
func decodeClient(data []byte, project, device string, account *Account, now time.Time) (Report, error) {
	var body struct {
		EventID                             string
		OccurredAt                          int64
		Version, OS, Arch, BuildID, Process string
		DeploymentMode                      *string
		RequireAuth                         bool
		Error                               json.RawMessage
	}
	if len(data) > MaxBytes || !idPattern.MatchString(device) ||
		exactObject(data, "eventId occurredAt version os arch buildId process deploymentMode requireAuth error", &body) != nil ||
		!idPattern.MatchString(body.EventID) || body.OccurredAt <= now.Add(-retention).UnixMilli() ||
		body.OccurredAt > now.Add(5*time.Minute).UnixMilli() || !profile.ValidVersion(body.Version) ||
		!slices.Contains(systems, body.OS) || !slices.Contains([]string{"arm64", "x64", "amd64", "unknown"}, body.Arch) {
		return Report{}, ErrInvalid
	}
	if body.RequireAuth && account == nil {
		return Report{}, ErrAuthRequired
	}
	var failure struct {
		Severity, Module, Action, Code, Type string
		Frames                               []Frame
	}
	if exactObject(body.Error, "severity module action code type frames", &failure) != nil ||
		!slices.Contains(severities, failure.Severity) || failure.Frames == nil || len(failure.Frames) > 20 ||
		(project == "webclient" && failure.Module != "agent-webclient") {
		return Report{}, ErrInvalid
	}
	r := Report{DeviceID: device, Event: Event{
		EventID: body.EventID, OccurredAt: min(body.OccurredAt, now.UnixMilli()),
		BuildID: body.BuildID, Process: body.Process, Version: body.Version, OS: body.OS, Arch: body.Arch,
		Module: failure.Module, Action: failure.Action, Code: failure.Code,
		Severity: failure.Severity, ErrorType: failure.Type, Frames: failure.Frames, Breadcrumbs: []string{},
	}}
	if body.DeploymentMode != nil {
		if !profile.ValidDeployment(*body.DeploymentMode, body.OS) {
			return Report{}, ErrInvalid
		}
		r.DeploymentMode = *body.DeploymentMode
	}
	r.Host = "desktop"
	if project == "mobile" {
		r.Host = "mobile"
	}
	if project != "mobile" && (r.OS != "darwin" && r.OS != "win32" || r.Arch != "arm64" && r.Arch != "x64") {
		return Report{}, ErrInvalid
	}
	if (project == "mobile" && r.DeploymentMode != "mobile") || (project != "mobile" && r.DeploymentMode != "desktop_bundled") {
		return Report{}, ErrInvalid
	}
	if project == "platform" || project == "mobile" {
		if !acceptNative(project, &r.Event) {
			return Report{}, ErrInvalid
		}
		return withAccount(r, account), nil
	}
	if (project == "webclient") != (r.Process == "webclient") || !slices.Contains(processes, r.Process) || r.Process == "native" || (!buildPattern.MatchString(r.BuildID) && !(project == "desktop" && r.BuildID == "unknown" && len(r.Frames) == 0)) {
		return Report{}, ErrInvalid
	}
	if project == "webclient" {
		switch r.Action + "/" + r.Code {
		case "render/RENDER_FAILED", "navigate/LOAD_FAILED", "unknown/UNCAUGHT_EXCEPTION", "unknown/UNHANDLED_REJECTION":
		default:
			return Report{}, ErrInvalid
		}
	}
	return validateClient(r, project == "webclient", account)
}

func decodeReport(data []byte, id string, service bool, account *Account, now time.Time) (Report, error) {
	var body envelope
	if len(data) > MaxBytes || !idPattern.MatchString(id) || exactObject(data, "eventId occurredAt deploymentMode requireAuth app runtime error breadcrumbs", &body) != nil ||
		!idPattern.MatchString(body.EventID) || body.OccurredAt <= now.Add(-retention).UnixMilli() || body.OccurredAt > now.Add(5*time.Minute).UnixMilli() ||
		body.Breadcrumbs == nil || len(body.Breadcrumbs) > 20 {
		return Report{}, ErrInvalid
	}
	if body.RequireAuth && !service && account == nil {
		return Report{}, ErrAuthRequired
	}
	var app struct{ Version, BuildID string }
	var runtime struct{ Host, HostVersion, OS, Arch, Process string }
	var failure struct {
		Severity, Module, Action, Code, Type, Message string
		Frames                                        []Frame
	}
	fields := "severity module action code type frames"
	if service {
		fields += " message"
	}
	if exactObject(body.App, "version buildId", &app) != nil || exactObject(body.Runtime, "host hostVersion os arch process", &runtime) != nil ||
		exactObject(body.Error, fields, &failure) != nil || !slices.Contains(hosts, runtime.Host) || !slices.Contains(systems, runtime.OS) ||
		!slices.Contains([]string{"arm64", "x64", "amd64", "unknown"}, runtime.Arch) ||
		(runtime.HostVersion != "" && !versionPattern.MatchString(runtime.HostVersion)) ||
		!slices.Contains(severities, failure.Severity) || failure.Frames == nil || len(failure.Frames) > 20 {
		return Report{}, ErrInvalid
	}
	r := Report{
		DeviceID: id,
		Event: Event{
			EventID: body.EventID, OccurredAt: min(body.OccurredAt, now.UnixMilli()),
			Version: app.Version, BuildID: app.BuildID,
			Host: runtime.Host, HostVersion: runtime.HostVersion, OS: runtime.OS,
			Arch: runtime.Arch, Process: runtime.Process,
			Module: failure.Module, Action: failure.Action, Code: failure.Code,
			Severity: failure.Severity, ErrorType: failure.Type, Message: failure.Message,
			Frames: failure.Frames, Breadcrumbs: body.Breadcrumbs,
		},
	}
	if body.DeploymentMode != nil {
		if !profile.ValidDeployment(*body.DeploymentMode, r.OS) || service && *body.DeploymentMode != "standalone_linux" {
			return Report{}, ErrInvalid
		}
		r.DeploymentMode = *body.DeploymentMode
	}
	if service {
		if !validateService(&r.Event) {
			return Report{}, ErrInvalid
		}
		return r, nil
	}
	if r.Host == "server" || !profile.ValidVersion(r.Version) ||
		(r.BuildID != "unknown" && !buildPattern.MatchString(r.BuildID)) ||
		!slices.Contains(processes, r.Process) || (r.Process == "webclient" && r.BuildID == "unknown" && len(r.Frames) > 0) {
		return Report{}, ErrInvalid
	}
	return validateClient(r, r.Process == "webclient", account)
}

func withAccount(r Report, account *Account) Report {
	r.AuthMode = "anonymous"
	if account != nil {
		r.AuthMode = "authenticated"
		r.Account = account
	}
	return r
}
func validateClient(r Report, web bool, account *Account) (Report, error) {
	r = withAccount(r, account)
	if !slices.Contains(modules, r.Module) ||
		!slices.Contains(actions, r.Action) || !slices.Contains(codes, r.Code) ||
		!slices.Contains(errorTypes, r.ErrorType) {
		return Report{}, ErrInvalid
	}
	for _, frame := range r.Frames {
		isWeb := webPattern.MatchString(frame.File)
		if !isWeb && !entryPattern.MatchString(frame.File) && !chunkPattern.MatchString(frame.File) {
			return Report{}, ErrInvalid
		}
		if isWeb != web {
			return Report{}, ErrInvalid
		}
	}
	for _, action := range r.Breadcrumbs {
		if !slices.Contains(actions, action) {
			return Report{}, ErrInvalid
		}
	}
	return r, nil
}

func (e Event) issueID() string {
	key := strings.Join([]string{e.Process, e.Module, e.Action, e.Code}, "|")
	// Only known business failures have a stable identity across call sites.
	switch {
	case e.AuthMode == "service":
		key += "|" + e.ErrorType
	case slices.Contains([]string{"UPDATE_CHECKSUM_MISMATCH", "SERVICE_UNAVAILABLE", "AUTHENTICATION_FAILED", "PERMISSION_DENIED"}, e.Code):
	default:
		var top Frame
		if len(e.Frames) != 0 {
			top = e.Frames[0]

			// Ignore content hashes while keeping the chunk identity and coordinates.
			top.File = chunkPattern.ReplaceAllString(top.File, "$1")
			top.File = webPattern.ReplaceAllString(top.File, "$1")
		}
		key += fmt.Sprintf("|%s|%s|%d|%d", e.ErrorType, top.File, top.Line, top.Column)
	}
	digest := sha256.Sum256([]byte(key))
	return hex.EncodeToString(digest[:16])
}

func DecodeStatus(data []byte) (string, error) {
	var input struct {
		Status string `json:"status"`
	}
	if exactObject(data, "status", &input) != nil || !slices.Contains(statuses, input.Status) || input.Status == "regressed" {
		return "", ErrInvalid
	}
	return input.Status, nil
}
