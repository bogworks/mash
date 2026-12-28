package mash

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"syscall"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/sap"
)

// apiError is an error of this package: its text, the sentinel it answers to (nil: none) and the cause.
type apiError struct {
	text        string
	kind, cause error
}

func (e *apiError) Error() string { return e.text }

func (e *apiError) Unwrap() []error {
	if e.kind == nil {
		return []error{e.cause}
	}
	return []error{e.kind, e.cause}
}

// ownLimit is out, from a call that may have been ended by mash's own time limit: limited is caller with that limit.
// When it was, out matches ErrUnreachable too, unless it names a remedy of its own.
func ownLimit(caller, limited context.Context, out error) error {
	if caller.Err() != nil || !errors.Is(limited.Err(), context.DeadlineExceeded) ||
		!errors.Is(out, context.DeadlineExceeded) || errors.Is(out, ErrUnreachable) || saysWhatToDo(out) {
		return out
	}
	return &apiError{text: out.Error(), kind: ErrUnreachable, cause: out}
}

// downKind is down, the error of a lost connection, as the kind of a call's error. It is nil when the caller's own
// context has ended and down is ErrUnreachable: such a call's error does not match that.
func downKind(caller context.Context, down error) error {
	if caller.Err() != nil && errors.Is(down, ErrUnreachable) {
		return nil
	}
	return down
}

// credsFileError is a credentials file that cannot be used.
type credsFileError struct{ err error }

func (e *credsFileError) Error() string { return e.err.Error() }
func (e *credsFileError) Unwrap() error { return e.err }

// apiErr is err, from the core, as this package returns it. The order of the cases matters: several of these failures
// are also net.Errors, or are wrapped in one of the core's wider kinds.
func apiErr(err error) error {
	switch err.(type) {
	case nil, *apiError, *UncertainError:
		return err
	}
	as := func(kind error, what string) error {
		text := "mash: "
		if what != "" {
			text += what + ": "
		}
		return &apiError{text: text + said(err), kind: kind, cause: err}
	}
	var missing *endpoint.CredsMissingError
	var file *credsFileError
	var reread *natsauth.CredsFileError // the same, found when the connection came back
	var timeout *endpoint.SendTimeoutError
	var publish *endpoint.PublishError
	var refused *endpoint.RefusedError
	var unknown *endpoint.NoEndpointError
	var suspended *endpoint.RecipientSuspendedError
	var large *endpoint.TooLargeError
	var origin *endpoint.RelayOriginError
	switch {
	// Before context.Canceled: a send that the caller cancels may be stored, and errors.Is still finds the cancel.
	case errors.As(err, &timeout):
		return &UncertainError{Key: timeout.Key, Err: timeout.Err, ambiguous: timeout.Ambiguous}
	case errors.As(err, &publish) && mayBeStored(publish.Err):
		return &UncertainError{Key: publish.Key, Err: publish.Err}
	case errors.As(err, &refused) && refused.Prompt:
		return &apiError{text: "mash: the server does not allow a prompt to " + sap.Display(refused.To) +
			"; ask the administrator what the endpoint may do", kind: ErrNotAllowed, cause: err}
	case errors.As(err, &refused):
		return &apiError{text: fmt.Sprintf("mash: the server does not allow mail to %s; ask the administrator what the "+
			"endpoint may do. A refusal can rarely belong to an earlier send, so this mail may still have been stored: "+
			"a send with the Key %q within 2 minutes stores it once", sap.Display(refused.To), refused.Key),
			kind: ErrNotAllowed, cause: err}
	case errors.As(err, &unknown):
		return &apiError{text: fmt.Sprintf("mash: no endpoint has the address %s; check it, for example with Who",
			echo.Quote(unknown.Name)), kind: ErrNoEndpoint, cause: err}
	case errors.As(err, &suspended):
		return &apiError{text: "mash: the mailbox of " + suspended.To + " takes no mail at the moment; " +
			"try later, or ask the administrator", cause: err}
	case errors.As(err, &large):
		return &apiError{text: fmt.Sprintf("mash: the text is too long: the mail is %d bytes with its headers and the "+
			"limit is %d; send a shorter text, or put the content in a file and send its path", large.Size, large.Limit),
			kind: ErrTooLarge, cause: err}
	case errors.As(err, &origin):
		return originError(origin)
	case errors.Is(err, context.Canceled):
		return as(nil, "")
	case endpoint.TLSFailure(err) != nil:
		return tlsError(endpoint.TLSFailure(err), err)
	case errors.Is(err, natsauth.ErrOtherUser): // before the general credentials cases: new ones would not help here
		return as(ErrCredentials, "the endpoint has another key now; Close this Endpoint and Open a new one")
	case endpoint.IsAuthFailure(err):
		return as(ErrCredentials, "the server refuses the credentials; ask the administrator for new ones")
	case errors.As(err, &file), errors.As(err, &reread), errors.As(err, &missing), errors.Is(err, natsauth.ErrNotJWTCreds):
		return as(ErrCredentials, "the credentials file cannot be used; check Options.Credentials")
	case errors.Is(err, endpoint.ErrCredsMismatch):
		return as(ErrCredentials, "the credentials are not this endpoint's; check Options.Address and Options.Credentials")
	case errors.Is(err, endpoint.ErrRecordDamaged), errors.Is(err, endpoint.ErrDirectoryUnusable):
		return as(nil, "")
	case errors.Is(err, nats.ErrPermissionViolation):
		return as(ErrNotAllowed, "the server does not allow this; ask the administrator what the endpoint may do")
	case errors.Is(err, endpoint.ErrNotProvisioned):
		if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrKeyDeleted) {
			return as(ErrCredentials, "the endpoint does not exist; ask the administrator to add it with mashctl")
		}
		// The record was not read, so whether it is there is not known.
		_, why, found := strings.Cut(said(err), "is not provisioned: ")
		if !found {
			why = said(err)
		}
		return &apiError{text: "mash: the endpoint's directory record could not be read; try again: " + why,
			kind: ErrUnreachable, cause: err}
	// The core's reads of the directory that lost a race have no error value of their own.
	case strings.Contains(err.Error(), "while it was read; try again"):
		return as(ErrUnreachable, "")
	case passing(err):
		return as(ErrUnreachable, "the server is temporarily unavailable; try again")
	case unreachable(err):
		return as(ErrUnreachable, cannotReach)
	}
	return as(nil, "")
}

