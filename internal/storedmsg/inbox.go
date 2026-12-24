package storedmsg

import (
	"crypto/rand"
	"encoding/hex"
	"io"

	"github.com/nats-io/nats.go"
)

// Under is prefix with one more token, 128 bits read from random. The client library takes a NUID there, whose next
// value anyone who saw one can work out, and every heartbeat carries one.
func Under(prefix string, random io.Reader) string {
	var b [16]byte
	if _, err := io.ReadFull(random, b[:]); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return prefix + "." + hex.EncodeToString(b[:])
}

// PrivateInboxes puts the reply subjects of a connection under a prefix that nobody else knows. An endpoint can have the
// server deliver a stored message to any subject, and the library hands what arrives under its prefix, whatever subject
// it shows, to the one request that waits. So a request that endpoints receive must take its reply subject elsewhere.
func PrivateInboxes(prefix string) nats.Option {
	return nats.CustomInboxPrefix(Under(prefix, rand.Reader))
}

// Inbox is a reply subject under the connection's prefix, for a request that only the server receives.
func Inbox(nc *nats.Conn, random io.Reader) string {
	prefix := nc.Opts.InboxPrefix
	if prefix == "" {
		prefix = "_INBOX"
	}
	return Under(prefix, random)
}
