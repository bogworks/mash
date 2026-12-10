package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/sap"
)

// The label:value lines after the usual line of reissue --detail are one block: labels padded to the longest label
// ("servers acknowledged:") plus one space (#1050). Without --detail the block is the one Join file line.
func TestReissueDetailBlockOneWidth(t *testing.T) {
	a, _ := sap.ParseAddress("acme.demo.bob")
	tg := epTarget{addr: a, join: true, outPath: "acme.demo.bob.join"}
	var w bytes.Buffer
	epPrint(&w, "reissue", tg, epResult{acked: 2}, true, false)
	if want := "Reissued credentials for acme.demo.bob\nThe old credentials no longer work. Restart any session using acme.demo.bob.\nJoin file:            acme.demo.bob.join\nservers acknowledged: 2\n"; w.String() != want {
		t.Errorf("detail %q", w.String())
	}
	w.Reset()
	epPrint(&w, "reissue", tg, epResult{acked: 2}, false, false)
	if want := "Reissued credentials for acme.demo.bob\nThe old credentials no longer work. Restart any session using acme.demo.bob.\nJoin file: acme.demo.bob.join\n"; w.String() != want {
		t.Errorf("plain %q", w.String())
	}
}

// reissueNext is the line that tells the person what to do after a reissue, with the folding of any other line.
func reissueNext(addr string) string {
	return cliframe.Fold("The old credentials no longer work. Restart any session using "+addr+".") + "\n"
}

// A reissue says what to do next, as its own line right after the success line; a dry run changed nothing and
// does not say it, and neither does --json (UX area f).
func TestReissueSaysTheNextStep(t *testing.T) {
	a, _ := sap.ParseAddress("acme.demo.bob")
	tg := epTarget{addr: a, outPath: "acme.demo.bob.creds"}
	var w bytes.Buffer
	epPrint(&w, "reissue", tg, epResult{}, false, false)
	want := "Reissued credentials for acme.demo.bob\n" +
		"The old credentials no longer work. Restart any session using acme.demo.bob.\n"
	if w.String() != want {
		t.Errorf("done %q", w.String())
	}
	w.Reset()
	epPrint(&w, "reissue", tg, epResult{planned: true}, false, false)
	if w.String() != "Would reissue credentials for acme.demo.bob\n" {
		t.Errorf("dry run %q", w.String())
	}
	w.Reset()
	epPrint(&w, "reissue", tg, epResult{}, false, true)
	if strings.Contains(w.String(), "Restart") {
		t.Errorf("json %q", w.String())
	}
	w.Reset()
	epPrint(&w, "create", tg, epResult{}, false, false)
	if strings.Contains(w.String(), "Restart") {
		t.Errorf("create %q", w.String())
	}
}