const cannotReach = "the server cannot be reached; check Options.Servers and that the server runs"

// severalServers adds to "cannot be reached" from Open with several servers that the NATS client reports one of them.
func severalServers(err error) error {
	if e, ok := err.(*apiError); ok {
		if detail, found := strings.CutPrefix(e.text, "mash: "+cannotReach); found {
			e.text = "mash: " + cannotReach + "; only one server's error is known and another may have refused " +
				"the connection, so try each server alone in Options.Servers" + detail
		}
	}
	return err
}

// mayBeStored reports whether a publish that failed with err may have reached the server: the connection ended while
// the answer was awaited (the client has one error for closed before and after), or the answer was not understood.
func mayBeStored(err error) bool {
	return errors.Is(err, nats.ErrConnectionClosed) || errors.Is(err, nats.ErrDisconnected) ||
		errors.Is(err, jetstream.ErrInvalidJSAck)
}

// originError words a mail that cannot be forwarded. A failure to read it that is not its absence keeps its own kind.
func originError(e *endpoint.RelayOriginError) error {
	what := "names no sender, so it cannot be passed on"
	if e.Cause != nil {
		if !errors.Is(e.Cause, jetstream.ErrMsgNotFound) {
			return apiErr(e.Cause)
		}
		what = "is not in this mailbox"
	}
	return &apiError{text: fmt.Sprintf("mash: SendOptions.Forwards: the mail #%d %s", e.Seq, what), cause: e}
}

// said is the text of err without the "mash: " prefixes of the core.
func said(err error) string {
	return strings.ReplaceAll(strings.TrimPrefix(err.Error(), "mash: "), ": mash: ", ": ")
}

// tlsError has no sentinel: the server was reached, and the settings are wrong.
func tlsError(kind, err error) error {
	what := "the server's certificate is not trusted; set Options.CA to the CA that signed it"
	switch {
	case errors.Is(kind, endpoint.ErrServerCertName):
		what = "the server's certificate does not cover its name in Options.Servers; use a name that it covers"
	case errors.Is(kind, endpoint.ErrServerNotTLS):
		what = "the server does not speak TLS; check Options.Servers"
	case errors.Is(kind, endpoint.ErrServerRefusedClientCert):
		what = "the server refuses the client certificate or asks for one; check Options.Cert and Options.Key"
	}
	// The core's advice in brackets names settings of the mash command.
	detail, _, _ := strings.Cut(said(err), " (the ")
	return &apiError{text: "mash: " + what + ": " + detail, cause: err}
}

// passing reports whether the server answered "JetStream system temporarily unavailable" (10008), or that the stream
// (10118) or the consumer (10119) is offline: the server that holds it is down or not yet recovered. Others do not pass
// by themselves, for example a full mailbox or JetStream that is not enabled.
func passing(err error) bool {
	var answered *jetstream.APIError
	return errors.As(err, &answered) && slices.Contains([]jetstream.ErrorCode{10008, 10118, 10119}, answered.ErrorCode)
}

// unreachable reports whether err is a server that did not answer.
func unreachable(err error) bool {
	// Not errors.As with a net.Error: the errno of a local file that cannot be read passes for one.
	var op *net.OpError
	return errors.As(err, &op) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		// Nothing was sent: the client refused to take the request while it reconnects.
		errors.Is(err, nats.ErrReconnectBufExceeded) || errors.Is(err, nats.ErrConnectionReconnecting) ||
		natsauth.Unreachable(err)
}

func uncertainText(e *UncertainError) string {
	text := "mash: the server did not answer, so the mail may or may not be stored: " +
		"send it again within 2 minutes with the Key of this error, and it is stored once"
	if e.Err != nil && e.gone == "" {
		text += " (" + said(e.Err) + ")"
	}
	if e.ambiguous {
		text += "; a refusal by the server was seen while several sends to this address were on their way, " +
			"so it cannot be told which one it was for"
	}
	if e.gone != "" {
		text += "; " + e.gone
	}
	return text
}
