package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/guarnz/deadvalues/internal/report"
	"github.com/guarnz/deadvalues/internal/retry"
)

var update = flag.Bool("update", false, "rewrite golden files")

func TestMain(m *testing.M) {
	retry.Delays = []time.Duration{0, 0}
	os.Exit(m.Run())
}

const (
	casesChart  = "../../testdata/charts/cases"
	casesValues = "../../testdata/values/cases.yaml"
)

func runCLI(t *testing.T, args ...string) (string, int) {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return runWithConfig(t, cfg, args...)
}

func runWithConfig(t *testing.T, cfg string, args ...string) (string, int) {
	t.Helper()
	var buf bytes.Buffer
	args = append(args, "--config", cfg, "--cache-dir", t.TempDir())
	code := run(BuildInfo{Version: "test"}, args, &buf)
	return buf.String(), code
}

type jsonKey struct {
	Key     string `json:"key"`
	Status  string `json:"status"`
	Detail  string `json:"detail"`
	Origins []struct {
		File string `json:"file"`
		Line int    `json:"line"`
	} `json:"origins"`
}

type jsonCheck struct {
	App    string    `json:"app"`
	Noise  int       `json:"noisyFields"`
	Keys   []jsonKey `json:"keys"`
	Counts map[string]int
}

// decodeReport decodes the results of a JSON report into v: a slice takes them all,
// anything else the only one.
func decodeReport(out string, v any) error {
	var env struct {
		SchemaVersion int             `json:"schemaVersion"`
		Command       string          `json:"command"`
		Results       json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		return err
	}
	if env.SchemaVersion != report.SchemaVersion || env.Command == "" {
		return fmt.Errorf("no report envelope")
	}
	if reflect.TypeOf(v).Elem().Kind() == reflect.Slice {
		return json.Unmarshal(env.Results, v)
	}
	var results []json.RawMessage
	if err := json.Unmarshal(env.Results, &results); err != nil {
		return err
	}
	if len(results) != 1 {
		return fmt.Errorf("%d results, want 1", len(results))
	}
	return json.Unmarshal(results[0], v)
}

func statuses(t *testing.T, out string) (jsonCheck, map[string]jsonKey) {
	t.Helper()
	var c jsonCheck
	if err := decodeReport(out, &c); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}
	m := map[string]jsonKey{}
	for _, k := range c.Keys {
		m[k.Key] = k
	}
	return c, m
}

func TestCheckClassifiesEveryCase(t *testing.T) {
	out, code := runCLI(t, "check", "--chart", casesChart, "-f", casesValues, "--release", "demo", "-o", "json")
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 (dead keys present)\n%s", code, out)
	}
	c, keys := statuses(t, out)

	want := map[string]string{
		"name":                      "REQUIRED",
		"replicas":                  "ALIVE",
		"image.repository":          "REDUNDANT",
		"image.tag":                 "ALIVE",
		"service.type":              "REDUNDANT",
		"service.prot":              "DEAD",
		"labels.team":               "ALIVE",
		"secretKey":                 "REDUNDANT",
		"message":                   "ALIVE",
		"features":                  "GROUP",
		"ingress.enabled":           "REDUNDANT",
		"ingress.host":              "CONDITIONAL",
		"monitoring.serviceMonitor": "CONDITIONAL",
		"env":                       "ALIVE",
		"sub.size":                  "CONDITIONAL",
	}
	for key, status := range want {
		got, ok := keys[key]
		if !ok {
			t.Errorf("%s: no finding", key)
			continue
		}
		if got.Status != status {
			t.Errorf("%s: status = %s, want %s (%s)", key, got.Status, status, got.Detail)
		}
	}
	if len(keys) != len(want) {
		t.Errorf("got %d findings, want %d: %v", len(keys), len(want), keys)
	}
	if !strings.Contains(keys["secretKey"].Detail, "fallback") {
		t.Errorf("secretKey detail = %q, want template fallback", keys["secretKey"].Detail)
	}
	if !strings.Contains(keys["ingress.host"].Detail, "ingress.enabled") {
		t.Errorf("ingress.host detail = %q, want toggle", keys["ingress.host"].Detail)
	}
	if !strings.Contains(keys["sub.size"].Detail, "sub.enabled") {
		t.Errorf("sub.size detail = %q, want toggle", keys["sub.size"].Detail)
	}
	if !strings.Contains(keys["monitoring.serviceMonitor"].Detail, "serves monitoring.coreos.com/v1/ServiceMonitor") {
		t.Errorf("monitoring.serviceMonitor detail = %q, want the API that gates it", keys["monitoring.serviceMonitor"].Detail)
	}
	if c.Noise == 0 {
		t.Error("randAlphaNum password should produce noisy fields")
	}
	if o := keys["service.prot"].Origins; len(o) != 1 || o[0].Line != 8 {
		t.Errorf("service.prot origins = %+v, want line 8", o)
	}
}

