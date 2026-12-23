package main

import (
	"errors"
	"strings"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/natsauth"
)

// serverAddrErr is the failure for a server address that mashctl will not use, the same for every verb: `error:
// <address> is not a server address` with `hint: use tls://host:4222`, or `error: <address> is not encrypted` with
// `hint: use tls://<host:port of the address>` (wss:// for a ws:// address). It returns nil for any other error. With a list of servers, the
// address named is the bad one, with the password masked. The words of the override are not in either message: mash
// keeps its own sentence (natsauth's Error()). A plain entry of a list that holds a user or password is refused
// without naming it (natsauth.PlainRefusalError).
func serverAddrErr(err error) *cliframe.Error { return serverAddrNote(err, "") }

// serverAddrNote is serverAddrErr with note added to the message ("; nothing was changed"); the frame folds the line
// at a space when it would pass 80 columns.
func serverAddrNote(err error, note string) *cliframe.Error {
	var bad *natsauth.BadServerError
	var plain *natsauth.NotEncryptedError
	var unnamed *natsauth.PlainRefusalError
	switch {
	case errors.As(err, &unnamed):
		return cliframe.Failf("refusing a plain connection to an address in the server list%s", note).WithHint("use tls:// (wss:// for WebSocket) for all; percent-encode a password").WithWrap()
	case errors.As(err, &bad) && bad.Address == "": // one of a list that holds a password: none is named
		return cliframe.Failf("an address in the server list is not a server address%s", note).WithHint("take the user and password out, or percent-encode the password; each address is tls://host:4222").WithWrap()
	case errors.As(err, &bad):
		return cliframe.Failf("%s is not a server address%s", config.Clean(bad.Address), note).WithHint("use tls://host:4222").WithWrap()
	case errors.As(err, &plain):
		use := "tls://"
		if plain.Scheme == "ws" {
			use = "wss://"
		}
		return cliframe.Failf("%s is not encrypted%s", config.Clean(plain.Address), note).WithHint("use " + use + config.Clean(natsauth.HostPort(plain.Address))).WithWrap()
	}
	return nil
}

// unchangedNote is the note of a verb that changes something: none with --dry-run, which changes nothing in any case.
func unchangedNote(dry bool) string {
	if dry {
		return ""
	}
	return "; nothing was changed"
}

// serverAddrWords is the sentence and the hint of serverAddrErr as plain strings (a row of doctor), or "" for another
// error.
func serverAddrWords(err error) (why, hint string) {
	e := serverAddrErr(err)
	if e == nil {
		return "", ""
	}
	return strings.TrimPrefix(e.Msg, "error: "), e.Hint
}
