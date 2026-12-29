package record

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func sample() Record {
	checks := NewChecks()
	for i := range checks {
		checks[i].Status = Pass
	}
	return Record{
		Schema: SchemaVersion, Commit: strings.Repeat("a", 40), Binaries: map[string]string{"mash": BodySHA256("mash")},
		RunID: "r1", Profile: Standard(), Machines: []Machine{{Number: 1, Host: "h"}, {Number: 2, Host: "h"}, {Number: 3, Host: "h"}},
		Start: t0, End: t0.Add(time.Minute), Checks: checks, Result: Passed,
		Measurements: []Measurement{{Name: "server memory", Value: "120", Unit: "MB"}},
	}
}

func TestRecordReadsBack(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "r.json")
	want := sample()
	for range 2 { // the second write replaces the first
		if err := WriteFile(path, want); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReadFile(path)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v, %v", got, err)
	}
	if es, err := os.ReadDir(dir); err != nil || len(es) != 1 {
		t.Errorf("left behind: %v %v", es, err)
	}
}

func TestReadFileRefuses(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "r.json")
	if err := WriteFile(path, sample()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	good := string(data)
	for name, bad := range map[string]string{
		"torn":           good[:len(good)/2],
		"no newline":     strings.TrimSuffix(good, "\n"),
		"trailing":       good + "{}\n",
		"unknown field":  strings.Replace(good, `"run_id"`, `"token": "x",`+"\n  "+`"run_id"`, 1),
		"repeated field": strings.Replace(good, `"result": "PASS"`, `"result": "FAIL",`+"\n  "+`"result": "PASS"`, 1),
		"schema":         strings.Replace(good, `"schema": 1`, `"schema": 2`, 1),
		"pass over fail": strings.Replace(good, `"status": "PASS"`, `"status": "FAIL"`, 1),
	} {
		if bad == good {
			t.Fatalf("%s: nothing changed", name)
		}
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadFile(path); err == nil {
			t.Errorf("%s: read", name)
		}
	}
}

func TestWriteFileRefuses(t *testing.T) {
	t.Parallel()
	for name, bad := range map[string]func(*Record){
		"short commit":  func(r *Record) { r.Commit = "3f2a91c" },
		"no run id":     func(r *Record) { r.RunID = "" },
		"bad sha":       func(r *Record) { r.Binaries["mash"] = "x" },
		"no binaries":   func(r *Record) { r.Binaries = nil },
		"no machines":   func(r *Record) { r.Machines = nil },
		"end first":     func(r *Record) { r.End = r.Start.Add(-time.Second) },
		"five checks":   func(r *Record) { r.Checks = r.Checks[:5] },
		"not run":       func(r *Record) { r.Checks[2].Status = NotRun },
		"odd status":    func(r *Record) { r.Checks[2].Status = "SKIP" },
		"odd result":    func(r *Record) { r.Result = "OK" },
		"failed hidden": func(r *Record) { r.Checks[2].Status, r.Result = Fail, CouldNotDecide },
		"one machine":   func(r *Record) { r.Machines = r.Machines[:1] },
		"machine twice": func(r *Record) { r.Machines[2].Number = 2 },
		"machine 0":     func(r *Record) { r.Result, r.Machines[0].Number = CouldNotDecide, 0 },
		"machine 4":     func(r *Record) { r.Result, r.Machines[2].Number = CouldNotDecide, 4 },
		"no host":       func(r *Record) { r.Result, r.Machines[0].Host = CouldNotDecide, "" },
	} {
		r := sample()
		bad(&r)
		path := filepath.Join(t.TempDir(), "r.json")
		if err := WriteFile(path, r); err == nil {
			t.Errorf("%s: written", name)
		}
	}
	// A run that could not be set up has no binaries, machines or checks to show.
	r := sample()
	r.Binaries, r.Machines, r.Checks, r.Result = nil, nil, NewChecks(), CouldNotDecide
	path := filepath.Join(t.TempDir(), "r.json")
	if err := WriteFile(path, r); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFile(path); err != nil {
		t.Fatal(err)
	}
}

func TestVerdictAndExitCodes(t *testing.T) {
	t.Parallel()
	c := sample().Checks
	if Verdict(c) != Passed || Verdict(c[:5]) != CouldNotDecide || Verdict(NewChecks()) != CouldNotDecide {
		t.Error("verdict")
	}
	c[0].Status, c[5].Status = NotRun, Fail
	if Verdict(c) != Failed {
		t.Error("a failed check does not fail the run")
	}
	for r, want := range map[Result]int{Passed: 0, Failed: 1, CouldNotDecide: 5, "": 5} {
		if r.ExitCode() != want {
			t.Errorf("%q: %d", r, r.ExitCode())
		}
	}
}
