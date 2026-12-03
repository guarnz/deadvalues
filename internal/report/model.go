// Package report turns probe and diff results into user-facing reports and
// writes them as table, json, markdown, sarif or GitHub annotations.
package report

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/guarnz/deadvalues/internal/compare"
	"github.com/guarnz/deadvalues/internal/diff"
	"github.com/guarnz/deadvalues/internal/probe"
	"github.com/guarnz/deadvalues/internal/values"
)

type Key struct {
	Key     string          `json:"key"`
	Path    []string        `json:"path"`
	Status  string          `json:"status"`
	Value   interface{}     `json:"value"`
	Default interface{}     `json:"default,omitempty"`
	Detail  string          `json:"detail,omitempty"`
	Origins []values.Origin `json:"origins,omitempty"`
	Ignored bool            `json:"ignored,omitempty"`
	UsedBy  string          `json:"usedBy,omitempty"`
	// SharedWith lists other Applications loading the same values file when
	// only this app was analyzed: the key may be used by them.
	SharedWith []string `json:"sharedWith,omitempty"`

	status probe.Status
}

// Label is the status shown to the user.
func (k Key) Label() string {
	if len(k.SharedWith) > 0 {
		return "SHARED"
	}
	return k.Status
}

type Check struct {
	App      string         `json:"app"`
	AppFile  string         `json:"appFile,omitempty"`
	Chart    string         `json:"chart"`
	Values   []string       `json:"values"`
	Renders  int64          `json:"renders"`
	Millis   int64          `json:"durationMs"`
	Noise    int            `json:"noisyFields"`
	Keys     []Key          `json:"keys"`
	Counts   map[string]int `json:"counts"`
	Ignored  int            `json:"ignored"`
	Shared   int            `json:"usedByOtherApps"`
	Notes    []string       `json:"notes,omitempty"`
	Unproven int            `json:"sharedUnverified"`
	Skipped  string         `json:"skipped,omitempty"`
	// SkipKind is why Skipped: SkipUnsupported, SkipNotApplied or SkipUnavailable.
	SkipKind string `json:"skipKind,omitempty"`
	Error    string `json:"error,omitempty"`
}

// ResolveShared handles values files and patches several targets load: a key with no effect
// in one chart but used by another chart through the same file is not reported.
func ResolveShared(cs []*Check) {
	users := map[string][]*Check{}
	add := func(f string, c *Check) {
		if !slices.Contains(users[f], c) {
			users[f] = append(users[f], c)
		}
	}
	for _, c := range cs {
		for _, f := range c.Values {
			add(f, c)
		}
		for _, k := range c.Keys {
			for _, o := range k.Origins {
				if o.IsFile && o.Prefix != nil {
					add(o.File, c)
				}
			}
		}
	}
	for _, c := range cs {
		for i := range c.Keys {
			k := &c.Keys[i]
			if k.Ignored || k.status.Effective() {
				continue
			}
			by := usedElsewhere(c, k, users)
			if by == "" {
				continue
			}
			k.UsedBy = by
			c.Counts[k.Status]--
			c.Shared++
		}
	}
}

// MarkShared marks no-effect keys that come only from files other apps also load as
// SHARED, left to scan and never failing; users maps a normalized path to those apps.
func MarkShared(c *Check, users map[string][]string, norm func(string) string) {
	for i := range c.Keys {
		k := &c.Keys[i]
		if k.Ignored || k.UsedBy != "" || k.status.Effective() || len(k.Origins) == 0 {
			continue
		}
		var apps []string
		shared := true
		for _, o := range k.Origins {
			names := users[norm(o.File)]
			if !o.IsFile || o.Prefix != nil || len(names) == 0 {
				shared = false
				break
			}
			for _, n := range names {
				if !contains(apps, n) {
					apps = append(apps, n)
				}
			}
		}
		if !shared {
			continue
		}
		k.SharedWith = apps
		k.Detail = short(k.Value) + "  (no effect in this chart; the file is shared with " + listApps(apps) + ", run scan to check them)"
		c.Counts[k.Status]--
		c.Unproven++
	}
}

