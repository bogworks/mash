package cliframe

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bogworks/mash/internal/cellwidth"
)

func TestFold(t *testing.T) {
	long := "/home/alice/" + strings.Repeat("a-long-folder-name/", 5) + "setup.json"
	for _, c := range []struct{ name, in, want string }{
		{"short line is left alone", "error: no endpoint acme.demo.bob", "error: no endpoint acme.demo.bob"},
		{"a path that fits stays in the line", "error: cannot read /etc/mash/setup.json: no such file", "error: cannot read /etc/mash/setup.json: no such file"},
		{"a long path goes on its own line, whole",
			"error: cannot read the setup file " + long + ": no such file or directory",
			"error: cannot read the setup file\n  " + long + "\n  no such file or directory"},
		{"breaks at spaces, indented",
			"error: " + strings.Repeat("word ", 20) + "end",
			"error: word word word word word word word word word word word word word word\n  word word word word word word end"},
		{"after a semicolon once the line is filled",
			"error: the first part of the message is here and long enough; the second part follows it on a line",
			"error: the first part of the message is here and long enough;\n  the second part follows it on a line"},
		{"each line of a message folds alone", "error: short\n  " + strings.Repeat("x ", 45), "error: short\n  " + strings.TrimSpace(strings.Repeat("x ", 39)) + "\n  " + strings.TrimSpace(strings.Repeat("x ", 6))},
	} {
		if got := Fold(c.in); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

func TestFoldKeepsACommandInBackticksWhole(t *testing.T) {
	in := "error: directory bucket is missing, and a long sentence goes on before it (run `mashctl init --config setup.yaml`)"
	for _, l := range strings.Split(Fold(in), "\n") {
		if strings.Count(l, "`")%2 == 1 {
			t.Errorf("a command is split over lines: %q", l)
		}
	}
}

func TestFoldAtKeepsEveryWord(t *testing.T) {
	in := "error: a b c " + strings.Repeat("longword ", 40)
	got := Fold(in)
	if strings.Join(strings.Fields(got), " ") != strings.Join(strings.Fields(in), " ") {
		t.Errorf("words changed: %q", got)
	}
	for _, l := range strings.Split(got, "\n") {
		if utf8.RuneCountInString(l) > 80 {
			t.Errorf("line over 80: %q", l)
		}
	}
}

func TestReportFoldsTextNotJSON(t *testing.T) {
	msg := "cannot read the setup file /very/" + strings.Repeat("long/", 20) + "setup.json: no such file"
	var out, errb bytes.Buffer
	ReportFold(&out, &errb, Failf("%s", msg), false)
	for _, l := range strings.Split(strings.TrimRight(errb.String(), "\n"), "\n") {
		if utf8.RuneCountInString(l) > 80 && strings.Fields(l)[0] != "/very/long/long/long/long/long/long/long/long/long/long/long/long/long/long/long/long/long/long/long/long/setup.json" {
			t.Errorf("line over 80: %q", l)
		}
	}
	out.Reset()
	errb.Reset()
	ReportFold(&out, &errb, Failf("%s", msg), true)
	if !strings.Contains(out.String(), msg) || errb.Len() != 0 {
		t.Errorf("JSON must keep the one-line message: %q %q", out.String(), errb.String())
	}
}

func TestReportText(t *testing.T) {
	var out, errb bytes.Buffer
	e := Failf("%s: missing key owner", "/x/setup.json").WithText("setup file: missing key owner\n  /x/setup.json")
	ReportFold(&out, &errb, e, false)
	if want := "error: setup file: missing key owner\n  /x/setup.json\n"; errb.String() != want {
		t.Errorf("got %q want %q", errb.String(), want)
	}
	out.Reset()
	Report(&out, &errb, e, true)
	if !strings.Contains(out.String(), `"/x/setup.json: missing key owner"`) {
		t.Errorf("JSON keeps Msg: %q", out.String())
	}
}

func TestBlockMovesAWideValueBelowItsLabel(t *testing.T) {
	p := "/home/alice/" + strings.Repeat("a-long-folder-name/", 5) + "alice.demo.bob.creds"
	got := Block(Row{Label: "Credentials", Value: p}, Row{Label: "state", Value: "online"})
	want := "Credentials:\n  " + p + "\nstate:       online"
	if got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestFoldLoneBacktickJoinsNothing(t *testing.T) {
	in := "error: unknown command `x and then a long tail of words that goes on and on and on past the end of the line"
	for _, l := range strings.Split(Fold(in), "\n") {
		if n := len([]rune(l)); n > FoldWidth {
			t.Errorf("line of %d columns: %q", n, l)
		}
	}
}

func TestFoldIndentedPathWithSpacesStaysWhole(t *testing.T) {
	p := "  /home/alice/My Documents/" + strings.Repeat("a-long-folder/", 6) + "setup file.json"
	if got := Fold(p); got != p {
		t.Errorf("Fold = %q, want the path whole", got)
	}
}

func TestFoldCountsCellsNotRunes(t *testing.T) {
	for _, c := range []struct{ name, word string }{
		{"CJK", "日本語日本"},   // 5 runes, 10 cells
		{"emoji", "🙂🙂🙂🙂🙂"}, // 5 runes, 10 cells
	} {
		in := "error: alice and bob " + strings.Repeat(c.word+" ", 7) + "end"
		if utf8.RuneCountInString(in) > FoldWidth || cellwidth.String(in) <= FoldWidth {
			t.Fatalf("%s: setup: runes %d cells %d", c.name, utf8.RuneCountInString(in), cellwidth.String(in))
		}
		got := Fold(in)
		lines := strings.Split(got, "\n")
		if len(lines) < 2 {
			t.Errorf("%s: not folded: %q", c.name, got)
		}
		for _, l := range lines {
			if cellwidth.String(l) > FoldWidth {
				t.Errorf("%s: line of %d cells: %q", c.name, cellwidth.String(l), l)
			}
		}
		if strings.Join(strings.Fields(got), " ") != in {
			t.Errorf("%s: words lost or split: %q", c.name, got)
		}
	}
}

func TestFoldKeepsAWideWordWhole(t *testing.T) {
	word := strings.Repeat("日", 45) // 90 cells, 45 runes
	got := Fold("error: " + word + " end")
	if want := "error:\n  " + word + "\n  end"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestFoldAsciiUnchangedByCells(t *testing.T) {
	in := "error: " + strings.Repeat("word ", 20) + "end"
	want := "error: word word word word word word word word word word word word word word\n  word word word word word word end"
	if got := Fold(in); got != want {
		t.Errorf("got %q", got)
	}
}
