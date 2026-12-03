package cli

import (
	"slices"

	"github.com/spf13/cobra"

	"github.com/guarnz/deadvalues/internal/compare"
	"github.com/guarnz/deadvalues/internal/probe"
	"github.com/guarnz/deadvalues/internal/report"
	"github.com/guarnz/deadvalues/internal/values"
)

func newExplainCmd(g *globals) *cobra.Command {
	var t targetFlags
	cmd := &cobra.Command{
		Use:   "explain <key>",
		Short: "Show which manifest fields a key affects",
		Long: `Show which manifest fields a key affects.

Renders the chart with and without the key and prints every field that
differs, grouped by Kubernetes object. When nothing differs, it also
renders as an upgrade and before the CRDs of the cluster are installed, as
scan does, and says when the key matters.`,
		Example: `  deadvalues explain service.type --app apps/example.yaml
  deadvalues explain service.type -f values.yaml`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			jobs, err := g.jobs(&t)
			if err != nil {
				return err
			}
			var out []*report.Explain
			for _, j := range jobs {
				path, ok := values.Resolve(j.vals.Values, args[0])
				if !ok {
					continue
				}
				out = append(out, g.explain(cmd, j, path))
			}
			if len(out) == 0 {
				return usageErr("key %q is not set in the values", args[0])
			}
			if err := g.emit(func(w *report.Writer) error { return w.Explains(out) }); err != nil {
				return err
			}
			for _, e := range out {
				if e.Error != "" {
					return &exitError{code: 2}
				}
			}
			return nil
		},
	}
	t.register(cmd.Flags(), true)
	return cmd
}

func (g *globals) explain(cmd *cobra.Command, j job, path []string) *report.Explain {
	v, _ := values.Lookup(j.vals.Values, path)
	e := &report.Explain{App: j.name, Key: values.Display(path), Value: v}
	r, err := g.renderer(cmd.Context(), j, j.ref)
	if err != nil {
		e.Error = err.Error()
		return e
	}
	e.Chart = r.Label()
	declared := r.DeclaredAPIVersions()
	withoutAPIs := r.WithoutAPIVersions(declared)
	apis := g.repoAPIs(cmd.Context(), j, r.MissingAPIVersions())
	if len(apis) > 0 {
		r = r.WithAPIVersions(apis)
	}
	rf := renderFunc(r)

	f, err := effectOf(rf, j.vals.Values, path)
	if err != nil {
		e.Error = "baseline render failed: " + err.Error()
		return e
	}
	if f.broke != nil {
		e.Required = f.broke.Error()
		e.Group = deadGroup(rf, j.vals.Values, path, f.base, f.noise)
		return e
	}
	e.Changes = f.changes
	if len(e.Changes) > 0 {
		return e
	}
	if !j.installOnly && r.UsesUpgrade() {
		if f, err := effectOf(renderFunc(r.AsUpgrade()), j.vals.Values, path); err == nil && f.matters(nil) {
			e.When, e.Changes = "upgrade", f.changes
			e.Required = errText(f.broke)
			return e
		}
	}
	if missing := slices.Concat(declared, apis); len(missing) > 0 {
		apisFix := func(without map[string]interface{}) bool {
			_, err := rf(without)
			return err == nil
		}
		f, err := effectOf(renderFunc(withoutAPIs), j.vals.Values, path)
		if err != nil || !f.matters(apisFix) {
			return e
		}
		for _, api := range missing {
			if one, err := effectOf(renderFunc(r.WithoutAPIVersions([]string{api})), j.vals.Values, path); err == nil && one.matters(apisFix) {
				f, missing = one, []string{api}
				break
			}
		}
		e.When, e.MissingAPIs, e.Changes = "bootstrap", missing, f.changes
		e.Required = errText(f.broke)
	}
	return e
}

type effect struct {
	base    compare.Snapshot
	noise   map[string]bool
	without map[string]interface{}
	changes []compare.Change
	broke   error
}

// effectOf renders vals with and without path; err is set when vals alone do not render.
func effectOf(rf probe.RenderFunc, vals map[string]interface{}, path []string) (effect, error) {
	base, err := rf(values.CopyMap(vals))
	if err != nil {
		return effect{}, err
	}
	again, err := rf(values.CopyMap(vals))
	if err != nil {
		return effect{}, err
	}
	f := effect{base: base, noise: compare.Noise(base, again), without: values.CopyMap(vals)}
	values.Delete(f.without, path)
	snap, err := rf(values.CopyMap(f.without))
	if err != nil {
		f.broke = err
		return f, nil
	}
	f.changes = compare.Changes(base, snap, f.noise)
	return f, nil
}

// matters tells whether removing the key changes the render, or breaks it when breaks agrees,
// as reviveDeadKeys decides for scan.
func (f effect) matters(breaks func(map[string]interface{}) bool) bool {
	if f.broke != nil {
		return breaks == nil || breaks(f.without)
	}
	return len(f.changes) > 0
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// deadGroup returns the map that holds path when the key cannot go alone, as a port a schema
// requires, but removing that map changes nothing: the key is dead with it, as scan says.
func deadGroup(render probe.RenderFunc, vals map[string]interface{}, path []string, base compare.Snapshot, noise map[string]bool) string {
	for i := len(path) - 1; i > 0; i-- {
		without := values.CopyMap(vals)
		values.Delete(without, path[:i])
		snap, err := render(without)
		if err != nil {
			continue
		}
		if len(compare.Changes(base, snap, noise)) == 0 {
			return values.Display(path[:i])
		}
		return ""
	}
	return ""
}
