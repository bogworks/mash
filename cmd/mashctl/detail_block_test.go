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
	tg := epTarget{addr: a, join: true, makeKey: true, outPath: "acme.demo.bob.join"}
	var w bytes.Buffer
	epPrint(&w, "reissue", tg, epResult{acked: 2, rotated: true}, true, false)
	if want := "Reissued credentials for acme.demo.bob\nThe old credentials no longer work. Run mash join acme.demo.bob.join --replace\n  on the machine that uses acme.demo.bob and restart its sessions.\nMail it sent that is not read yet will be refused: send that once more.\nJoin file:            acme.demo.bob.join\nservers acknowledged: 2\n"; w.String() != want {
		t.Errorf("detail %q", w.String())
	}
	w.Reset()
	epPrint(&w, "reissue", tg, epResult{acked: 2, rotated: true}, false, false)
	if want := "Reissued credentials for acme.demo.bob\nThe old credentials no longer work. Run mash join acme.demo.bob.join --replace\n  on the machine that uses acme.demo.bob and restart its sessions.\nMail it sent that is not read yet will be refused: send that once more.\nJoin file: acme.demo.bob.join\n"; w.String() != want {
		t.Errorf("plain %q", w.String())
	}
}

// reissueUnread is the line about mail the endpoint sent (#3223, ADR 0319).
const reissueUnread = "Mail it sent that is not read yet will be refused: send that once more.\n"

// reissueNext is the line that tells the person what to do after a reissue that installed the creds here. The wording
// is written out, not taken from the code; Fold is the folding of any other line.
func reissueNext(addr string) string {
	return cliframe.Fold("The old credentials no longer work. Restart any session using "+addr+" now.") + "\n" + reissueUnread
}

// A reissue says what to do next, as its own line right after the success line; a dry run changed nothing and
// does not say it, and neither does --json (UX area f).
func TestReissueSaysTheNextStep(t *testing.T) {
	a, _ := sap.ParseAddress("acme.demo.bob")
	tg := epTarget{addr: a, outPath: "acme.demo.bob.creds"}
	var w bytes.Buffer
	epPrint(&w, "reissue", tg, epResult{rotated: true}, false, false)
	want := "Reissued credentials for acme.demo.bob\n" +
		"The old credentials no longer work. Restart any session using acme.demo.bob now.\n" + reissueUnread
	if w.String() != want {
		t.Errorf("done %q", w.String())
	}
	w.Reset()
	epPrint(&w, "reissue", tg, epResult{planned: true}, false, false)
	if w.String() != "Would reissue credentials for acme.demo.bob\n" {
		t.Errorf("dry run %q", w.String())
	}
	w.Reset()
	epPrint(&w, "reissue", tg, epResult{rotated: true}, false, true)
	if strings.Contains(w.String(), "Restart") {
		t.Errorf("json %q", w.String())
	}
	w.Reset()
	epPrint(&w, "create", tg, epResult{rotated: true}, false, false)
	if strings.Contains(w.String(), "Restart") {
		t.Errorf("create %q", w.String())
	}
}

// reissueNextOut is the line after a reissue with --out: nothing is installed here, so the step is on the machine
// that uses the endpoint, and a plain mash join is refused there as already installed.
func reissueNextOut(addr, file string) string {
	// the quoted file is one word to the fold, also when the temporary folder has a space in its name
	word := strings.ReplaceAll(shellQuote(file), " ", "\ue000")
	line := cliframe.Fold("The old credentials no longer work. Run mash join " + word + " --replace on the machine that uses " + addr + " and restart its sessions.")
	return strings.ReplaceAll(line, "\ue000", " ") + "\n" + reissueUnread
}