func listApps(apps []string) string {
	if len(apps) <= 3 {
		return strings.Join(apps, ", ")
	}
	return strings.Join(apps[:3], ", ") + fmt.Sprintf(" and %d more", len(apps)-3)
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func usedElsewhere(c *Check, k *Key, users map[string][]*Check) string {
	for _, o := range k.Origins {
		if !o.IsFile {
			return ""
		}
		for _, other := range users[o.File] {
			// Values inside a manifest are shared only line by line, as a patch several releases
			// include; a HelmRelease's own spec.values belongs to it alone.
			if other == c || (o.Prefix != nil && !other.setsAt(o)) {
				continue
			}
			if s, ok := other.status(k.Path); ok && s.Effective() {
				return other.App
			}
		}
	}
	return ""
}

func (c *Check) setsAt(o values.Origin) bool {
	for _, k := range c.Keys {
		if slices.ContainsFunc(k.Origins, func(x values.Origin) bool { return x.File == o.File && x.Doc == o.Doc && x.Line == o.Line }) {
			return true
		}
	}
	return false
}

func (c *Check) status(path []string) (probe.Status, bool) {
	for i := len(path); i > 0; i-- {
		key := values.Key(path[:i])
		for _, k := range c.Keys {
			if values.Key(k.Path) == key {
				return k.status, true
			}
		}
	}
	return 0, false
}

func NewCheck(app, appFile, chart string, set *values.Set, res *probe.Result, ignored func([]string) bool, took time.Duration) *Check {
	c := &Check{
		App:     app,
		AppFile: appFile,
		Chart:   chart,
		Values:  append([]string(nil), set.Sources...),
		Renders: res.Renders,
		Millis:  took.Milliseconds(),
		Noise:   len(res.Noise),
		Counts:  map[string]int{},
	}
	for _, f := range res.Findings {
		k := Key{
			Key:     f.Key(),
			Path:    f.Path,
			Status:  f.Status.String(),
			Value:   f.Value,
			Detail:  findingDetail(f),
			Origins: append([]values.Origin(nil), set.Origins(f.Path)...),
			Ignored: ignored != nil && ignored(f.Path),
			status:  f.Status,
		}
		if f.HasDefault {
			k.Default = f.Default
		}
		c.Keys = append(c.Keys, k)
		if k.Ignored {
			c.Ignored++
			continue
		}
		c.Counts[k.Status]++
	}
	return c
}

// Restrict keeps only the keys set in files (normalized with norm) and recomputes the
// counts, for when the user asked about specific values files.
func (c *Check) Restrict(files map[string]bool, norm func(string) string) {
	var kept []Key
	for _, k := range c.Keys {
		for _, o := range k.Origins {
			if o.IsFile && files[norm(o.File)] {
				kept = append(kept, k)
				break
			}
		}
	}
	c.Keys = kept
	c.Counts = map[string]int{}
	c.Ignored = 0
	for _, k := range c.Keys {
		if k.Ignored {
			c.Ignored++
			continue
		}
		c.Counts[k.Status]++
	}
	var vals []string
	for _, v := range c.Values {
		if files[norm(v)] {
			vals = append(vals, v)
		}
	}
	c.Values = vals
}

func Failed(app string, err error) *Check {
	return &Check{App: app, Error: err.Error(), Counts: map[string]int{}}
}

// Kinds of Check.SkipKind: a source deadvalues does not read yet, an app nothing
// deploys, and an app it could not reach.
const (
	SkipUnsupported = "unsupported"
	SkipNotApplied  = "notApplied"
	SkipUnavailable = "unavailable"
)

// NotAnalyzed reports an app that was found but not analyzed; it is not an error.
func NotAnalyzed(app, reason, kind string) *Check {
	if kind == "" {
		kind = SkipUnavailable
	}
	return &Check{App: app, Skipped: reason, SkipKind: kind, Counts: map[string]int{}}
}

// SkipLabel names why the app was not analyzed, for the reports.
func (c *Check) SkipLabel() string {
	switch c.SkipKind {
	case SkipUnsupported:
		return "not supported yet"
	case SkipNotApplied:
		return "not applied"
	}
	return "not analyzed"
}

func findingDetail(f probe.Finding) string {
	switch f.Status {
	case probe.Redundant:
		if f.Implicit {
			return short(f.Value) + "  (= fallback hardcoded in the template)"
		}
		return "= chart default " + short(f.Default)
	case probe.Dead:
		why := "no effect with the current values"
		switch {
		case f.ReadIn != "":
			why = "read in " + f.ReadIn + " only under a condition the current values do not meet"
		case f.Unread:
			why = "no template mentions it"
		}
		if !f.HasDefault {
			if f.ReadIn == "" {
				return short(f.Value) + "  (key not in chart values.yaml)"
			}
			return short(f.Value) + "  (key not in chart values.yaml; " + why + ")"
		}
		return short(f.Value) + "  (chart default " + outline(f.Default) + "; " + why + ")"
	case probe.Conditional:
		if len(f.RequiresAPI) > 0 {
			return short(f.Value) + "  (only when the cluster serves " + strings.Join(f.RequiresAPI, " + ") + ")"
		}
		when := make([]string, len(f.Toggles))
		for i, t := range f.Toggles {
			when[i] = values.Display(t) + "=true"
		}
		return short(f.Value) + "  (only when " + strings.Join(when, " and ") + ")"
	case probe.Group:
		return short(f.Value) + "  (only effective as a group)"
	default:
		return short(f.Value)
	}
}

// Problem reports whether the key is at or above the failOn threshold.
func (k Key) Problem(failOn string) bool {
	if k.Ignored || k.UsedBy != "" || len(k.SharedWith) > 0 {
		return false
	}
	switch failOn {
	case "dead":
		return k.status == probe.Dead
	case "conditional":
		return k.status == probe.Dead || k.status == probe.Conditional
	case "redundant":
		return k.status == probe.Dead || k.status == probe.Conditional || k.status == probe.Redundant
	default:
		return false
	}
}

func (k Key) Reportable() bool {
	return !k.Ignored && k.UsedBy == "" && len(k.SharedWith) == 0 && !k.status.Effective()
}

func (c *Check) Problems(failOn string) int {
	n := 0
	for _, k := range c.Keys {
		if k.Problem(failOn) {
			n++
		}
	}
	return n
}

type Change struct {
	Key        string          `json:"key"`
	Path       []string        `json:"path"`
	Kind       string          `json:"kind"`
	From       string          `json:"from,omitempty"`
	To         string          `json:"to,omitempty"`
	Value      interface{}     `json:"value,omitempty"`
	OldDefault interface{}     `json:"oldDefault,omitempty"`
	NewDefault interface{}     `json:"newDefault,omitempty"`
	Detail     string          `json:"detail"`
	Origins    []values.Origin `json:"origins,omitempty"`
	Ignored    bool            `json:"ignored,omitempty"`
	Template   string          `json:"template,omitempty"`

	kind diff.Kind
}

type Diff struct {
	App        string         `json:"app"`
	AppFile    string         `json:"appFile,omitempty"`
	Chart      string         `json:"chart"`
	From       string         `json:"from"`
	To         string         `json:"to"`
	AppVersion *AppVersion    `json:"appVersion,omitempty"`
	Values     []string       `json:"values"`
	Renders    int64          `json:"renders"`
	Millis     int64          `json:"durationMs"`
	Changes    []Change       `json:"changes"`
	Counts     map[string]int `json:"counts"`
	Error      string         `json:"error,omitempty"`
}

// AppVersion is the appVersion of Chart.yaml before and after a bump that changes it.
type AppVersion struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Major bool   `json:"major,omitempty"`
}

