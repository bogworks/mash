package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogworks/mash/scripts/scale/record"
)

var scaleX = strings.Repeat("a", 40)

// scaleSums are what the faked build of the candidate gives.
var scaleSums = map[string]string{"mash": rsha("scale mash"), "mashctl": rsha("scale mashctl")}

// goodScale is a record that passes for commit x with these binaries.
func goodScale(x string, sums map[string]string) record.Record {
	start := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	rec := record.Record{Schema: record.SchemaVersion, Commit: x, Binaries: maps.Clone(sums), RunID: "run-1",
		Profile: record.Standard(), Start: start, End: start.Add(time.Hour), Checks: record.NewChecks(), Result: record.Passed}
	for i := range rec.Checks {
		rec.Checks[i].Status = record.Pass
	}
	for n := 1; n <= rec.Profile.Machines; n++ {
		rec.Machines = append(rec.Machines, record.Machine{Number: n, Host: fmt.Sprintf("host%d", n)})
	}
	return rec
}

func writeScale(t *testing.T, rec record.Record) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "record.json")
	if err := record.WriteFile(p, rec); err != nil {
		t.Fatal(err)
	}
	return p
}

// runScale runs the step alone and returns the report text, the builds made and the result.
func runScale(o Options) (string, int, error) {
	builds := 0
	if o.scaleBuild == nil {
		o.scaleBuild = func(context.Context, Options, string) (map[string]string, error) {
			builds++
			return scaleSums, nil
		}
	}
	var out bytes.Buffer
	r := &report{out: &out}
	scaleStep(context.Background(), o, scaleX, r)
	return out.String(), builds, r.result("x")
}

// scaleProblems are the problem lines of a result.
func scaleProblems(err error) []string {
	if err == nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(err.Error(), "\n")[1:] {
		out = append(out, strings.TrimSpace(l))
	}
	return out
}

func TestScaleGate_aGoodRecordPasses(t *testing.T) {
	for _, v := range []string{"0.5.0", "0.7.0", "0.7.1", "1.0.0"} {
		out, builds, err := runScale(Options{Version: v, Scale: writeScale(t, goodScale(scaleX, scaleSums))})
		if err != nil || builds != 1 || out != "ok    "+scaleStepName+"\n" {
			t.Errorf("%s: err %v, %d builds, output %q", v, err, builds, out)
		}
	}
}

func TestScaleGate_withoutARecord(t *testing.T) {
	for _, v := range []string{"0.6.8", "0.7.0"} {
		if out, builds, err := runScale(Options{Version: v}); err != nil || builds != 0 || out != "" {
			t.Errorf("%s: err %v, %d builds, output %q; want silence", v, err, builds, out)
		}
	}
	const want = "scale test: no record given: a passing record is required from 0.7.1"
	for _, v := range []string{"0.7.1", "0.8.0", "0.10.0", "1.0.0"} {
		out, builds, err := runScale(Options{Version: v})
		ps := scaleProblems(err)
		if exitCode(err) != 3 || builds != 0 || len(ps) != 1 || ps[0] != want || out != "FAIL  "+scaleStepName+"\n" {
			t.Errorf("%s: exit %d, %d builds, problems %q, output %q", v, exitCode(err), builds, ps, out)
		}
	}
}

// Each thing that is wrong, on its own, gives its one problem.
func TestScaleGate_refusals(t *testing.T) {
	for _, c := range []struct {
		name   string
		edit   func(r *record.Record)
		builds int
		want   []string // parts of the one problem
	}{
		{"FAIL", func(r *record.Record) { r.Result, r.Checks[2].Status = record.Failed, record.Fail }, 0,
			[]string{"the result is FAIL, not PASS", "E2E-003 FAIL"}},
		{"COULD NOT DECIDE", func(r *record.Record) { r.Result, r.Checks[4].Status = record.CouldNotDecide, record.NotRun }, 0,
			[]string{"the result is COULD NOT DECIDE", "E2E-005 NOT RUN"}},
		{"COULD NOT DECIDE with six passes", func(r *record.Record) { r.Result = record.CouldNotDecide }, 0,
			[]string{"the result is COULD NOT DECIDE", "every check passed"}},
		{"other commit", func(r *record.Record) { r.Commit = strings.Repeat("b", 40) }, 0,
			[]string{"is of commit " + strings.Repeat("b", 40), "not the candidate " + scaleX}},
		{"other mash", func(r *record.Record) { r.Binaries["mash"] = rsha("x") }, 1,
			[]string{"the mash that ran is not", "linux/amd64"}},
		{"other mashctl", func(r *record.Record) { r.Binaries["mashctl"] = rsha("x") }, 1,
			[]string{"the mashctl that ran is not", "linux/amd64"}},
		{"missing mash", func(r *record.Record) { delete(r.Binaries, "mash") }, 1,
			[]string{"names no mash:", "linux/amd64"}},
		{"missing mashctl", func(r *record.Record) { delete(r.Binaries, "mashctl") }, 1,
			[]string{"names no mashctl:", "linux/amd64"}},
		{"one binary too many", func(r *record.Record) { r.Binaries["mash-mail"] = rsha("x") }, 1,
			[]string{`names "mash-mail"`, "only the linux/amd64 builds"}},
		{"500 endpoints", func(r *record.Record) { r.Profile.Endpoints = 500 }, 1,
			[]string{"not the release profile", "Endpoints:500"}},
		{"another count", func(r *record.Record) { r.Profile.FlowMails-- }, 1,
			[]string{"not the release profile", "FlowMails:1999"}},
		{"a phase of no mail", func(r *record.Record) { r.Profile.CutMails = 0 }, 1,
			[]string{"not the release profile", "CutMails:0"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := goodScale(scaleX, scaleSums)
			c.edit(&rec)
			out, builds, err := runScale(Options{Version: "0.7.1", Scale: writeScale(t, rec)})
			ps := scaleProblems(err)
			if exitCode(err) != 3 || len(ps) != 1 || out != "FAIL  "+scaleStepName+"\n" {
				t.Fatalf("exit %d, problems %q, output %q", exitCode(err), ps, out)
			}
			for _, w := range c.want {
				if !strings.Contains(ps[0], w) {
					t.Errorf("%q does not say %q", ps[0], w)
				}
			}
			if builds != c.builds {
				t.Errorf("%d builds, want %d", builds, c.builds)
			}
		})
	}
}

