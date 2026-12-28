package mash

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/natsauth"
)

var sentinels = []error{ErrNoEndpoint, ErrNotAllowed, ErrUnreachable, ErrNotOnline, ErrTooLarge, ErrNameHeld,
	ErrNotHeld, ErrCredentials}

// wantKind fails unless err answers to want and to no other sentinel (nil: to none) and has the prefix exactly once.
func wantKind(t *testing.T, err, want error) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	for _, s := range sentinels {
		if got := errors.Is(err, s); got != (s == want) {
			t.Errorf("errors.Is(%q, %q) = %v", err, s, got)
		}
	}
	if s := err.Error(); !strings.HasPrefix(s, "mash: ") || strings.Count(s, "mash: ") != 1 {
		t.Errorf("the prefix is not there once: %q", s)
	}
}

func TestErrorMapping(t *testing.T) {
	t.Parallel()
	connect := func(err error) error { return fmt.Errorf("mash: connect tls://h:4222: %w", err) }
	unread := func(err error) error {
		return fmt.Errorf("mash: endpoint alice.dev.design is not provisioned: %w",
			errors.Join(endpoint.ErrNotProvisioned, err))
	}
	for _, tc := range []struct {
		name string
		err  error
		want error // the sentinel; nil: none
		also error // a cause that errors.Is still finds
	}{
		{"cancelled", connect(context.Canceled), nil, context.Canceled},
		{"unknown authority", connect(x509.UnknownAuthorityError{}), nil, nil},
		// A TLS alert is a net.Error too.
		{"client certificate refused", connect(&net.OpError{Op: "remote error",
			Err: errors.New("remote error: tls: bad certificate")}), nil, nil},
		{"plain server", connect(nats.ErrSecureConnWanted), nil, nats.ErrSecureConnWanted},
		{"authorization", connect(nats.ErrAuthorization), ErrCredentials, nats.ErrAuthorization},
		{"revoked", connect(nats.ErrAuthRevoked), ErrCredentials, nats.ErrAuthRevoked},
		{"expired", connect(nats.ErrAuthExpired), ErrCredentials, nats.ErrAuthExpired},
		{"another endpoint's creds", connect(endpoint.ErrCredsMismatch), ErrCredentials, endpoint.ErrCredsMismatch},
		{"creds missing", &endpoint.CredsMissingError{Path: "/x", Err: fs.ErrNotExist}, ErrCredentials, fs.ErrNotExist},
		{"creds unreadable", &credsFileError{&fs.PathError{Op: "open", Path: "/x", Err: syscall.EACCES}},
			ErrCredentials, fs.ErrPermission},
		{"not a creds file", natsauth.CredsError("/x", io.EOF), ErrCredentials, natsauth.ErrNotJWTCreds},
		{"record absent", unread(jetstream.ErrKeyNotFound), ErrCredentials, jetstream.ErrKeyNotFound},
		{"record deleted", unread(jetstream.ErrKeyDeleted), ErrCredentials, jetstream.ErrKeyDeleted},
		{"record read timed out", unread(context.DeadlineExceeded), ErrUnreachable, context.DeadlineExceeded},
		{"record read refused by JetStream", unread(errors.New("status 503")), ErrUnreachable, nil},
		{"record damaged", fmt.Errorf("mash: x: %w", endpoint.ErrRecordDamaged), nil, endpoint.ErrRecordDamaged},
		{"directory unusable", fmt.Errorf("mash: x: %w", endpoint.ErrDirectoryUnusable), nil,
			endpoint.ErrDirectoryUnusable},
		{"permission", fmt.Errorf("mash: send: %w", nats.ErrPermissionViolation), ErrNotAllowed, nats.ErrPermissionViolation},
		{"refused", connect(&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}),
			ErrUnreachable, syscall.ECONNREFUSED},
		{"reset", connect(syscall.ECONNRESET), ErrUnreachable, syscall.ECONNRESET},
		{"EOF", connect(io.EOF), ErrUnreachable, io.EOF},
		{"no servers", connect(nats.ErrNoServers), ErrUnreachable, nats.ErrNoServers},
		{"timeout", connect(nats.ErrTimeout), ErrUnreachable, nats.ErrTimeout},
		{"deadline", connect(context.DeadlineExceeded), ErrUnreachable, context.DeadlineExceeded},
		// The errno of a file error passes for a net.Error.
		{"CA file missing", connect(&fs.PathError{Op: "open", Path: "/ca.pem", Err: syscall.ENOENT}), nil, fs.ErrNotExist},
		{"other", errors.New("mash: something else"), nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := apiErr(tc.err)
			wantKind(t, got, tc.want)
			if !errors.Is(got, tc.err) {
				t.Errorf("the cause is lost: %q", got)
			}
			if tc.also != nil && !errors.Is(got, tc.also) {
				t.Errorf("errors.Is(%q, %q) is false", got, tc.also)
			}
			if again := apiErr(got); again != got {
				t.Errorf("mapped twice: %q", again)
			}
		})
	}
	if apiErr(nil) != nil {
		t.Error("nil is no error")
	}
}

