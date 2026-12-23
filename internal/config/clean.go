package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bogworks/mash/internal/natsauth"

	"github.com/bogworks/mash/internal/echo"
)

// CleanMax is the longest string Clean returns, in runes before the trailing "...".
const CleanMax = 256

// Clean makes a string that came from a server or a KV record safe to print on a terminal. Ordinary printable text,
// non-ASCII letters included, is unchanged; every control character (C0, C1, DEL) and every invalid UTF-8 byte is
// replaced by a visible escape (\xNN or \uNNNN), never the raw byte; and the result is capped at CleanMax runes
// with a trailing "...".
func Clean(s string) string { return clean(s, CleanMax) }

// Escape is Clean without the length cap, for a finished message that may be long: control characters and invalid
// UTF-8 are escaped, nothing is cut.
func Escape(s string) string { return clean(s, 0) }

// EscapeText is Escape for text whose layout matters (a mail body, a live prompt): "\n" and "\t" pass through, every
// other control character (C0, DEL and C1), U+2028 and U+2029 (as \u2028, \u2029) and every invalid UTF-8 byte becomes a visible \xNN escape. It is the one
// rule the mail renderer and the live-prompt notice share.
func EscapeText(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size <= 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r != '\n' && r != '\t' && (r < 0x20 || (r >= 0x7f && r <= 0x9f)):
			fmt.Fprintf(&b, `\x%02x`, r)
		case r == '\u2028' || r == '\u2029': // line and paragraph separators: some terminals break a line at them
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

func clean(s string, max int) string {
	var b strings.Builder
	n := 0
	for i := 0; i < len(s); {
		if max > 0 && n >= max {
			b.WriteString("...")
			break
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size <= 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r < 0x80 && unicode.IsControl(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		case unicode.IsControl(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
		i += size
		n++
	}
	return b.String()
}

// RedactURL is natsauth.RedactURL: the userinfo of a server URL, hidden.
func RedactURL(s string) string { return natsauth.RedactURL(s) }

// RedactErr returns err with every occurrence of the server URL u (or, for a list, of any one of its entries that
// carries credentials) in its text replaced by the redacted form. An error whose text does not carry the URL, or a
// URL without credentials, comes back as it was. When natsauth.MalformedUserinfo(u) (a malformed URL, or a list with
// users), or url.Parse rejected it, the whole text is replaced by natsauth.HiddenReason: it may quote a part of the
// password that is not the URL itself. That error still answers errors.Is, and errors.As for net.Error, as err does.
func RedactErr(err error, u string) error {
	if err == nil || RedactURL(u) == u {
		return err
	}
	// url.Parse quotes pieces of what it rejected (`invalid port ":pa" after host`), and a dial of a misread URL names
	// them ("lookup pa: no such host").
	var pe *url.Error
	if natsauth.MalformedUserinfo(u) || errors.As(err, &pe) && pe.Op == "parse" {
		return &hiddenError{func() error { return err }}
	}
	msg := err.Error()
	out := strings.ReplaceAll(msg, u, RedactURL(u))
	for _, p := range strings.Split(u, ",") {
		if r := RedactURL(p); r != p && strings.TrimSpace(p) != "" {
			out = strings.ReplaceAll(out, strings.TrimSpace(p), strings.TrimSpace(r))
		}
	}
	if out == msg {
		return err
	}
	return errors.New(out)
}

// hiddenError is natsauth.HiddenReason in place of an error's text, keeping what callers classify it by. It has no
// Unwrap, and holds the error in a func so that no format verb prints it.
type hiddenError struct{ cause func() error }

func (e *hiddenError) Error() string { return natsauth.HiddenReason }

func (e *hiddenError) Is(target error) bool { return errors.Is(e.cause(), target) }

// As answers for net.Error only, with a stand-in that says whether it timed out: the original quotes the address.
func (e *hiddenError) As(target any) bool {
	t, ok := target.(*net.Error)
	var ne net.Error
	if !ok || !errors.As(e.cause(), &ne) {
		return false
	}
	*t = &net.DNSError{Err: natsauth.HiddenReason, IsTimeout: ne.Timeout()}
	return true
}

// ShownURL is a server URL as a message names it: RedactURL, and not at all when it is shaped like a key (echo.Path).
func ShownURL(s string) string {
	r := RedactURL(s)
	if echo.Path(strings.ReplaceAll(r, "***@", "")) == echo.Hidden {
		return echo.Hidden
	}
	return r
}

// HasUserinfo reports whether a server URL carries credentials ("user@" or "user:pass@" before the host).
func HasUserinfo(s string) bool {
	return RedactURL(s) != s
}
