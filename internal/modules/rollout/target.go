// Package rollout evaluates read-only release metadata and feature flags.
package rollout

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/linlay/error-hub-server/internal/modules/profile"
	"github.com/linlay/error-hub-server/internal/platform"
)

type Context struct {
	Mode    string `json:"deploymentMode"`
	Channel string `json:"channel"`
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Nonce   string `json:"nonce,omitempty"`
}

const Fields = "deploymentMode channel version os arch nonce"

func validChannel(s string) bool {
	return slices.Contains([]string{"stable", "beta", "canary", "internal"}, s)
}
func validArch(s string) bool { return s == "arm64" || s == "x64" || s == "amd64" }
func (c Context) Valid() bool {
	return profile.ValidDeployment(c.Mode, c.OS) && validChannel(c.Channel) && (validArch(c.Arch) || c.Mode == "mobile" && c.Arch == "unknown") && profile.ValidVersion(c.Version) && (c.Nonce == "" || profile.ValidID.MatchString(c.Nonce))
}

// The accepted profile grammar has three numeric fields and optionally a
// prerelease label and a numeric sequence. Stable follows all prereleases.
func compare(a, b string) int {
	x, y := strings.SplitN(a, "-", 2), strings.SplitN(b, "-", 2)
	number := func(s string) int { v, _ := strconv.Atoi(s); return v }
	ax, bx := strings.Split(x[0], "."), strings.Split(y[0], ".")
	for i := range 3 {
		if n := cmp.Compare(number(ax[i]), number(bx[i])); n != 0 {
			return n
		}
	}
	if len(x) != len(y) || len(x) == 1 {
		return cmp.Compare(len(y), len(x))
	}
	p, i, _ := strings.Cut(x[1], ".")
	q, j, _ := strings.Cut(y[1], ".")
	return cmp.Or(strings.Compare(p, q), cmp.Compare(number(i), number(j)))
}

type Rule struct {
	Percent  int      `json:"percent"`
	Channel  string   `json:"channel,omitempty"`
	Mode     string   `json:"deploymentMode,omitempty"`
	OS       string   `json:"os,omitempty"`
	Min      string   `json:"minVersion,omitempty"`
	Max      string   `json:"maxVersion,omitempty"`
	Subjects []string `json:"subjects,omitempty"`
}

func ValidSubject(s string) bool {
	return len(s) > 0 && len(s) <= 256 && strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}

func (r *Rule) UnmarshalJSON(data []byte) error {
	type wire Rule
	v := wire{Percent: -1}
	if platform.ExactObject(data, "percent channel deploymentMode os minVersion maxVersion subjects", &v) != nil ||
		v.Percent < 0 || v.Percent > 100 || v.Channel != "" && !validChannel(v.Channel) ||
		v.Mode != "" && !profile.ValidMode(v.Mode) || v.OS != "" && !profile.ValidOS(v.OS) ||
		v.Mode != "" && v.OS != "" && !profile.ValidDeployment(v.Mode, v.OS) ||
		v.Min != "" && !profile.ValidVersion(v.Min) || v.Max != "" && !profile.ValidVersion(v.Max) ||
		v.Min != "" && v.Max != "" && compare(v.Min, v.Max) > 0 || len(v.Subjects) > 100 {
		return platform.ErrInvalidJSON
	}
	for _, s := range v.Subjects {
		if !ValidSubject(s) {
			return platform.ErrInvalidJSON
		}
	}
	*r = Rule(v)
	return nil
}