func TestScaleGate_aFileThatDoesNotReadOrValidate(t *testing.T) {
	good, err := os.ReadFile(writeScale(t, goodScale(scaleX, scaleSums)))
	if err != nil {
		t.Fatal(err)
	}
	short := goodScale(scaleX, scaleSums) // a check left out, written as the writer would write it
	short.Checks = short.Checks[:5]
	leftOut, err := json.MarshalIndent(short, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, data := range map[string][]byte{"torn": good[:len(good)/2], "a phase left out": append(leftOut, '\n'), "missing": nil} {
		p := filepath.Join(dir, name)
		if data != nil {
			if err := os.WriteFile(p, data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for _, v := range []string{"0.7.0", "0.7.1"} {
			_, builds, err := runScale(Options{Version: v, Scale: p})
			ps := scaleProblems(err)
			if exitCode(err) != 3 || builds != 0 || len(ps) != 1 || !strings.HasPrefix(ps[0], "scale test: the record cannot be read: ") {
				t.Errorf("%s %s: exit %d, %d builds, problems %q", name, v, exitCode(err), builds, ps)
			}
		}
	}
}

func TestScaleGate_everyProblemIsReported(t *testing.T) {
	rec := goodScale(scaleX, scaleSums)
	rec.Binaries["mash"], rec.Binaries["other"] = rsha("x"), rsha("y")
	delete(rec.Binaries, "mashctl")
	rec.Profile.Endpoints = 500
	_, _, err := runScale(Options{Version: "0.7.1", Scale: writeScale(t, rec)})
	if ps := scaleProblems(err); exitCode(err) != 3 || len(ps) != 4 {
		t.Fatalf("exit %d, problems %q; want four", exitCode(err), ps)
	}

	rec.Result, rec.Checks[0].Status, rec.Commit = record.Failed, record.Fail, strings.Repeat("b", 40)
	_, builds, err := runScale(Options{Version: "0.7.1", Scale: writeScale(t, rec)})
	if ps := scaleProblems(err); exitCode(err) != 3 || builds != 0 || len(ps) != 5 { // no hash is compared
		t.Fatalf("exit %d, %d builds, problems %q; want five", exitCode(err), builds, ps)
	}
}

func TestScaleGate_aFailedBuildIsFour(t *testing.T) {
	broke := func(context.Context, Options, string) (map[string]string, error) {
		return nil, errors.New("build broke")
	}
	out, _, err := runScale(Options{Version: "0.7.1", Scale: writeScale(t, goodScale(scaleX, scaleSums)), scaleBuild: broke})
	if exitCode(err) != 4 || !strings.Contains(err.Error(), "build broke") || out != "FAIL  "+scaleStepName+"\n" {
		t.Fatalf("exit %d, err %v, output %q", exitCode(err), err, out)
	}
	// With something already wrong the run is a refusal, and says both.
	rec := goodScale(scaleX, scaleSums)
	rec.Profile.Endpoints = 500
	_, _, err = runScale(Options{Version: "0.7.1", Scale: writeScale(t, rec), scaleBuild: broke})
	if ps := scaleProblems(err); exitCode(err) != 3 || len(ps) != 2 || !strings.Contains(ps[1], "build broke") {
		t.Fatalf("exit %d, problems %q", exitCode(err), ps)
	}
}

// The builds are the linux/amd64 ones of mash and mashctl, of X.
func TestScaleGate_realScaleBuild(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var built []string
	f.o.build = func(_ context.Context, _, out, goos, goarch, version, commit string) (string, error) {
		built = append(built, strings.Join([]string{filepath.Base(out), goos, goarch, version, commit}, " "))
		return rsha(filepath.Base(out)), nil
	}
	sums, err := realScaleBuild(context.Background(), f.o, f.x)
	if err != nil || len(sums) != 2 || sums["mash"] != rsha("mash") || sums["mashctl"] != rsha("mashctl") {
		t.Fatalf("%v %v", sums, err)
	}
	tail := " linux amd64 " + f.o.Version + " " + f.x
	if want := "mash" + tail + "\nmashctl" + tail; strings.Join(built, "\n") != want {
		t.Fatalf("built %q", built)
	}
}

// The step is part of check(), with the real build.
func TestScaleGate_checkRunsTheStep(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sums := map[string]string{}
	for b, s := range f.ourBuilds() {
		if b.GOOS == "linux" && b.GOARCH == "amd64" && b.Program != "mash-mail" {
			sums[b.Program] = s
		}
	}
	f.o.Scale = writeScale(t, goodScale(f.x, sums))
	if err := f.check(); err != nil {
		t.Fatal(err)
	}
	if out := f.o.Out.(*bytes.Buffer).String(); !strings.Contains(out, "ok    "+scaleStepName) {
		t.Fatalf("no scale step in the output:\n%s", out)
	}
}

func TestScaleGate_checkWithoutARecord(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if err := f.check(); err != nil {
		t.Fatal(err)
	}
	if out := f.o.Out.(*bytes.Buffer).String(); strings.Contains(out, "scale") {
		t.Fatalf("the output names the scale test:\n%s", out)
	}
	f.o.Version = scaleFrom
	if err := f.check(); exitCode(err) != 3 || !strings.Contains(err.Error(), "\n  "+scaleNoneGiven) {
		t.Fatalf("exit %d, err %v", exitCode(err), err)
	}
}

// publish's pre-tag gate is check with the options publish was given.
func TestScaleGate_publishPreTagGetsTheRecord(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.o.Version = scaleFrom
	err := realWorld{ctx: context.Background(), o: f.o}.PreTag()
	if err == nil || !strings.Contains(err.Error(), scaleNoneGiven) {
		t.Fatalf("without --scale: %v", err)
	}
	f.o.Scale = filepath.Join(t.TempDir(), "absent")
	err = realWorld{ctx: context.Background(), o: f.o}.PreTag()
	if err == nil || strings.Contains(err.Error(), scaleNoneGiven) || !strings.Contains(err.Error(), "scale test: the record cannot be read") {
		t.Fatalf("with --scale: %v", err)
	}
}

func TestScaleGate_flags(t *testing.T) {
	for _, c := range []struct {
		args     []string
		consumer string
		publish  bool
	}{
		{args: []string{"--scale", "/r", "abc", "0.7.1"}},
		{args: []string{"abc", "0.7.1", "--scale=/r"}},
		{args: []string{"--receipts", "/d", "--scale", "/r", "abc", "0.7.1"}},
		{args: []string{"--consumer", "/c", "--scale", "/r", "abc", "0.7.1"}, consumer: "/c"},
		{args: []string{"--consumer", "/c", "abc", "0.7.1", "--scale=/r"}, consumer: "/c"},
		{args: []string{"publish", "--scale", "/r", "0.7.1", "abc"}, publish: true},
		{args: []string{"publish", "0.7.1", "--scale=/r", "abc", "--not-latest"}, publish: true},
	} {
		o, assets, err := parseArgs(c.args)
		if err != nil || assets || o.Scale != "/r" || o.X != "abc" || o.Version != "0.7.1" || o.Consumer != c.consumer || o.Publish != c.publish {
			t.Errorf("%v: %+v %v %v", c.args, o, assets, err)
		}
	}
	for _, args := range [][]string{{"abc", "0.7.1"}, {"publish", "0.7.1", "abc"}} {
		if o, _, err := parseArgs(args); err != nil || o.Scale != "" {
			t.Errorf("%v: %+v %v", args, o, err)
		}
	}
	var out bytes.Buffer
	for _, args := range [][]string{
		{"abc", "0.7.1", "--scale"},
		{"--scale", "abc", "0.7.1"}, // takes abc as the file: one positional short
		{"--scale=", "abc", "0.7.1"},
		{"--scale", "", "abc", "0.7.1"},
		{"--scale", "--consumer", "abc", "0.7.1"},
		{"--assets", "0.7.1", "abc", "--scale", "/r"},
		{"--assets", "--scale=/r", "0.7.1", "abc"},
		{"publish", "0.7.1", "abc", "--scale"},
		{"publish", "--scale=", "0.7.1", "abc"},
		{"publish", "--scale", "", "0.7.1", "abc"},
		{"publish", "--scale", "--not-latest", "0.7.1", "abc"},
	} {
		if got := mainRun(args, &out); got != 2 {
			t.Errorf("%v: exit %d, want 2", args, got)
		}
	}
}
