package endpoint

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/credswap"
	"github.com/bogworks/mash/internal/sap"
)

// A credential delivery (ADR 0218) is a mail message on the endpoint's own subject with CredentialHeader set and a user
// JWT as its body. It is taken by TakeCredential, here by the permanent handler of `mash serve`.

// maxCredentialBody bounds what is read as a credential: a user JWT is a few hundred bytes.
const maxCredentialBody = 16 << 10

// TakeCredential takes a credential delivery for the endpoint addr whose creds file is credsPath. hdr and body are the
// message's. A message without CredentialHeader is not a delivery: it returns report "" and does nothing. Otherwise
// report is one plain line for the person or agent, and the JWT is never in it.
//
//   - A delivery that passes credswap.Check replaces the creds file (same seed, the delivered JWT): taken is true, err nil.
//   - A delivery that credswap refuses as not newer, whose JWT is exactly the one the creds file already holds, is taken
//     too (an earlier handling swapped the file but did not finish): taken is true, err nil, and the report says the
//     credential is already in the creds file. The caller reconnects, as the connection may still use the old JWT.
//   - A delivery that fails, or of a version this mash does not read, replaces nothing: taken is false and err names
//     the failed check.
//
// The sender's trust label is not an input: the JWT's own signature and the checks are the gate.
func TakeCredential(credsPath string, addr sap.Address, hdr nats.Header, body []byte) (taken bool, report string, err error) {
	vals := hdr.Values(CredentialHeader)
	if len(vals) == 0 {
		return false, "", nil
	}
	if len(vals) != 1 || vals[0] != CredentialVersion {
		err = &unreadVersionError{shown: shownVersion(vals)}
		return false, "mash refused " + err.Error() + "; nothing was replaced", err
	}
	if len(body) > maxCredentialBody {
		err = fmt.Errorf("%w: the delivery is too large to be a JWT", credswap.ErrNotJWT)
		return false, refusedLine(err), err
	}
	delivered := string(body)
	if err := credswap.Swap(credsPath, delivered, credswap.Want{Address: addr.String()}); err != nil {
		if errors.Is(err, credswap.ErrNotNewer) && installedJWT(credsPath) == strings.TrimSpace(delivered) {
			return true, "mash found this credential already in the creds file for this endpoint", nil
		}
		return false, refusedLine(err), err
	}
	issued := ""
	if uc, derr := jwt.DecodeUserClaims(strings.TrimSpace(delivered)); derr == nil {
		issued = " (issued " + time.Unix(uc.IssuedAt, 0).UTC().Format(time.RFC3339) + ")"
	}
	return true, "mash took a new credential for this endpoint" + issued, nil
}

// unreadVersionError is the refusal of a delivery whose version this mash does not read. It is a fault of the delivery,
// so permanentRefusal counts it permanent.
type unreadVersionError struct{ shown string }

func (e *unreadVersionError) Error() string {
	return "a credential delivery of version " + e.shown + ", which this mash does not read"
}

// credentialRetryDelay is how long a delivery that failed for a transient reason waits before it is redelivered; tests
// shorten it.
var credentialRetryDelay = 5 * time.Second

// permanentRefusal reports whether err, from TakeCredential, is a fault of the delivery itself (a seed; a JWT too
// large, malformed, badly signed or a bearer token; one for another account, name or key; one expired, issued in the
// future or not newer; or a version this mash does not read), which redelivery cannot cure: the handler acknowledges
// it. Every other error is transient: the lock was held too long (credswap.ErrLockTimeout), the creds file changed
// under the swap (credswap.ErrChanged) or is not a usable credential right now (credswap.ErrCurrentCreds), or a read,
// write or rename failed. The handler releases those for redelivery, so a valid delivery is not lost to them.
func permanentRefusal(err error) bool {
	var uv *unreadVersionError
	if errors.As(err, &uv) {
		return true
	}
	for _, s := range []error{
		credswap.ErrSeedDelivered, credswap.ErrTooLarge, credswap.ErrNotJWT, credswap.ErrBadSignature,
		credswap.ErrBearerToken, credswap.ErrWrongSigner, credswap.ErrNotValidNow, credswap.ErrIssuedInFuture,
		credswap.ErrWrongAccount, credswap.ErrWrongName, credswap.ErrWrongKey, credswap.ErrNotNewer,
	} {
		if errors.Is(err, s) {
			return true
		}
	}
	return false
}