// With --out the next step is mash join FILE --replace on the other machine, and a fold never leaves a full stop on
// a line with the address.
func TestReissueOutSaysJoinReplace(t *testing.T) {
	a, _ := sap.ParseAddress("acme.demo.bob")
	tg := epTarget{addr: a, join: true, makeKey: true, outPath: "acme.demo.bob.join"}
	var w bytes.Buffer
	epPrint(&w, "reissue", tg, epResult{rotated: true}, false, false)
	want := "Reissued credentials for acme.demo.bob\n" +
		"The old credentials no longer work. Run mash join acme.demo.bob.join --replace\n" +
		"  on the machine that uses acme.demo.bob and restart its sessions.\n" +
		reissueUnread +
		"Join file: acme.demo.bob.join\n"
	if w.String() != want {
		t.Errorf("out %q", w.String())
	}
	long := "/home/alice/handover/for-the-new-laptop/acme.demo.bob.join"
	tg.outPath = long
	w.Reset()
	epPrint(&w, "reissue", tg, epResult{rotated: true}, false, false)
	for _, l := range strings.Split(w.String(), "\n") {
		if len([]rune(l)) > 80 && !strings.Contains(l, long) {
			t.Errorf("line over 80 columns: %q", l)
		}
		if strings.HasSuffix(strings.TrimSpace(l), "acme.demo.bob.") {
			t.Errorf("a full stop after the address: %q", l)
		}
	}
}

// When the key is the one the endpoint already had (the restore case) nothing was cancelled, so no line says the old
// credentials stopped working.
func TestReissueUnchangedKeyClaimsNothing(t *testing.T) {
	a, _ := sap.ParseAddress("acme.demo.bob")
	for _, join := range []bool{false, true} {
		tg := epTarget{addr: a, join: join, makeKey: true, outPath: "acme.demo.bob.join"}
		var w bytes.Buffer
		epPrint(&w, "reissue", tg, epResult{}, false, false)
		if strings.Contains(w.String(), "no longer work") {
			t.Errorf("join=%v: %q", join, w.String())
		}
	}
}

// With --public-key the join file holds no seed, so the line carries --key with the seed file placeholder; a path with
// a space is quoted and kept whole through the fold.
func TestReissueOutPublicKeyLine(t *testing.T) {
	a, _ := sap.ParseAddress("acme.demo.bob")
	tg := epTarget{addr: a, join: true, outPath: "acme.demo.bob.join"}
	var w bytes.Buffer
	epPrint(&w, "reissue", tg, epResult{rotated: true}, false, false)
	want := "Reissued credentials for acme.demo.bob\n" +
		"The old credentials no longer work. Run mash join acme.demo.bob.join --key\n" +
		"  <your seed file> --replace on the machine that uses acme.demo.bob and restart\n" +
		"  its sessions.\n" +
		reissueUnread +
		"Join file: acme.demo.bob.join\n"
	if w.String() != want {
		t.Errorf("public key %q", w.String())
	}
	tg.outPath = "/home/alice/my files/acme.demo.bob.join"
	w.Reset()
	epPrint(&w, "reissue", tg, epResult{rotated: true}, false, false)
	if !strings.Contains(w.String(), "'/home/alice/my files/acme.demo.bob.join'") {
		t.Errorf("path not quoted whole: %q", w.String())
	}
	tg.makeKey = true
	w.Reset()
	epPrint(&w, "reissue", tg, epResult{rotated: true}, false, false)
	if !strings.Contains(w.String(), "'/home/alice/my files/acme.demo.bob.join'") || strings.Contains(w.String(), "--key") {
		t.Errorf("plain out, spaced path: %q", w.String())
	}
}

// The file is one word of a command to paste: the fold neither splits it, trims it nor changes its white space, and a
// name that starts with "-" is not read as a flag.
func TestReissueOutFileSurvivesFold(t *testing.T) {
	a, _ := sap.ParseAddress("acme.demo.bob")
	long := "/home/alice/" + strings.Repeat("d", 70)
	for file, want := range map[string]string{
		long + "/bob.join,":     long + "/bob.join,",
		long + "/bob.join:":     long + "/bob.join:",
		"/home/alice/a\tb":      "'/home/alice/a\tb'",
		"/home/alice/a\u00a0b":  "'/home/alice/a\u00a0b'",
		"/home/alice/a\ue000 b": "'/home/alice/a\ue000 b'",
		"-bob.join":             "./-bob.join",
	} {
		if got := reissueNextLine(a.String(), true, false, file); !strings.Contains(got, want) {
			t.Errorf("%q: %q", file, got)
		}
	}
}