// NewAppVersion is nil when the appVersion is missing on a side or did not change.
func NewAppVersion(from, to string) *AppVersion {
	if from == "" || to == "" || from == to {
		return nil
	}
	a := &AppVersion{From: from, To: to}
	old, err1 := semver.NewVersion(from)
	cur, err2 := semver.NewVersion(to)
	a.Major = err1 == nil && err2 == nil && old.Major() != cur.Major()
	return a
}

func (a *AppVersion) String() string {
	s := "app " + a.From + " → " + a.To
	if a.Major {
		s += " (major)"
	}
	return s
}

func NewDiff(app, appFile, chart, from, to string, set *values.Set, ts []diff.Transition, renders int64, ignored func([]string) bool, took time.Duration) *Diff {
	d := &Diff{App: app, AppFile: appFile, Chart: chart, From: from, To: to, Values: append([]string(nil), set.Sources...), Renders: renders, Millis: took.Milliseconds(), Counts: map[string]int{}}
	for _, t := range ts {
		c := Change{
			Key:        t.Key(),
			Path:       t.Path,
			Kind:       t.Kind.String(),
			OldDefault: t.OldDefault,
			NewDefault: t.NewDefault,
			Detail:     transitionDetail(t),
			Ignored:    ignored != nil && ignored(t.Path),
			kind:       t.Kind,
		}
		if t.HasValue {
			c.From, c.To, c.Value = t.From.String(), t.To.String(), t.Value
			c.Origins = append([]values.Origin(nil), set.Origins(t.Path)...)
		}
		d.Changes = append(d.Changes, c)
		if !c.Ignored {
			d.Counts[c.Kind]++
		}
	}
	return d
}

func FailedDiff(app string, err error) *Diff {
	return &Diff{App: app, Error: err.Error(), Counts: map[string]int{}}
}