func TestUncertainError(t *testing.T) {
	t.Parallel()
	e := &UncertainError{Key: "k1", Err: fmt.Errorf("mash: send: %w", nats.ErrTimeout)}
	for _, want := range []string{"may or may not be stored", "Key", "2 minutes", "send: nats: timeout"} {
		if !strings.Contains(e.Error(), want) {
			t.Errorf("%q does not say %q", e, want)
		}
	}
	wantKind(t, e, nil)
	if !errors.Is(e, nats.ErrTimeout) || apiErr(e) != error(e) {
		t.Errorf("the cause or the type is lost: %v", apiErr(e))
	}

	const clause = "a refusal by the server was seen while several sends to this address were on their way"
	for _, ambiguous := range []bool{false, true} {
		got := apiErr(&endpoint.SendTimeoutError{To: peer, Key: "k2", Err: nats.ErrTimeout, Ambiguous: ambiguous})
		if key := uncertain(t, got, nats.ErrTimeout); key != "k2" {
			t.Errorf("Key %q", key)
		}
		wantKind(t, got, nil)
		if strings.Contains(got.Error(), clause) != ambiguous {
			t.Errorf("Ambiguous %v: %q", ambiguous, got)
		}
		if s := got.Error(); strings.Contains(s, "mashctl") || strings.Contains(s, "--") {
			t.Errorf("%q names a part of the mash command", s)
		}
	}
}

// movedTexts are the texts of the core's errors for a read of the directory that lost a race. They have no error value of
// their own, so they are taken from the core's source.
func movedTexts(t *testing.T) (texts []string) {
	t.Helper()
	files, err := filepath.Glob("internal/endpoint/*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && strings.Contains(lit.Value, "changed while it") {
				text, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				texts = append(texts, text)
			}
			return true
		})
	}
	if len(texts) != 3 {
		t.Fatalf("the core has %d such errors, want 3: %q", len(texts), texts)
	}
	return texts
}

// Each place where the package makes an error after which the same call can be made again.
func TestErrorsThatCanBeTriedAgain(t *testing.T) {
	_, a, _, _ := holdPair(t)
	up := openOK(t, a)
	o := a
	g := newCutter(t, strings.Join(a.Servers, ","))
	o.Servers = g.urls
	down := openOK(t, o)
	g.set(gateRefuses)
	eventually(t, "down", down.ep.Down)
	o = a
	o.Servers = flaky(t, strings.Join(a.Servers, ","), func(int32) int { return dropConn })
	o.callTimeout = time.Minute
	_, whoLost := openOK(t, o).Who(context.Background())

	bg := context.Background()
	ended, cancel := context.WithTimeout(bg, 0)
	defer cancel()
	other := errors.New("mash: something else")
	answered := func(code int, errCode jetstream.ErrorCode) error {
		return fmt.Errorf("mash: inbox: %w", &jetstream.APIError{Code: code, ErrorCode: errCode, Description: "d"})
	}
	moved := func(text string) error { return fmt.Errorf("mash: reading the directory: %w", errors.New(text)) }
	for name, err := range map[string]error{
		"record not read": apiErr(fmt.Errorf("mash: x is not provisioned: %w: %w", endpoint.ErrNotProvisioned,
			context.DeadlineExceeded)),
		"passing answer":   apiErr(answered(503, 10008)),
		"no connection":    apiErr(syscall.ECONNREFUSED),
		"start to receive": up.holdError(bg, receivingError(fmt.Errorf("mash: inbox: %w", context.DeadlineExceeded))),
		"hold, down":       down.holdError(bg, other),
		"send":             up.sendError(nats.ErrReconnectBufExceeded),
		"send, down":       downError(nil),
		"receive, answer":  up.receiveError(bg, bg, answered(503, 10008), "x"),
		"receive, silence": up.receiveError(bg, bg, other, "x"),
		"receive, down":    down.receiveError(bg, bg, other, "x"),
		"receive, ended":   down.receiveError(bg, ended, nil, "x"),
		"ask, cut":         up.askError(bg, peer, &cutError{}),
		"ask, maybe cut":   up.askError(bg, peer, &cutError{unsure: true}),
		"ask, lost":        up.askError(bg, peer, &lostError{noTime, other}),
		"ask, down":        down.askError(bg, peer, other),
		"who, lost":        whoLost,
		"answer, lost":     up.answerError(bg, bg, other),
		"answer, not sent": down.answerError(bg, bg, endpoint.ErrAnswerNotSent),
		"answer, ended":    down.answerError(bg, ended, fmt.Errorf("%w: %w", endpoint.ErrAnswerNotSent, ended.Err())),
		"answer, down":     down.answerError(bg, bg, other),
	} {
		t.Run(name, func(t *testing.T) { wantKind(t, err, ErrUnreachable) })
	}
	for _, text := range movedTexts(t) {
		t.Run(text, func(t *testing.T) { wantKind(t, apiErr(moved(text)), ErrUnreachable) })
	}
	unknown := up.answerError(bg, bg, endpoint.ErrAnswerUnknown)
	wantKind(t, unknown, nil)
	const notKnown = "mash: the answer was sent, but it is not known whether the server let it through; " + mayHave
	if unknown.Error() != notKnown || errors.Is(unknown, ErrNotAllowed) {
		t.Errorf("answer, not known: %v", unknown)
	}
	// These stay: they need something else than the same call.
	for _, err := range []error{
		apiErr(answered(503, jetstream.JSErrCodeJetStreamNotEnabled)),
		apiErr(answered(503, jetstream.JSErrCodeJetStreamNotEnabledForAccount)),
		apiErr(answered(503, 10077)), // the store refused the mail: the mailbox is full
		apiErr(answered(400, 10003)),
		up.receiveError(bg, bg, answered(500, 1), "x"),
		apiErr(errors.New("mash: the server address contains a password; take it out and try again")),
	} {
		wantKind(t, err, nil)
	}
}

