package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/bogworks/mash/internal/cellwidth"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/echo"
)

// Nothing a person reads passes 80 columns (standing order 18). A message that names a file or a folder keeps a
// short headline without the path; the path goes on a line of its own below it, indented two spaces, whole. The JSON
// message does not change: it is the one-line message, and the headline form is the text rendering only.

// wide reports whether the one-line text of an error passes 80 columns.
func wide(msg string) bool { return cellwidth.String("error: "+msg) > cliframe.FoldWidth }

// pathFail is the error msgFormat (with the path in it) for the file or folder at path. When its one line would pass
// 80 columns the text is headline, then the path on its own line.
func pathFail(msgFormat, headline, path string) *cliframe.Error {
	e := cliframe.Failf(msgFormat, path)
	if wide(e.Msg) {
		return e.WithPathText(headline+"\n  "+path, path)
	}
	return e
}

// epNoteKept adds to a refusal or failure that the file at pending is still there, when it is and the message does not
// name it already. The note gives no remedy of its own: the file may be the only copy of a seed, and the hint that
// finishes or clears it is the refusal's (epKeptHint).
func epNoteKept(err error, pending string) error {
	if _, lerr := os.Lstat(pending); lerr != nil {
		return err
	}
	var b *epBare
	if errors.As(err, &b) {
		if strings.Contains(strings.Join(b.lines, "\n"), pending) {
			return err
		}
		c := *b
		c.lines = append(slices.Clone(b.lines), "  the .pending file was kept:", "  "+pending)
		c.whole = pending
		return &c
	}
	var e *cliframe.Error
	if !errors.As(err, &e) || strings.Contains(e.Msg, pending) || strings.HasPrefix(e.Msg, "another run is writing") {
		return err
	}
	c := *e
	c.Msg = e.Msg + "; the .pending file " + pending + " was kept"
	if wide(c.Msg) {
		head := e.Text
		if head == "" || e.Wrap {
			head = e.Msg
		}
		c.Wrap = false // wrapping would break a path with spaces; the text is folded around the whole path instead
		return c.WithPathText(head+"\n  the .pending file was kept:\n  "+pending, pending)
	}
	return &c
}

// setupFailf is an error about the setup file at shown: "<file>: <msg>" on one line, or, when that passes 80 columns,
// "setup file: <msg>" with the file on a line of its own below.
func setupFailf(shown, format string, a ...any) *cliframe.Error {
	msg := fmt.Sprintf(format, a...)
	e := cliframe.Failf("%s: %s", shown, msg)
	if wide(e.Msg) {
		return e.WithPathText("setup file: "+msg+"\n  "+shown, shown)
	}
	return e
}

// pathHeadline gives an error whose message starts with one of paths, and passes 80 columns, the headline form. The
// paths are the ones the command was given, so one with spaces, relative or not, is taken whole. An error that already
// has a text of its own keeps it.
func pathHeadline(e *cliframe.Error, paths ...string) *cliframe.Error {
	if e.Text != "" || !wide(e.Msg) {
		return e
	}
	for _, path := range paths {
		rest, ok := strings.CutPrefix(e.Msg, path+" ")
		if path == "" || !ok {
			continue
		}
		if rest == "already exists" {
			return e.WithPathText("the file already exists\n  "+path, path)
		}
		if done, ok := strings.CutPrefix(rest, "appeared while the command ran; "); ok {
			if done, ok = strings.CutSuffix(done, " but "+path+" was not written"); ok {
				return e.WithPathText("a file appeared while the command ran\n  "+path+"\n  "+done+" but the file was not written", path)
			}
		}
		const notKey = "a NATS user public key"
		if form, ok := strings.CutPrefix(rest, "does not hold "+notKey+" ("); ok && strings.HasSuffix(form, ")") {
			return e.WithPathText("the public key file does not hold "+notKey+"\n  "+path+"\n  (a public key is "+form, path)
		}
	}
	return e
}

// headlined is pathHeadline for the error a command is about to report.
func headlined(err error, paths ...string) error {
	if e, ok := err.(*cliframe.Error); ok {
		return pathHeadline(e, paths...)
	}
	return err
}

// noteBackup says on stderr that the file at path was saved as bak (decision 330): on one line, or, when that passes 80
// columns, with each path on a line of its own.
func noteBackup(w io.Writer, path, bak string) {
	path, bak = echo.Path(path), echo.Path(bak)
	line := "backed up " + path + " to " + bak
	if cellwidth.String(line) > cliframe.FoldWidth {
		line = "backed up\n  " + path + "\n  to\n  " + bak
	}
	fmt.Fprintln(w, line)
}

// foldHead is "head: body" folded at 80 columns. A head that is itself long (a server address of 40 terminal cells or
// more) stands alone on the first line, with the body folded below it, indented two spaces.
func foldHead(head, body string) string {
	if cellwidth.String(head) >= 40 {
		return head + ":\n" + cliframe.Fold("  "+body)
	}
	return cliframe.Fold(head + ": " + body)
}

// headName is "<head> <name>", or, when that passes 80 columns, the head and then the name on a line of its own,
// indented two spaces.
func headName(head, name string) string {
	if cellwidth.String(head+" "+name) > cliframe.FoldWidth {
		return head + "\n  " + name
	}
	return head + " " + name
}

// headNameBody is headName followed by body: on the same line when that fits 80 columns. Otherwise the body goes
// into the headline (after the head, in brackets unless it starts "and ", folded if it is long) and the name stands
// on a line of its own below it, indented two spaces, so that the body is never read as part of the name.
func headNameBody(head, name, body string) string {
	one := head + " " + name + sepFor(body) + body
	if cellwidth.String(one) <= cliframe.FoldWidth {
		return one
	}
	if len(body) >= 4 && body[:4] == "and " {
		return cliframe.Fold(head+" "+body) + "\n  " + name
	}
	if strings.HasPrefix(body, "(") {
		return cliframe.Fold(head+" "+body) + "\n  " + name
	}
	return cliframe.Fold(head+" ("+body+")") + "\n  " + name
}

// sepFor is the glue between a name and the text after it: a space, or ": " for a list of changes.
func sepFor(body string) string {
	if len(body) >= 4 && body[:4] == "and " || strings.HasPrefix(body, "(") {
		return " "
	}
	return ": "
}