// RejectedDiff is a bump whose new chart does not render with the values that rendered the old
// one: one BREAKING change with no key, the chart's message and where it comes from.
func RejectedDiff(app, appFile, chart, from, to string, set *values.Set, err error, renders int64, took time.Duration) *Diff {
	msg, template := renderFailure(err)
	detail := "the new chart does not render with your values: " + msg
	if template != "" {
		detail = "the new chart does not render with your values (" + template + "): " + msg
	}
	return &Diff{
		App: app, AppFile: appFile, Chart: chart, From: from, To: to,
		Values: append([]string(nil), set.Sources...), Renders: renders, Millis: took.Milliseconds(),
		Changes: []Change{{Path: []string{}, Kind: diff.Breaking.String(), Detail: detail, Template: template, kind: diff.Breaking}},
		Counts:  map[string]int{diff.Breaking.String(): 1},
	}
}

var templateAt = regexp.MustCompile(`(?:execution error at \(|template: )([^():\s]+):(\d+):\d+\)?: `)

// renderFailure splits a Helm render error into the chart's message, on one line, and the
// template:line that raised it, or values.schema.json when the schema rejected the values.
func renderFailure(err error) (msg, template string) {
	msg = err.Error()
	if m := templateAt.FindStringSubmatchIndex(msg); m != nil {
		return oneLine(msg[m[1]:]), msg[m[2]:m[3]] + ":" + msg[m[4]:m[5]]
	}
	if strings.Contains(msg, "values don't meet the specifications of the schema") {
		return oneLine(msg), "values.schema.json"
	}
	return oneLine(msg), ""
}

var banner = regexp.MustCompile(`^#{3,}|#{3,}$`)

// oneLine joins a chart's message, dropping the ### banners some charts draw around it.
func oneLine(s string) string {
	var parts []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(banner.ReplaceAllString(strings.TrimSpace(l), "")); l != "" {
			parts = append(parts, l)
		}
	}
	return strings.Join(parts, " ")
}

func transitionDetail(t diff.Transition) string {
	switch t.Kind {
	case diff.Breaking:
		return t.From.String() + " → " + t.To.String()
	case diff.Pinned:
		return fmt.Sprintf("%s → %s (default %s → %s; your value now pins the old behavior)", t.From, t.To, short(t.OldDefault), short(t.NewDefault))
	case diff.Changed:
		return fmt.Sprintf("default %s → %s (you do not set it; the manifests change)", short(t.OldDefault), short(t.NewDefault))
	default:
		return t.From.String() + " → " + t.To.String()
	}
}

// Problem reports whether the change is at or above the failOn threshold.
func (c Change) Problem(failOn string) bool {
	if c.Ignored {
		return false
	}
	switch failOn {
	case "breaking":
		return c.kind == diff.Breaking
	case "pinned":
		return c.kind == diff.Breaking || c.kind == diff.Pinned
	case "changed":
		return c.kind == diff.Breaking || c.kind == diff.Pinned || c.kind == diff.Changed
	default:
		return false
	}
}

func (d *Diff) Problems(failOn string) int {
	n := 0
	for _, c := range d.Changes {
		if c.Problem(failOn) {
			n++
		}
	}
	return n
}

type Explain struct {
	App     string           `json:"app"`
	Chart   string           `json:"chart"`
	Key     string           `json:"key"`
	Value   interface{}      `json:"value"`
	Changes []compare.Change `json:"changes"`
	// Required is why the render breaks without the key.
	Required string `json:"required,omitempty"`
	// Group is the map to remove with the key when that changes nothing: it is dead with it.
	Group       string   `json:"group,omitempty"`
	When        string   `json:"when,omitempty"`
	MissingAPIs []string `json:"missingAPIs,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// Situation says when the changes or the requirement apply, after a space, or nothing.
func (e *Explain) Situation() string {
	switch e.When {
	case "upgrade":
		return " on an upgrade (as Flux and helm upgrade render)"
	case "bootstrap":
		return " while the cluster does not serve " + strings.Join(e.MissingAPIs, ", ") + " yet (before its CRDs are installed)"
	}
	return ""
}

func short(v interface{}) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return truncate(string(b))
}

// outline names a map by its keys and a list by its length, so a sentence
// does not carry a whole JSON object.
func outline(v interface{}) string {
	switch t := v.(type) {
	case map[string]interface{}:
		if len(t) > 0 {
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			return truncate("{" + strings.Join(keys, ", ") + "}")
		}
	case []interface{}:
		if len(t) == 1 {
			return "[1 item]"
		}
		if len(t) > 1 {
			return fmt.Sprintf("[%d items]", len(t))
		}
	}
	return short(v)
}

func truncate(s string) string {
	if len(s) > 60 {
		return s[:57] + "..."
	}
	return s
}