func TestCheckAPIVersions(t *testing.T) {
	out, _ := runCLI(t, "check", "--chart", casesChart, "-f", casesValues, "-o", "json",
		"--api-versions", "monitoring.coreos.com/v1/ServiceMonitor")
	_, keys := statuses(t, out)
	if s := keys["monitoring.serviceMonitor"].Status; s != "ALIVE" {
		t.Errorf("monitoring.serviceMonitor = %s, want ALIVE with the API version available", s)
	}
}

// bootstrapChart writes a chart whose serviceMonitor.trustCRDsExist only matters while the
// cluster does not serve monitoring.coreos.com/v1, as cilium's.
func bootstrapChart(t *testing.T, chart string) {
	t.Helper()
	writeFile(t, filepath.Join(chart, "Chart.yaml"), "apiVersion: v2\nname: repro\nversion: 0.1.0\n")
	writeFile(t, filepath.Join(chart, "values.yaml"), "serviceMonitor:\n  enabled: false\n  trustCRDsExist: false\n")
	writeFile(t, filepath.Join(chart, "templates", "validate.yaml"), `{{- if .Values.serviceMonitor.enabled }}
  {{- if not (.Capabilities.APIVersions.Has "monitoring.coreos.com/v1") }}
    {{- if not .Values.serviceMonitor.trustCRDsExist }}
      {{- fail "ServiceMonitor requires monitoring.coreos.com/v1 CRDs" }}
    {{- end }}
  {{- end }}
{{- end }}
`)
	writeFile(t, filepath.Join(chart, "templates", "configmap.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\ndata:\n  monitored: {{ .Values.serviceMonitor.enabled | quote }}\n")
}

func TestDeclaredAPIKeepsBootstrapKeys(t *testing.T) {
	dir := t.TempDir()
	chart := filepath.Join(dir, "chart")
	bootstrapChart(t, chart)
	vals := filepath.Join(dir, "values.yaml")
	writeFile(t, vals, "serviceMonitor:\n  enabled: true\n  trustCRDsExist: true\n")
	status := func(out string) string {
		_, keys := statuses(t, out)
		return keys["serviceMonitor.trustCRDsExist"].Status
	}

	out, _ := runCLI(t, "check", "--chart", chart, "-f", vals, "-o", "json", "--fail-on", "none", "--api-versions", "monitoring.coreos.com/v1/ServiceMonitor")
	if s := status(out); s != "ALIVE" {
		t.Errorf("with the API declared, trustCRDsExist = %s: it matters until the CRDs are installed", s)
	}
	cfg := filepath.Join(dir, "config.yaml")
	writeFile(t, cfg, "apiVersions:\n  - monitoring.coreos.com/v1/ServiceMonitor\n")
	out, _ = runWithConfig(t, cfg, "check", "--chart", chart, "-f", vals, "-o", "json", "--fail-on", "none")
	if s := status(out); s != "ALIVE" {
		t.Errorf("with the API in .deadvalues.yaml, trustCRDsExist = %s", s)
	}
	out, _ = runCLI(t, "check", "--chart", chart, "-f", vals, "-o", "json", "--fail-on", "none")
	if s := status(out); s != "REQUIRED" {
		t.Errorf("without the API, trustCRDsExist = %s, want REQUIRED", s)
	}
}

func TestDeadDetailSaysWhetherTheChartReadsTheKey(t *testing.T) {
	dir := t.TempDir()
	chart := filepath.Join(dir, "chart")
	writeFile(t, filepath.Join(chart, "Chart.yaml"), "apiVersion: v2\nname: web\nversion: 0.1.0\n")
	writeFile(t, filepath.Join(chart, "values.yaml"), "mode: a\nextra: b\nlegacy:\n  timeout: 30\nlabels: {}\n")
	writeFile(t, filepath.Join(chart, "templates", "cm.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n"+
		"  labels:\n    {{- range $k, $v := .Values.labels }}\n    {{- if ne $k \"skip\" }}\n    {{ $k }}: {{ $v | quote }}\n    {{- end }}\n    {{- end }}\n"+
		"data:\n  mode: {{ .Values.mode | quote }}\n  {{- if eq .Values.mode \"b\" }}\n  extra: {{ .Values.extra | quote }}\n  {{- end }}\n")
	vals := filepath.Join(dir, "values.yaml")
	writeFile(t, vals, "mode: a\nextra: c\nlegacy:\n  timeout: 60\nlabels:\n  skip: yes\n")
	out, _ := runCLI(t, "check", "--chart", chart, "-f", vals, "-o", "json", "--fail-on", "none")
	_, keys := statuses(t, out)
	for key, want := range map[string]string{
		"extra":          "read in web/templates/cm.yaml only under a condition the current values do not meet",
		"legacy.timeout": "no template mentions it",
		"labels.skip":    "(key not in chart values.yaml)",
	} {
		if k := keys[key]; k.Status != "DEAD" || !strings.Contains(k.Detail, want) {
			t.Errorf("%s = %+v, want DEAD with %q", key, k, want)
		}
	}
	if strings.Contains(keys["labels.skip"].Detail, "no template mentions it") {
		t.Error("labels is read by a range, so its keys are never said to go unmentioned")
	}
}

func TestExplainNamesTheDeadGroup(t *testing.T) {
	dir := t.TempDir()
	chart := filepath.Join(dir, "chart")
	writeFile(t, filepath.Join(chart, "Chart.yaml"), "apiVersion: v2\nname: probes\nversion: 0.1.0\n")
	writeFile(t, filepath.Join(chart, "values.schema.json"), `{"type": "object", "properties": {"probe": {"type": "object", "required": ["port"]}}}`)
	writeFile(t, filepath.Join(chart, "templates", "cm.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\ndata:\n  name: {{ .Values.name | quote }}\n")
	vals := filepath.Join(dir, "values.yaml")
	writeFile(t, vals, "name: web\nprobe:\n  port: 80\n  path: /\n")

	out, _ := runCLI(t, "explain", "probe.port", "--chart", chart, "-f", vals, "-o", "json")
	var e struct{ Group, Required string }
	if err := decodeReport(out, &e); err != nil || e.Group != "probe" || e.Required == "" {
		t.Errorf("probe.port cannot go alone, but probe can: want group probe (%v)\n%s", err, out)
	}
	out, _ = runCLI(t, "explain", "probe.port", "--chart", chart, "-f", vals, "--color", "never")
	if !strings.Contains(out, "has no effect: removing probe with everything in it changes nothing") {
		t.Errorf("table:\n%s", out)
	}
}

func TestSkipInTheConfig(t *testing.T) {
	root := t.TempDir()
	copyDir(t, casesChart, filepath.Join(root, "charts", "cases"))
	app := func(dir, name string) {
		writeFile(t, filepath.Join(root, dir, name+".yaml"), "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: "+name+
			"\nspec:\n  source:\n    repoURL: https://example.com/repo\n    path: charts/cases\n    helm:\n      values: |\n        name: "+name+"\n")
	}
	app("apps", "one")
	app("apps", "two")
	app("apps", "three")
	app("legacy", "old")
	cfg := filepath.Join(root, ".deadvalues.yaml")
	writeFile(t, cfg, "skip:\n  - one\n  - legacy\n")
	t.Chdir(t.TempDir())
	out, _ := runWithConfig(t, cfg, "scan", root, "--repo-root", root, "--skip", "two", "-o", "json", "--fail-on", "none")
	var names []string
	for _, c := range decodeChecks(t, out) {
		names = append(names, c.App)
	}
	if !slices.Equal(names, []string{"three"}) {
		t.Errorf("apps %v, want three: one by name and legacy/ as a directory from the config, two from --skip", names)
	}
}

// upgradeChart writes a chart whose hook.enabled only matters on an upgrade, and that fails to
// upgrade without a password, as the Bitnami charts do.
func upgradeChart(t *testing.T, dir string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "Chart.yaml"), "apiVersion: v2\nname: hooks\nversion: 0.1.0\n")
	writeFile(t, filepath.Join(dir, "values.yaml"), "name: app\npassword: \"\"\nhook:\n  enabled: true\n")
	writeFile(t, filepath.Join(dir, "templates", "configmap.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Values.name }}\n")
	writeFile(t, filepath.Join(dir, "templates", "hook.yaml"), "{{- if .Values.hook.enabled }}{{- if .Release.IsUpgrade }}\napiVersion: batch/v1\nkind: Job\nmetadata:\n  name: pre-upgrade\n{{- end }}{{- end }}\n")
	writeFile(t, filepath.Join(dir, "templates", "validate.yaml"), "{{- if and .Release.IsUpgrade (not .Values.password) }}{{ fail \"password is required on upgrade\" }}{{ end }}\n")
}

func TestKeysOnlyAnUpgradeReads(t *testing.T) {
	dir := t.TempDir()
	chart := filepath.Join(dir, "chart")
	upgradeChart(t, chart)
	for _, tt := range []struct{ values, hook string }{
		{"name: web\npassword: secret\nhook:\n  enabled: false\nunused: 1\n", "ALIVE"},
		{"name: web\nhook:\n  enabled: false\nunused: 1\n", "DEAD"},
	} {
		vals := filepath.Join(dir, "values.yaml")
		writeFile(t, vals, tt.values)
		out, _ := runCLI(t, "check", "--chart", chart, "-f", vals, "-o", "json", "--fail-on", "none")
		_, keys := statuses(t, out)
		if s := keys["hook.enabled"].Status; s != tt.hook {
			t.Errorf("hook.enabled = %s, want %s (an upgrade %s render)\n%s", s, tt.hook, map[string]string{"ALIVE": "can", "DEAD": "cannot"}[tt.hook], out)
		}
		if s := keys["unused"].Status; !strings.HasPrefix(s, "DEAD") {
			t.Errorf("unused = %s: no render reads it", s)
		}
	}
}

func TestExplainSaysWhenTheKeyMatters(t *testing.T) {
	dir := t.TempDir()
	upgrade, bootstrap := filepath.Join(dir, "upgrade"), filepath.Join(dir, "bootstrap")
	upgradeChart(t, upgrade)
	bootstrapChart(t, bootstrap)
	upVals, bootVals := filepath.Join(dir, "up.yaml"), filepath.Join(dir, "boot.yaml")
	writeFile(t, upVals, "name: web\npassword: secret\nhook:\n  enabled: false\n")
	writeFile(t, bootVals, "serviceMonitor:\n  enabled: true\n  trustCRDsExist: true\n")
	api, checked := "monitoring.coreos.com/v1/ServiceMonitor", "monitoring.coreos.com/v1"

	type explained struct {
		When, Required string
		MissingAPIs    []string
		Changes        []struct{ Object string }
	}
	var e explained
	out, _ := runCLI(t, "explain", "hook.enabled", "--chart", upgrade, "-f", upVals, "-o", "json")
	if err := decodeReport(out, &e); err != nil || e.When != "upgrade" || len(e.Changes) == 0 {
		t.Errorf("hook.enabled only changes an upgrade: want when upgrade with changes (%v)\n%s", err, out)
	}
	e = explained{}
	out, _ = runCLI(t, "explain", "name", "--chart", upgrade, "-f", upVals, "-o", "json")
	if err := decodeReport(out, &e); err != nil || e.When != "" || len(e.Changes) == 0 {
		t.Errorf("name changes every render: want no when (%v)\n%s", err, out)
	}
	e = explained{}
	out, _ = runCLI(t, "explain", "serviceMonitor.trustCRDsExist", "--chart", bootstrap, "-f", bootVals, "-o", "json", "--api-versions", api)
	if err := decodeReport(out, &e); err != nil || e.When != "bootstrap" || e.Required == "" || !slices.Contains(e.MissingAPIs, checked) {
		t.Errorf("trustCRDsExist only matters before the CRDs: want when bootstrap, required, %s missing (%v)\n%s", checked, err, out)
	}
	out, _ = runCLI(t, "explain", "serviceMonitor.trustCRDsExist", "--chart", bootstrap, "-f", bootVals, "--api-versions", api, "--color", "never")
	if !strings.Contains(out, "is required while the cluster does not serve "+checked+" yet") {
		t.Errorf("table:\n%s", out)
	}
}

var timing = regexp.MustCompile(`\d+ renders in [^,\n]+(, \d+ random fields ignored)?`)

func TestCheckTableGolden(t *testing.T) {
	out, _ := runCLI(t, "check", "--chart", casesChart, "-f", casesValues, "--release", "demo", "--color", "never", "--alive")
	out = timing.ReplaceAllString(out, "N renders in T")
	golden := filepath.Join("..", "..", "testdata", "golden", "check-cases.txt")
	if *update {
		if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if got := strings.ReplaceAll(out, "\r\n", "\n"); got != strings.ReplaceAll(string(want), "\r\n", "\n") {
		t.Errorf("table output differs from %s:\n%s", golden, got)
	}
}

func TestCheckMarkdownBySeverity(t *testing.T) {
	out, _ := runCLI(t, "check", "--chart", casesChart, "-f", casesValues, "--release", "demo", "-o", "markdown")
	var order []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "| ") && !strings.HasPrefix(line, "| Status") {
			order = append(order, strings.TrimSpace(strings.Split(line, "|")[2]))
		}
	}
	want := []string{"`service.prot`", "`ingress.host`", "`monitoring.serviceMonitor`", "`sub.size`",
		"`image.repository`", "`ingress.enabled`", "`secretKey`", "`service.type`"}
	if strings.Join(order, " ") != strings.Join(want, " ") {
		t.Errorf("markdown rows = %v, want %v", order, want)
	}
}

func TestFailOnAndIgnore(t *testing.T) {
	if _, code := runCLI(t, "check", "--chart", casesChart, "-f", casesValues, "--fail-on", "none"); code != 0 {
		t.Errorf("--fail-on none: exit %d, want 0", code)
	}
	if _, code := runCLI(t, "check", "--chart", casesChart, "-f", casesValues, "--fail-on", "bogus"); code != 2 {
		t.Errorf("--fail-on bogus: exit %d, want 2", code)
	}

	cfg := filepath.Join(t.TempDir(), ".deadvalues.yaml")
	body := "ignore:\n  - keys:\n      - service.prot\n      - monitoring\n"
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out, code := runWithConfig(t, cfg, "check", "--chart", casesChart, "-f", casesValues, "--color", "never")
	if code != 0 {
		t.Errorf("with ignores: exit %d, want 0\n%s", code, out)
	}
	if !strings.Contains(out, "2 ignored") {
		t.Errorf("summary should count ignored keys:\n%s", out)
	}
	for chart, want := range map[string]int{"cases": 0, "other": 1} {
		writeFile(t, cfg, "ignore:\n  - chart: "+chart+"\n    keys:\n      - service.prot\n      - monitoring\n")
		if out, code := runWithConfig(t, cfg, "check", "--chart", casesChart, "-f", casesValues, "--color", "never"); code != want {
			t.Errorf("ignore for chart %s: exit %d, want %d\n%s", chart, code, want, out)
		}
	}

	cfg2 := filepath.Join(t.TempDir(), ".deadvalues.yaml")
	if err := os.WriteFile(cfg2, []byte("failOn: none\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, code := runWithConfig(t, cfg2, "check", "--chart", casesChart, "-f", casesValues); code != 0 {
		t.Errorf("failOn from config: exit %d, want 0", code)
	}
	if _, code := runWithConfig(t, cfg2, "check", "--chart", casesChart, "-f", casesValues, "--fail-on", "dead"); code != 1 {
		t.Errorf("--fail-on overrides config: exit %d, want 1", code)
	}
	writeFile(t, cfg2, "failOn: false\n")
	if _, code := runWithConfig(t, cfg2, "check", "--chart", casesChart, "-f", casesValues); code != 0 {
		t.Errorf("failOn: false in the config is none: exit %d, want 0", code)
	}
	writeFile(t, cfg2, "failOn: true\n")
	if _, code := runWithConfig(t, cfg2, "check", "--chart", casesChart, "-f", casesValues); code != 2 {
		t.Errorf("failOn: true is not a level: exit %d, want 2", code)
	}
}

func TestUsageErrors(t *testing.T) {
	cases := [][]string{
		{"check"},
		{"check", "--app", "a.yaml", "--chart", "b"},
		{"check", "--chart", casesChart, "-o", "xml"},
		{"check", "--chart", casesChart, "--color", "sometimes"},
		{"scan"},
	}
	for _, args := range cases {
		if _, code := runCLI(t, args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

func TestColor(t *testing.T) {
	args := []string{"check", "--chart", casesChart, "-f", casesValues}
	tests := []struct {
		name  string
		env   map[string]string
		flags []string
		want  bool
	}{
		{"auto without terminal", nil, nil, false},
		{"always", nil, []string{"--color", "always"}, true},
		{"FORCE_COLOR", map[string]string{"FORCE_COLOR": "1"}, nil, true},
		{"NO_COLOR beats FORCE_COLOR", map[string]string{"NO_COLOR": "1", "FORCE_COLOR": "1"}, nil, false},
		{"always beats NO_COLOR", map[string]string{"NO_COLOR": "1"}, []string{"--color", "always"}, true},
		{"--no-color beats always", nil, []string{"--color", "always", "--no-color"}, false},
		{"json never colored", nil, []string{"--color", "always", "-o", "json"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("NO_COLOR", "")
			t.Setenv("FORCE_COLOR", "")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			out, _ := runCLI(t, append(append([]string{}, args...), tt.flags...)...)
			if got := strings.Contains(out, "\x1b["); got != tt.want {
				t.Errorf("colored = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestExplain(t *testing.T) {
	out, code := runCLI(t, "explain", "replicas", "--chart", casesChart, "-f", casesValues, "-o", "json")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	var e struct {
		Changes []struct{ Object, Field, Before, After string }
	}
	if err := decodeReport(out, &e); err != nil {
		t.Fatal(err)
	}
	if len(e.Changes) != 1 || e.Changes[0].Object != "Deployment/app" || e.Changes[0].Field != ".spec.replicas" ||
		e.Changes[0].Before != "3" || e.Changes[0].After != "1" {
		t.Errorf("changes = %+v", e.Changes)
	}

	if _, code := runCLI(t, "explain", "nope", "--chart", casesChart, "-f", casesValues); code != 2 {
		t.Errorf("unknown key: exit %d, want 2", code)
	}

	out, code = runCLI(t, "explain", "name", "--chart", casesChart, "-f", casesValues)
	if code != 0 || !strings.Contains(out, "is required: the render breaks without it") || !strings.Contains(out, "name is required") {
		t.Errorf("a required key is not a failure, and explain says why: exit %d\n%s", code, out)
	}
}

func TestPrune(t *testing.T) {
	data, err := os.ReadFile(casesValues)
	if err != nil {
		t.Fatal(err)
	}
	vals := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(vals, data, 0o644); err != nil {
		t.Fatal(err)
	}

	out, code := runCLI(t, "prune", "--chart", casesChart, "-f", vals, "--dry-run", "--color", "never")
	if code != 0 {
		t.Fatalf("dry run: exit %d\n%s", code, out)
	}
	if after, _ := os.ReadFile(vals); string(after) != string(data) {
		t.Fatal("dry run modified the file")
	}
	if !strings.Contains(out, "-  prot: 8080") {
		t.Errorf("dry run diff should remove service.prot:\n%s", out)
	}

	if out, code := runCLI(t, "prune", "--chart", casesChart, "-f", vals, "--yes"); code != 0 {
		t.Fatalf("prune: exit %d\n%s", code, out)
	}
	after, _ := os.ReadFile(vals)
	for _, gone := range []string{"prot:", "repository: nginx", "secretKey:", "enabled: false"} {
		if strings.Contains(string(after), gone) {
			t.Errorf("%q should be pruned:\n%s", gone, after)
		}
	}
	for _, kept := range []string{"tag: \"1.28\"", "host: app.example.com", "size: large", "team: core", "  - name: A", "serviceMonitor: true"} {
		if !strings.Contains(string(after), kept) {
			t.Errorf("%q should be kept:\n%s", kept, after)
		}
	}

	if out, code := runCLI(t, "check", "--chart", casesChart, "-f", vals); code != 0 {
		t.Errorf("after prune, check should pass: exit %d\n%s", code, out)
	}
}

func TestTestHooksDoNotHideDeadKeys(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "Chart.yaml"), "apiVersion: v2\nname: web\nversion: 0.1.0\n")
	writeFile(t, filepath.Join(dir, "values.yaml"), "replicaCount: 1\n")
	writeFile(t, filepath.Join(dir, "templates", "deployment.yaml"), "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n  replicas: {{ .Values.replicaCount }}\n")
	writeFile(t, filepath.Join(dir, "templates", "tests", "connection.yaml"), "apiVersion: v1\nkind: Pod\nmetadata:\n  name: web-test-{{ randAlphaNum 5 | lower }}\n  annotations:\n    helm.sh/hook: test-success\n")
	values := filepath.Join(t.TempDir(), "values.yaml")
	writeFile(t, values, "replicaCount: 2\nreplicaCountt: 3\n")

	out, _ := runCLI(t, "check", "--chart", dir, "-f", values, "-o", "json", "--fail-on", "none")
	_, keys := statuses(t, out)
	if keys["replicaCountt"].Status != "DEAD" || keys["replicaCount"].Status != "ALIVE" {
		t.Errorf("replicaCountt = %q, replicaCount = %q; a test Pod with a random name must not make every key alive\n%s",
			keys["replicaCountt"].Status, keys["replicaCount"].Status, out)
	}
}

func TestHelpAndVersionOutsideTerminal(t *testing.T) {
	out, code := runCLI(t)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if strings.Contains(out, bannerArt[1]) {
		t.Error("the banner must not be printed when stdout is not a terminal")
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "Docs and issues: "+projectURL) {
		t.Errorf("root help should end with the docs link:\n%s", out)
	}

	for _, args := range [][]string{{"version"}, {"--version"}} {
		out, code := runCLI(t, args...)
		if code != 0 || !strings.HasPrefix(out, "deadvalues test\ncommit:") {
			t.Errorf("%v outside a terminal must stay script-friendly: exit %d\n%s", args, code, out)
		}
	}
	if _, code := runCLI(t, "nope"); code != 2 {
		t.Errorf("an unknown command must still fail: exit %d", code)
	}
}

func TestBanner(t *testing.T) {
	var b bytes.Buffer
	printBanner(&b, report.Painter{}, "0.1.0")
	out := b.String()
	for _, l := range bannerArt {
		if !strings.Contains(out, l) {
			t.Errorf("missing art line %q", l)
		}
	}
	if !strings.Contains(out, "HELM VALUES DEAD CODE DETECTOR · v0.1.0") {
		t.Errorf("tagline:\n%s", out)
	}
	for _, l := range bannerArt {
		if len(l) > 80 {
			t.Errorf("art must fit 80 columns: %d", len(l))
		}
	}
}

func TestCheckMarksKeysFromSharedFiles(t *testing.T) {
	root := t.TempDir()
	copyDir(t, casesChart, filepath.Join(root, "charts", "cases"))
	data, _ := os.ReadFile(casesValues)
	writeFile(t, filepath.Join(root, "values", "cases.yaml"), string(data))
	app := func(name string) string {
		return `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: ` + name + `
spec:
  sources:
    - repoURL: https://example.com/repo
      ref: values
    - repoURL: https://example.com/repo
      path: charts/cases
      helm:
        valueFiles:
          - $values/values/cases.yaml
`
	}
	writeFile(t, filepath.Join(root, "apps", "one.yaml"), app("one"))
	writeFile(t, filepath.Join(root, "apps", "two.yaml"), app("two"))

	out, code := runCLI(t, "check", "--app", filepath.Join(root, "apps", "one.yaml"), "--repo-root", root, "--color", "never")
	if code != 0 {
		t.Errorf("keys in a shared file must not fail a single-app check: exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "SHARED") || !strings.Contains(out, "shared with two") || !strings.Contains(out, "in shared files (run scan)") {
		t.Errorf("expected SHARED keys pointing at the other app:\n%s", out)
	}

	if _, code := runCLI(t, "scan", filepath.Join(root, "apps"), "--repo-root", root); code != 1 {
		t.Errorf("scan sees every app, so a key no app uses is dead: exit %d", code)
	}
}

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// gitIn returns a function that runs git in root and fails the test on error.
func gitIn(t *testing.T, root string) func(args ...string) {
	return func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}
