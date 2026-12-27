package cmds_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/cmdcore/cmds"
)

// manyNotes is a report with every note at its longest: several refused classes with long names, large counts, long
// ages.
func manyNotes(lost uint64) *fakeHealth {
	f := report("acme.demo.bob", false, ok("config", ""), ok("sign-in", ""))
	age := int64(100000*86400 + 23*3600)
	classes := map[string]int{"control character in name": 4000000, "account or user not valid": 3000000,
		"broken character in name": 2000000, "header is not a JSON object": 1000000, "not verified": 999999}
	f.rep.Refused = cmds.RefusedCounts{Total: 10999999, ByClass: classes}
	f.rep.Notes = []cmds.Note{
		{Note: cmds.NoteRefused, Count: 10999999, NotVerified: 999999, Malformed: 10000000, NewestSeconds: &age, ByClass: classes},
		{Note: cmds.NoteWaiting, Count: 10999999, OldestSeconds: &age},
		{Note: cmds.NoteInboxFull, Percent: 100},
		{Note: cmds.NoteLost, AtLeast: lost, New: lost},
	}
	return f
}

// Every line status prints for the notes is under 80 columns, its continuations indented under the text.
func TestStatusNoteLinesStayUnder80Columns(t *testing.T) {
	for _, detail := range []bool{false, true} {
		code, out, _ := runStatus(manyNotes(18446744073709551615), cliframe.Global{Detail: detail})
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		label := ""
		for _, l := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
			if n := utf8.RuneCountInString(l); n >= 80 {
				t.Errorf("detail %v: %d columns: %q", detail, n, l)
			}
			if detail {
				continue
			}
			for _, p := range []string{"  refused: ", "  waiting: ", "  inbox: ", "  lost: "} {
				if strings.HasPrefix(l, p) {
					label = p
				}
			}
			if label != "" && !strings.HasPrefix(l, label) {
				if got := len(l) - len(strings.TrimLeft(l, " ")); got != len(label) {
					t.Errorf("continuation indented %d, want %d: %q", got, len(label), l)
				}
			}
		}
		if !detail && strings.Count(out, "(mash inbox)") != 2 {
			t.Errorf("the command is split:\n%s", out)
		}
	}
}

// The usual answer says what is not yet told of lost mail, --detail all of it since the inbox was made.
func TestStatusLostNoteWords(t *testing.T) {
	for _, c := range []struct {
		all, new      uint64
		usual, detail string
	}{
		{1, 1, "\n  lost: at least 1 message was removed unread: the inbox was full or it was too\n        old",
			"\nlost:           at least 1 message was removed unread since the inbox was made:\n                the inbox was full or it was too old"},
		{9, 4, "\n  lost: at least 4 messages were removed unread: the inbox was full or they\n        were too old",
			"\nlost:           at least 9 messages were removed unread since the inbox was\n                made: the inbox was full or they were too old"},
		{9, 0, "", "\nlost:           at least 9 messages were removed unread since the inbox was\n                made: the inbox was full or they were too old"},
	} {
		f := report("acme.demo.bob", false, ok("config", ""), ok("sign-in", ""))
		f.rep.Notes = []cmds.Note{{Note: cmds.NoteLost, AtLeast: c.all, New: c.new}}
		_, out, _ := runStatus(f, cliframe.Global{})
		if c.usual == "" && strings.Contains(out, "lost") || !strings.Contains(out, c.usual) {
			t.Errorf("%d of %d lost:\n%s\nwant %q", c.new, c.all, out, c.usual)
		}
		if _, out, _ := runStatus(f, cliframe.Global{Detail: true}); !strings.Contains(out, c.detail) {
			t.Errorf("--detail, %d lost:\n%s\nwant %q", c.all, out, c.detail)
		}
	}
}
