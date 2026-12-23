package main

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/bogworks/mash/internal/cliframe"
)

// Nothing a person reads passes 80 columns (standing order 18). A message that names a file or a folder keeps a
// short headline without the path; the path goes on a line of its own below it, indented two spaces, whole. The JSON
// message does not change: it is the one-line message, and the headline form is the text rendering only.

// wide reports whether the one-line text of an error passes 80 columns.
func wide(msg string) bool { return utf8.RuneCountInString("error: "+msg) > cliframe.FoldWidth }

// pathFail is the error msgFormat (with the path in it) for the file or folder at path. When its one line would pass
// 80 columns the text is headline, then the path on its own line.
func pathFail(msgFormat, headline, path string) *cliframe.Error {
	e := cliframe.Failf(msgFormat, path)
	if wide(e.Msg) {
		return e.WithText(headline + "\n  " + path)
	}
	return e
}

// setupFailf is an error about the setup file at shown: "<file>: <msg>" on one line, or, when that passes 80 columns,
// "setup file: <msg>" with the file on a line of its own below.
func setupFailf(shown, format string, a ...any) *cliframe.Error {
	msg := fmt.Sprintf(format, a...)
	e := cliframe.Failf("%s: %s", shown, msg)
	if wide(e.Msg) {
		return e.WithText("setup file: " + msg + "\n  " + shown)
	}
	return e
}

var (
	rePathExists   = regexp.MustCompile(`^(/\S+) already exists$`)
	rePathAppeared = regexp.MustCompile(`^(/\S+) appeared while the command ran; (endpoint \S+ (?:is recorded|was reissued)) but (/\S+) was not written$`)
	rePathNotKey   = regexp.MustCompile(`^(/\S+) does not hold (a NATS user public key) \((.*)\)$`)
)

// pathHeadline gives an error whose message starts with a path, and passes 80 columns, the headline form.
func pathHeadline(e *cliframe.Error) *cliframe.Error {
	if !wide(e.Msg) {
		return e
	}
	if g := rePathExists.FindStringSubmatch(e.Msg); g != nil {
		return e.WithText("the file already exists\n  " + g[1])
	}
	if g := rePathAppeared.FindStringSubmatch(e.Msg); g != nil && g[1] == g[3] {
		return e.WithText("a file appeared while the command ran\n  " + g[1] + "\n  " + g[2] + " but the file was not written")
	}
	if g := rePathNotKey.FindStringSubmatch(e.Msg); g != nil {
		return e.WithText("the public key file does not hold " + g[2] + "\n  " + g[1] + "\n  (a public key is " + g[3] + ")")
	}
	return e
}

// foldHead is "head: body" folded at 80 columns. A head that is itself long (a server address of 40 characters or
// more) stands alone on the first line, with the body folded below it, indented two spaces.
func foldHead(head, body string) string {
	if utf8.RuneCountInString(head) >= 40 {
		return head + ":\n" + cliframe.Fold("  "+body)
	}
	return cliframe.Fold(head + ": " + body)
}

// headName is "<head> <name>", or, when that passes 80 columns, the head and then the name on a line of its own,
// indented two spaces.
func headName(head, name string) string {
	if utf8.RuneCountInString(head+" "+name) > cliframe.FoldWidth {
		return head + "\n  " + name
	}
	return head + " " + name
}

// headNameBody is headName followed by body: on the same line when that fits 80 columns. Otherwise the body goes
// into the headline (after the head, in brackets unless it starts "and ", folded if it is long) and the name stands
// on a line of its own below it, indented two spaces, so that the body is never read as part of the name.
func headNameBody(head, name, body string) string {
	one := head + " " + name + sepFor(body) + body
	if utf8.RuneCountInString(one) <= cliframe.FoldWidth {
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
