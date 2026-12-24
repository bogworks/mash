package storedmsg

import (
	"encoding/hex"
	"io"
	"strings"

	"github.com/nats-io/nats.go"
)

// Inbox is a reply subject under the connection's inbox prefix with 128 bits read from random. nc.NewInbox ends in a
// NUID, whose next value a peer that saw one (every endpoint reads the $SRV discovery requests and may publish to the
// inboxes of its own owner, _INBOX.<owner>.>) can predict, and so answer in the place of whoever was asked.
func Inbox(nc *nats.Conn, random io.Reader) string {
	in := nc.NewInbox()
	var b [16]byte
	if _, err := io.ReadFull(random, b[:]); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return in[:strings.LastIndex(in, ".")+1] + hex.EncodeToString(b[:])
}