// An answer of the server says "try again" only when it passes by itself.
func TestReceiveErrorForAnAnswerOfTheServer(t *testing.T) {
	_, a, _, _ := holdPair(t)
	e := openOK(t, a)
	const said = "mash: the server answered with an error while x: d"
	for _, tc := range []struct {
		name    string
		errCode jetstream.ErrorCode
		want    error // the sentinel; nil: none
		text    string
	}{
		{"temporarily unavailable", 10008, ErrUnreachable, said + "; try again"},
		{"stream offline", 10118, ErrUnreachable, said + "; try again"},
		{"consumer offline", 10119, ErrUnreachable, said + "; try again"},
		{"not enabled for the account", jetstream.JSErrCodeJetStreamNotEnabledForAccount, nil, said},
		{"store failed", 10077, nil, said},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause := &jetstream.APIError{Code: 503, ErrorCode: tc.errCode, Description: "d"}
			got := e.receiveError(context.Background(), context.Background(), fmt.Errorf("mash: inbox: %w", cause), "x")
			wantKind(t, got, tc.want)
			if got.Error() != tc.text || !errors.Is(got, cause) {
				t.Errorf("got %q, want %q with its cause", got, tc.text)
			}
		})
	}
}

// A text that says "try again" is in an error that answers to ErrUnreachable.
func TestTryAgainTextsAreUnreachable(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		var outer []ast.Node // the nodes around n
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				outer = outer[:len(outer)-1]
				return true
			}
			if s, ok := n.(*ast.BasicLit); ok && s.Kind == token.STRING {
				if text, _ := strconv.Unquote(s.Value); strings.Contains(text, "try again") {
					found++
					if !slices.ContainsFunc(outer, triedAgain) {
						t.Errorf("%s: %s without ErrUnreachable", fset.Position(s.Pos()), s.Value)
					}
				}
			}
			outer = append(outer, n)
			return true
		})
	}
	if found == 0 {
		t.Error("no text found")
	}
}

// triedAgain is whether n gives its text ErrUnreachable, or only looks for the text.
func triedAgain(n ast.Node) bool {
	is := func(x ast.Expr, name string) bool { id, ok := x.(*ast.Ident); return ok && id.Name == name }
	switch n := n.(type) {
	case *ast.CompositeLit:
		return is(n.Type, "apiError") && slices.ContainsFunc(n.Elts, func(x ast.Expr) bool {
			kv, ok := x.(*ast.KeyValueExpr)
			return ok && is(kv.Key, "kind") && is(kv.Value, "ErrUnreachable")
		})
	case *ast.CallExpr:
		sel, ok := n.Fun.(*ast.SelectorExpr)
		return ok && is(sel.X, "strings") && sel.Sel.Name == "Contains" ||
			is(n.Fun, "as") && len(n.Args) > 0 && is(n.Args[0], "ErrUnreachable")
	}
	return false
}
