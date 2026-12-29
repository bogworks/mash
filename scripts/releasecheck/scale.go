package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bogworks/mash/internal/release"
	"github.com/bogworks/mash/scripts/scale/record"
)

// The gate step of the scale test (ADR 0331). From scaleFrom the gate refuses a candidate without the record of a
// scale run that passed, of exactly that commit and those binaries. Below it the step runs only when --scale is given.
// A missed time limit is a FAIL in the record; nothing here lets one through.

// scaleFrom is the first version that needs the record.
const scaleFrom = "0.7.1"

// scaleStepName is the step the gate prints.
const scaleStepName = "a passing scale test is recorded for this commit and these binaries"

// scaleNoneGiven is the one problem of a gate run that needs a record and has no --scale.
const scaleNoneGiven = "scale test: no record given: a passing record is required from " + scaleFrom

// scalePrograms are the binaries a scale run runs: the linux/amd64 builds of these, and no others.
var scalePrograms = []string{"mash", "mashctl"}

// scaleStep checks the record and writes the outcome to r. Every mismatch, and a missing or unreadable record, is a
// refusal (exit 3) and every problem is reported. A build of x that fails is a gate error (exit 4). Nothing is built
// unless the record is a PASS of x.
func scaleStep(ctx context.Context, o Options, x string, r *report) {
	if o.Scale == "" {
		if !release.TagBelow("v"+o.Version, scaleFrom) {
			r.fail(scaleStepName, []string{scaleNoneGiven})
		}
		return
	}
	rec, err := record.ReadFile(o.Scale)
	if err != nil {
		r.fail(scaleStepName, []string{"scale test: the record cannot be read: " + err.Error()})
		return
	}
	ps := checkScale(rec, x)
	if rec.Result == record.Passed && rec.Commit == x {
		build := o.scaleBuild
		if build == nil {
			build = realScaleBuild
		}
		built, err := build(ctx, o, x)
		if err != nil {
			err = fmt.Errorf("scale test: the gate's own builds of the candidate: %w", err)
			if len(ps) == 0 {
				r.step(scaleStepName, op(err))
				return
			}
			ps = append(ps, err.Error())
		} else {
			for _, p := range scalePrograms {
				if sum, ok := rec.Binaries[p]; ok && sum != built[p] {
					ps = append(ps, fmt.Sprintf("scale test: the %s that ran is not the gate's linux/amd64 build of the candidate: sha256 %s, want %s", p, sum, built[p]))
				}
			}
		}
	}
	if len(ps) > 0 {
		r.fail(scaleStepName, ps)
		return
	}
	r.step(scaleStepName, nil)
}

// checkScale lists what is wrong with a record that reads, apart from the binaries' hashes, which need a build.
func checkScale(rec record.Record, x string) []string {
	var ps []string
	if rec.Result != record.Passed {
		var not []string
		for _, c := range rec.Checks {
			if c.Status != record.Pass {
				not = append(not, fmt.Sprintf("%s %s", c.ID, c.Status))
			}
		}
		which := "every check passed"
		if len(not) > 0 {
			which = "checks that did not pass: " + strings.Join(not, ", ")
		}
		ps = append(ps, fmt.Sprintf("scale test: the result is %s, not PASS (%s)", rec.Result, which))
	}
	if rec.Commit != x {
		ps = append(ps, fmt.Sprintf("scale test: the record is of commit %s, not the candidate %s", rec.Commit, x))
	}
	if want := record.Standard(); rec.Profile != want {
		ps = append(ps, fmt.Sprintf("scale test: the profile is not the release profile: %+v, want %+v", rec.Profile, want))
	}
	names := strings.Join(scalePrograms, " and ")
	for _, p := range scalePrograms {
		if _, ok := rec.Binaries[p]; !ok {
			ps = append(ps, fmt.Sprintf("scale test: the record names no %s: it must name the linux/amd64 builds of %s", p, names))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(rec.Binaries)) {
		if !slices.Contains(scalePrograms, name) {
			ps = append(ps, fmt.Sprintf("scale test: the record names %q: it must name only the linux/amd64 builds of %s", name, names))
		}
	}
	return ps
}

// realScaleBuild builds the binaries of a scale run from x, as the gate builds them, and returns their hashes by name.
func realScaleBuild(ctx context.Context, o Options, x string) (map[string]string, error) {
	sums := map[string]string{}
	for _, p := range scalePrograms {
		h, err := buildFresh(ctx, o, x, p, "linux", "amd64", "")
		if err != nil {
			return nil, fmt.Errorf("%s linux/amd64: %w", p, err)
		}
		sums[p] = h
	}
	return sums, nil
}