// installedJWT is the JWT of the creds file at path, or "" when it cannot be read. It is a read-only look and takes no
// lock: a comparison with a delivery that has just been refused as not newer.
func installedJWT(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	tok, err := nkeys.ParseDecoratedJWT(b)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(tok)
}

// afterTakeCredential is called by handleCredential after TakeCredential and before the lease is checked again; tests
// set it to lose the lease at that point.
var afterTakeCredential = func() {}

// refusedLine is the report of a failed check: credswap's text without its package prefix.
func refusedLine(err error) string {
	return "mash refused a credential delivery: " + strings.TrimPrefix(err.Error(), "credswap: ") + "; nothing was replaced"
}

// shownVersion is the version value of a delivery as a short printable string; it is the sender's text.
func shownVersion(vals []string) string {
	v := strings.Join(vals, ",")
	var b strings.Builder
	for _, r := range v {
		if b.Len() >= 24 {
			b.WriteString("...")
			break
		}
		if r < 0x20 || r > 0x7e {
			r = '?'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// ReportCredentials registers report, called with the report line of each credential delivery the serve handles, taken
// or refused (the session's channel notice, in `mash serve`). Call it before Run.
func (e *Endpoint) ReportCredentials(report func(msg string)) {
	e.credMu.Lock()
	e.credReport = report
	e.credMu.Unlock()
}

// LastCredentialLine is the report of the last credential delivery this serve handled, and false when it handled none.
// It is held in memory and does not outlive the serve.
func (e *Endpoint) LastCredentialLine() (line string, ok bool) {
	e.credMu.Lock()
	defer e.credMu.Unlock()
	return e.credLast, e.credLast != ""
}

// handleCredential is the serve handler of a credential delivery. It runs the same TakeCredential the CLI does, shows
// the report line (never the JWT), acknowledges the message whether taken or refused for a fault of the delivery, so it
// is not handled twice, and after a swap reconnects the live connection so it signs in with the new creds file. Without the lease it does
// nothing but release the message to the holder.
func (e *Endpoint) handleCredential(m jetstream.Msg) {
	if !e.mayAck(pending{}) {
		_ = m.Nak()
		return
	}
	taken, report, terr := TakeCredential(e.cfg.Creds, e.ident, m.Headers(), m.Data())
	afterTakeCredential()
	// The lease may be lost during the swap: the new holder would redo it. Neither ack, notify nor reconnect; release the
	// message so the holder is redelivered it, and a delivery whose JWT is already in the file is then taken as installed.
	if !e.mayAck(pending{}) {
		e.log.Printf("the lease was lost while a credential delivery was handled; it is released to the holder, not acknowledged")
		_ = m.Nak()
		return
	}
	// A transient failure (lock, read or write) is no verdict on the delivery: release it for retry, with no notice and no
	// reconnect, so the delivery is not lost before a credential is installed.
	if terr != nil && !permanentRefusal(terr) {
		e.log.Printf("a credential delivery could not be handled and will be retried in %s: %v", credentialRetryDelay, terr)
		_ = m.NakWithDelay(credentialRetryDelay)
		return
	}
	e.log.Printf("%s", report)
	e.credMu.Lock()
	e.credLast = report
	notify := e.credReport
	e.credMu.Unlock()
	// A confirmed ack, before the reconnect can drop it: a refused delivery must not come back either.
	ctx, cancel := context.WithTimeout(context.Background(), ackTimeout)
	if err := m.DoubleAck(ctx); err != nil {
		e.log.Printf("ack of a credential delivery: %v", err)
	}
	cancel()
	if notify != nil {
		notify(report)
	}
	if taken {
		// The creds file is read at every connect (natsauth.UserCredentials), so the reconnect signs in with the new JWT.
		if err := e.nc.ForceReconnect(); err != nil && !errors.Is(err, nats.ErrConnectionClosed) {
			e.log.Printf("reconnect with the new credential: %v", err)
		}
	}
}
