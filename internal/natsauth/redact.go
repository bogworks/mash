package natsauth

import (
	"strings"

	"github.com/bogworks/mash/internal/echo"
)

// HiddenReason is shown in place of a reason that may quote a part of a password. It is true of a malformed server
// URL and of a valid list whose entries carry users.
const HiddenReason = "cannot show the reason: the server address contains a user or password; take it out and try again"

// RedactURL hides the userinfo of a server URL: "nats://user:pass@host" becomes "nats://***@host". Everything from the
// scheme (or the start of a value without one) to the last "@" is replaced, across a comma-separated list, because an
// unescaped password may hold "/", "?", "#", "@", "," or "://". So a list loses the entries before the last one that
// has an "@", and an "@" in a path or query is masked too. A value with no "@" is returned unchanged. Redact a list
// before splitting it, never entry by entry.
func RedactURL(s string) string {
	at := strings.LastIndex(s, "@")
	if at < 0 {
		return s
	}
	return s[:userStart(s)] + "***@" + s[at+1:]
}

// ShownURL is a server URL as a message names it: RedactURL, and not at all when it is shaped like a key (echo.Path).
func ShownURL(s string) string {
	r := RedactURL(s)
	if echo.Path(strings.ReplaceAll(r, "***@", "")) == echo.Hidden {
		return echo.Hidden
	}
	return r
}

// userStart is where the userinfo of s would begin: after the leading blanks and a scheme mash knows. Anything else
// before "://" may be part of a password, so it is not kept.
func userStart(s string) int {
	rest := strings.TrimLeft(s, " \t")
	n := len(s) - len(rest)
	if scheme, _, ok := strings.Cut(rest, "://"); ok {
		switch strings.ToLower(scheme) {
		case "nats", "tls", "ws", "wss":
			n += len(scheme) + 3
		}
	}
	return n
}

// MalformedUserinfo reports a server URL whose text before the last "@" holds "/", "?", "#" or ",", or whose text
// before "://" holds "@" (no scheme, and "://" later on): the client then reads part of a password as a scheme, host,
// port or further server, so nothing it says about the URL is safe to print.
func MalformedUserinfo(s string) bool {
	at := strings.LastIndex(s, "@")
	scheme, _, ok := strings.Cut(s, "://")
	return at >= 0 && (strings.ContainsAny(s[min(userStart(s), at):at], "/?#,") || ok && strings.Contains(scheme, "@"))
}