type Flag struct {
	Key         string `json:"key"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
	Rules       []Rule `json:"rules"`
}
type Artifact struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
	URL  string `json:"url"`
	SHA  string `json:"sha256"`
}
type Channel struct {
	Channel   string     `json:"channel"`
	Version   string     `json:"version"`
	Notes     string     `json:"releaseNotes"`
	Artifacts []Artifact `json:"artifacts"`
	Rules     []Rule     `json:"rules"`
}
type Draft struct {
	Flags    []Flag    `json:"flags"`
	Channels []Channel `json:"channels"`
}

var flagKey = regexp.MustCompile("^[a-z][a-z0-9_-]{0,63}$")
var digest = regexp.MustCompile("^[0-9a-f]{64}$")

func (a *Artifact) UnmarshalJSON(data []byte) error {
	type wire Artifact
	var v wire
	if platform.ExactObject(data, "os arch url sha256", &v) != nil || !profile.ValidOS(v.OS) || !validArch(v.Arch) || !digest.MatchString(v.SHA) || len(v.URL) > 1024 {
		return platform.ErrInvalidJSON
	}
	u, err := url.Parse(v.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.ContainsAny(v.URL, " \\") {
		return platform.ErrInvalidJSON
	}
	*a = Artifact(v)
	return nil
}
func validRules(rules []Rule, channel string) bool {
	if len(rules) < 1 || len(rules) > 10 {
		return false
	}
	for _, r := range rules {
		if r.Channel != "" && channel != "" && r.Channel != channel {
			return false
		}
	}
	return true
}
func (f *Flag) UnmarshalJSON(data []byte) error {
	type wire Flag
	var v wire
	if platform.ExactObject(data, "key description enabled rules", &v) != nil || !flagKey.MatchString(v.Key) || len(v.Description) > 300 || !validRules(v.Rules, "") {
		return platform.ErrInvalidJSON
	}
	*f = Flag(v)
	return nil
}
func (c *Channel) UnmarshalJSON(data []byte) error {
	type wire Channel
	var v wire
	if platform.ExactObject(data, "channel version releaseNotes artifacts rules", &v) != nil || !validChannel(v.Channel) || !profile.ValidVersion(v.Version) || len(v.Notes) > 4096 || !validRules(v.Rules, v.Channel) || len(v.Artifacts) == 0 || len(v.Artifacts) > 15 {
		return platform.ErrInvalidJSON
	}
	seen := map[string]bool{}
	for _, a := range v.Artifacts {
		key := a.OS + "/" + a.Arch
		if seen[key] {
			return platform.ErrInvalidJSON
		}
		seen[key] = true
	}
	*c = Channel(v)
	return nil
}

type Release struct {
	Channel string `json:"channel"`
	Version string `json:"version"`
	Notes   string `json:"releaseNotes"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	URL     string `json:"url"`
	SHA     string `json:"sha256"`
}
type Result struct {
	Flags   map[string]bool `json:"flags"`
	Release *Release        `json:"release,omitempty"`
}

func Matches(project, device, subject string, c Context, key string, rules []Rule) bool {
	h := sha256.Sum256([]byte(project + "\x00" + key + "\x00" + device))
	bucket := int(binary.BigEndian.Uint32(h[:4]) % 100)
	for _, r := range rules {
		if bucket < r.Percent && (r.Channel == "" || r.Channel == c.Channel) && (r.OS == "" || r.OS == c.OS) && (r.Mode == "" || r.Mode == c.Mode) &&
			(r.Min == "" || compare(c.Version, r.Min) >= 0) && (r.Max == "" || compare(c.Version, r.Max) <= 0) &&
			(len(r.Subjects) == 0 || slices.Contains(r.Subjects, subject)) {
			return true
		}
	}
	return false
}
func (d Draft) Evaluate(project, device, subject string, c Context) Result {
	out := Result{Flags: map[string]bool{}}
	for _, f := range d.Flags {
		out.Flags[f.Key] = f.Enabled && Matches(project, device, subject, c, "flag:"+f.Key, f.Rules)
	}
	for _, ch := range d.Channels {
		if c.Channel != ch.Channel {
			continue
		}
		for _, a := range ch.Artifacts {
			if a.OS == c.OS && a.Arch == c.Arch {
				if enabled, configured := out.Flags["updates"]; (configured && !enabled) || compare(ch.Version, c.Version) <= 0 || !Matches(project, device, subject, c, "channel:"+ch.Channel, ch.Rules) {
					out.Flags["updates"] = false
					return out
				}
				out.Release = &Release{ch.Channel, ch.Version, ch.Notes, a.OS, a.Arch, a.URL, a.SHA}
				break
			}
		}
	}
	return out
}
