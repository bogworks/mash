package endpoint

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/credswap"
	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/kind"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/storedmsg"
)

// A credential delivery (ADR 0218) is a mail message on the endpoint's own subject with CredentialHeader set and a user
// JWT as its body. It is taken by TakeCredential, here by the permanent handler of `mash serve`.

// maxCredentialBody bounds what is read as a credential: a user JWT is a few hundred bytes.
const maxCredentialBody = 16 << 10

// tookLine begins the report of a delivery that passed the checks and replaced the creds file.
const tookLine = "mash took a new credential for this endpoint"

// TakeCredential takes a credential delivery for the endpoint addr whose creds file is credsPath. hdr and body are the
// message's. A message without CredentialHeader is not a delivery: it returns report "" and does nothing. Otherwise
// report is one plain line for the person or agent, and the JWT is never in it.
//
//   - A delivery that passes credswap.Check replaces the creds file (same seed, the delivered JWT): taken is true, err nil.
//   - A delivery whose JWT is exactly the one the creds file already holds is taken too, even once it has expired (an
//     earlier handling swapped the file but did not finish): taken is true, err nil, and the report says the credential
//     is already in the creds file; credswap is not called. The caller reconnects, as the connection may still use the
//     old JWT.
//   - A delivery that fails, or of a version this mash does not read, replaces nothing: taken is false and err names
//     the failed check.
//
// The sender's trust label is not an input: the JWT's own signature and the checks are the gate.
func TakeCredential(credsPath string, addr sap.Address, hdr nats.Header, body []byte) (taken bool, report string, err error) {
	return TakeCredentialContext(context.Background(), credsPath, addr, hdr, body)
}

// TakeCredentialContext is TakeCredential with a context that bounds the wait for the creds lock: when ctx is done the
// wait ends as credswap.ErrLockTimeout, a transient refusal.
func TakeCredentialContext(ctx context.Context, credsPath string, addr sap.Address, hdr nats.Header, body []byte) (taken bool, report string, err error) {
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
	// The JWT the creds file holds is taken, whatever the clock says: one that has since expired is still the one
	// installed, not a refusal.
	if cur := installedJWT(credsPath); cur != "" && cur == strings.TrimSpace(delivered) {
		return true, "mash found this credential already in the creds file for this endpoint", nil
	}
	if err := credswap.SwapContext(ctx, credsPath, delivered, credswap.Want{Address: addr.String()}); err != nil {
		return false, refusedLine(err), err
	}
	issued := ""
	if uc, derr := jwt.DecodeUserClaims(strings.TrimSpace(delivered)); derr == nil {
		issued = " (issued " + time.Unix(uc.IssuedAt, 0).UTC().Format(time.RFC3339) + ")"
	}
	return true, tookLine + issued, nil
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
	if !e.mayAck(delivery.Pending{}) {
		_ = m.Nak()
		return
	}
	taken, report, terr := TakeCredential(e.cfg.Creds, e.ident, m.Headers(), m.Data())
	switch e.settleCredential(taken, report, terr, credentialRetryDelay, func() {
		// A confirmed ack, before the reconnect can drop it: a refused delivery must not come back either.
		ctx, cancel := context.WithTimeout(context.Background(), ackTimeout)
		defer cancel()
		if err := m.DoubleAck(ctx); err != nil {
			e.log.Printf("ack of a credential delivery: %v", err)
		}
	}) {
	case credentialLost:
		_ = m.Nak()
	case credentialRetry:
		_ = m.NakWithDelay(credentialRetryDelay)
	}
}

// credentialEnd is what became of a delivery that TakeCredential has handled.
type credentialEnd int

const (
	credentialSettled credentialEnd = iota // taken, or refused for good: reported
	credentialRetry                        // no verdict on it: it is tried again
	credentialLost                         // the lease was lost meanwhile: it is the holder's
)

// settleCredential follows TakeCredential, in serve and in a Receiver's own look. ack runs for a settled delivery,
// after the report line and before the notice and the reconnect. retryIn is for the log line.
func (e *Endpoint) settleCredential(taken bool, report string, terr error, retryIn time.Duration, ack func()) credentialEnd {
	afterTakeCredential()
	// The lease may be lost during the swap: the new holder would redo it. Neither ack, notify nor reconnect; release the
	// message so the holder is redelivered it, and a delivery whose JWT is already in the file is then taken as installed.
	if !e.mayAck(delivery.Pending{}) {
		e.log.Printf("the lease was lost while a credential delivery was handled; it is released to the holder, not acknowledged")
		return credentialLost
	}
	// A transient failure (lock, read or write) is no verdict on the delivery: release it for retry, with no notice and no
	// reconnect, so the delivery is not lost before a credential is installed.
	if terr != nil && !permanentRefusal(terr) {
		e.log.Printf("a credential delivery could not be handled and will be retried in %s: %v", retryIn, terr)
		return credentialRetry
	}
	// A credential "already in the creds file" may have expired since, so only a newly taken one is routine.
	out := e.log
	if strings.HasPrefix(report, tookLine) {
		out = e.routine()
	}
	out.Printf("%s", report)
	e.credMu.Lock()
	e.credLast = report
	notify := e.credReport
	e.credMu.Unlock()
	ack()
	if notify != nil {
		notify(report)
	}
	if taken {
		// The creds file is read at every connect (natsauth.UserCredentials), so the reconnect signs in with the new JWT.
		if err := e.nc.ForceReconnect(); err != nil && !errors.Is(err, nats.ErrConnectionClosed) {
			e.log.Printf("reconnect with the new credential: %v", err)
		}
	}
	return credentialSettled
}

// holdsCredential reports whether the creds file at path holds the JWT delivered.
func holdsCredential(path, delivered string) bool {
	cur := installedJWT(path)
	return cur != "" && cur == strings.TrimSpace(delivered)
}

// checkName is the short name of a failed check, for the one-line entry of a delivery in the views.
func checkName(err error) string {
	switch {
	case errors.Is(err, credswap.ErrSeedDelivered):
		return "holds a seed"
	case errors.Is(err, credswap.ErrNotJWT):
		return "not a JWT"
	case errors.Is(err, credswap.ErrBadSignature):
		return "bad signature"
	case errors.Is(err, credswap.ErrWrongAccount):
		return "wrong account"
	case errors.Is(err, credswap.ErrWrongName):
		return "wrong name"
	case errors.Is(err, credswap.ErrWrongKey):
		return "wrong key"
	case errors.Is(err, credswap.ErrNotNewer):
		return "not newer"
	case errors.Is(err, credswap.ErrCurrentCreds):
		return "current creds unreadable"
	case errors.Is(err, credswap.ErrChanged):
		return "creds file changed"
	case errors.Is(err, credswap.ErrWrongSigner):
		return "wrong signer"
	case errors.Is(err, credswap.ErrNotValidNow):
		return "expired or not yet valid"
	case errors.Is(err, credswap.ErrIssuedInFuture):
		return "issued in the future"
	case errors.Is(err, credswap.ErrBearerToken):
		return "bearer token"
	case errors.Is(err, credswap.ErrTooLarge):
		return "too large"
	case errors.Is(err, credswap.ErrLockTimeout):
		return "creds file locked"
	}
	return "not readable"
}

// CredentialEntry is what the views show of a delivery: mash's own one-line status, never the JWT. It reads the creds
// file and runs the checks without swapping anything. The status is one of:
//
//   - taken: the creds file holds this very JWT;
//   - refused, with the short name of the failed check (a delivery that is valid but not issued later than the current
//     credential is "not newer": an older one, or one a later credential replaced);
//   - not taken yet: it would pass the checks and no command or serve has taken it.
//
// Line is the status alone (at most 33 characters, so a table cell cut to 34 shows it whole); the time it was issued
// is Issued, and the read view prints it on a line of its own.
func CredentialEntry(credsPath string, addr sap.Address, hdr nats.Header, body []byte) render.Credential {
	c := render.Credential{}
	if len(body) <= maxCredentialBody {
		if uc, err := jwt.DecodeUserClaims(strings.TrimSpace(string(body))); err == nil {
			c.Issued = time.Unix(uc.IssuedAt, 0).UTC()
		}
	}
	vals := hdr.Values(CredentialHeader)
	switch {
	case len(vals) != 1 || vals[0] != CredentialVersion:
		c.Refused = "wrong version"
	case len(body) > maxCredentialBody:
		c.Refused = "not a JWT"
	default:
		cur, err := os.ReadFile(credsPath)
		if err != nil {
			c.Refused = "current creds unreadable"
			break
		}
		if holdsCredential(credsPath, string(body)) {
			c.Taken = true // the installed JWT stays taken after it expires
			break
		}
		_, err = credswap.Check(cur, string(body), credswap.Want{Address: addr.String()})
		switch {
		case err == nil:
		default:
			c.Refused = checkName(err)
		}
	}
	switch {
	case c.Taken:
		c.Line = "credential taken"
	case c.Refused != "":
		c.Line = "credential refused: " + c.Refused
	default:
		c.Line = "credential not taken yet"
	}
	return c
}

// credentialMail is the entry of a delivery in the views: mash's own line as the body, with the structured status.
func (e *Endpoint) credentialMail(raw *jetstream.RawStreamMsg) render.Mail {
	c := CredentialEntry(e.cfg.Creds, e.ident, raw.Header, raw.Data)
	body := c.Line
	if !c.Issued.IsZero() {
		body += "\nissued " + c.Issued.Format(time.RFC3339)
	}
	return render.Mail{Seq: raw.Sequence, From: "mash", Trust: "mash", At: raw.Time, Body: []byte(body), Kind: kind.Of("fyi"), Credential: &c}
}

// TakeCredentials is how an endpoint that never runs `mash serve` takes a credential delivery (ADR 0218): a command that
// reads the inbox calls it before it lists or shows anything. It reads the messages the inbox retains on the endpoint's
// own mail subject, oldest first (so a newer delivery wins), from the cursor (below) up to the last sequence the stream
// had when the read began, and runs TakeCredential, the same checks and swap as serve, on each delivery that carries
// CredentialHeader. The endpoint may not create a consumer, so the messages are read by sequence, a batch at a time,
// each read a get with next_by_subj on the mail subject: the server skips sequences with no message on it, and no more
// messages on it ends the scan.
//
// The scan keeps a cursor (ADR 0225), a state file in the spool directory holding the inbox stream's identity and the
// last sequence scanned in full, so a flood of ordinary mail ahead of a delivery is read once, not again on every run.
// A run starts after the cursor, or at the first retained sequence when there is no cursor, it is damaged, or it names
// another stream (the stream was recreated). The cursor advances over messages that were handled or are not deliveries,
// (a delivery that is refused is reported once, by the run that meets it, and the cursor passes it) and stops at a read
// error. It is written once, at the end of the run, also when the scan ran out of its budget, which is how the next run
// resumes there; a write that fails is ignored. With no state directory there is no cursor. Runs of one endpoint take
// turns: an exclusive advisory lock on credscan.lock in the spool directory is held from before the cursor is read until
// after it is written, so a run that waits reads the cursor of the one before it and does not report what that one
// reported. The wait ends with the scan's own deadline: a run that cannot get the lock in time returns
// ErrCredentialScanIncomplete (or, when the caller's own context ended, that error). The scan has a
// deadline of its own (credentialScanContext). A scan that runs out of that budget while the caller's own context is
// still live returns the reports collected so far and ErrCredentialScanIncomplete (wrapping context.DeadlineExceeded):
// it is not a failure, the caller warns and goes on, and serve or a later command takes what was not reached. Every
// other scan error, the caller's own deadline or cancellation included, is returned as an error that fails the command.
//
// A delivery is handled, and stays silent, when it is the credential the creds file holds already or is not issued later
// than it (taken before, or older: the listing still shows it as taken or "not newer"), and when the creds file changed
// under the swap (serve or another command took one first). A delivery that fails any other check is refused and
// reported, once, by the run that meets it: the cursor passes it, so a later command does not report it again (the
// message stays in the inbox for its age, and a flood behind it cannot pin the cursor). The messages are not acknowledged: an acknowledgement belongs to serve, and a command at a shell does not
// ack ordinary mail either. A serve that later consumes a delivery taken here finds it already held.
//
// reports are plain lines for stderr, never holding the JWT. After a take this connection is not reconnected: the command
// ends, and the next one signs in with the new creds file.
func (e *Endpoint) TakeCredentials(ctx context.Context) (reports []string, err error) {
	s, perr, pre := e.pre.takeInbox()
	if !pre {
		s, perr = e.js.Stream(ctx, e.ident.InboxStream())
	}
	if perr != nil {
		return nil, fmt.Errorf("mash: inbox: %w", perr)
	}
	if pre {
		defer e.pre.putInbox(s) // the read that follows uses the first wave's stream, so the open stays one round
	}
	info := s.CachedInfo()
	first, last := info.State.FirstSeq, info.State.LastSeq
	if info.State.Msgs == 0 || last < first {
		return nil, nil
	}
	id := streamIdentity(info)
	// The scan has its own deadline, a part of the caller's, so the listing or read that follows it still has time. A
	// scan that runs out of it, with the caller's context still live, is ErrCredentialScanIncomplete.
	parent := ctx
	ctx, cancel := credentialScanContext(parent)
	defer cancel()
	incomplete := func() error {
		if ctx.Err() != nil && parent.Err() == nil {
			return fmt.Errorf("%w: %w", ErrCredentialScanIncomplete, context.DeadlineExceeded)
		}
		return nil
	}
	if e.cfg.StateDir != "" {
		// One scan at a time per endpoint, from before the cursor is read until after it is written, so a second run
		// reads the first run's cursor. The wait ends with the scan's own deadline.
		unlock, lerr := e.lockCredentialScan(ctx)
		if lerr != nil {
			if err := incomplete(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("mash: inbox: %w", parent.Err())
		}
		defer unlock() // registered before the cursor write below, so it runs after it
	}
	start := first
	if c, ok := e.readCredentialCursor(id); ok && c <= last && c+1 > start { // a cursor past the stream's end is damaged: scan from first
		start = c + 1
	}
	scanned, err := e.scanCredentials(ctx, s, start, last, incomplete, func(raw *jetstream.RawStreamMsg) (bool, error) {
		taken, report, terr := TakeCredentialContext(ctx, e.cfg.Creds, e.ident, raw.Header, raw.Data)
		switch {
		case taken:
			reports = append(reports, report)
		case terr == nil, errors.Is(terr, credswap.ErrNotNewer):
		case errors.Is(terr, credswap.ErrChanged):
			// The creds file changed under the swap: nothing is reported, but the next run tries this delivery again.
			return true, nil
		default:
			reports = append(reports, report)
			// a transient failure (a locked or unreadable creds file, a failed write): the delivery may be valid, so
			// the cursor stays before it and the next run tries it again; a permanent refusal is reported once
			return !permanentRefusal(terr), nil
		}
		return false, nil
	})
	e.writeCredentialCursor(id, scanned, start-1)
	return reports, err
}

// scanCredentials reads the mail subject of s from start to last and hands each credential delivery that is not yet
// taken to take. keep from take says that a cursor stays before this one; an error ends the scan. scanned is the last
// sequence scanned in full, as far as a cursor may be advanced. incomplete is why the scan's own time has run out.
func (e *Endpoint) scanCredentials(ctx context.Context, s jetstream.Stream, start, last uint64, incomplete func() error,
	take func(*jetstream.RawStreamMsg) (keep bool, err error)) (scanned uint64, err error) {
	scanned = start - 1
	stopped := false // a delivery to try again or an error was met: the cursor stays before it
	mailSubject := e.ident.MailSubject()
	batches := 0
	for seq := start; seq <= last; {
		if err := incomplete(); err != nil {
			return scanned, err
		}
		if batches++; credentialScanMaxBatches > 0 && batches > credentialScanMaxBatches {
			return scanned, fmt.Errorf("%w: %w", ErrCredentialScanIncomplete, context.DeadlineExceeded)
		}
		// A batch of requests goes out together (a round trip per batch, not per message). Each asks next_by_subj on the
		// mail subject: the stream answers with the next message on it at or after the sequence, so a sequence with no
		// message, or one on another subject, is answered by the one after it. A message is handled at its own
		// sequence only, so none is handled twice. No more messages on the subject (404) is the end of the scan.
		n := int(min(uint64(countBatch), last-seq+1))
		raws := make([]*jetstream.RawStreamMsg, n)
		errs := make([]error, n)
		parallel(n, fetchConcurrency, func(i int) {
			raws[i], errs[i] = storedmsg.Get(ctx, e.nc, s, seq+uint64(i), mailSubject)
		})
		next := seq + uint64(n)
		jump := uint64(0)
		for i, raw := range raws {
			if errors.Is(errs[i], storedmsg.ErrHidden) {
				continue // at this sequence or after it, and no mail: the ones after it are asked for by themselves
			}
			if errs[i] != nil {
				if errors.Is(errs[i], jetstream.ErrMsgNotFound) {
					next = last + 1 // nothing more on the subject at or after this sequence
					break
				}
				if !stopped {
					scanned, stopped = seq+uint64(i)-1, true
				}
				if err := incomplete(); err != nil {
					return scanned, err
				}
				return scanned, fmt.Errorf("mash: inbox: read #%d: %w", seq+uint64(i), errs[i])
			}
			if raw.Sequence != seq+uint64(i) {
				if raw.Sequence >= seq+uint64(n) && (jump == 0 || raw.Sequence < jump) {
					jump = raw.Sequence
				}
				continue
			}
			if !e.isMail(raw) || len(raw.Header.Values(CredentialHeader)) == 0 {
				continue
			}
			if c := CredentialEntry(e.cfg.Creds, e.ident, raw.Header, raw.Data); c.Taken || c.Refused == "not newer" {
				continue
			}
			keep, err := take(raw)
			if keep && !stopped {
				scanned, stopped = seq+uint64(i)-1, true
			}
			if err != nil {
				return scanned, err
			}
		}
		if next <= last && jump > next {
			next = jump // the first message on the subject past the batch
		}
		if !stopped {
			scanned = next - 1
		}
		seq = next
	}
	return scanned, nil
}

// credentialCursorFile is the name, in the spool directory, of the cursor of TakeCredentials: one line, the inbox
// stream's identity, a space and the last sequence scanned in full.
const credentialCursorFile = "credscan"

// credentialScanMaxBatches, when above zero, ends a scan as incomplete after that many batches (tests only).
var credentialScanMaxBatches int

// SetCredentialScanMaxBatchesForTest ends every credential scan as incomplete after n batches and returns the function
// that restores it.
func SetCredentialScanMaxBatchesForTest(n int) (restore func()) {
	old := credentialScanMaxBatches
	credentialScanMaxBatches = n
	return func() { credentialScanMaxBatches = old }
}

// readCredentialCursor is the sequence the cursor holds for the inbox stream with identity id, and whether there is
// one: a missing or damaged file, another stream's cursor, and no state directory all say no.
func (e *Endpoint) readCredentialCursor(id string) (uint64, bool) {
	if e.cfg.StateDir == "" {
		return 0, false
	}
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		return 0, false
	}
	b, err := os.ReadFile(filepath.Join(dir, credentialCursorFile))
	if err != nil {
		return 0, false
	}
	line := strings.TrimSuffix(string(b), "\n")
	i := strings.LastIndex(line, " ")
	if i < 0 || line[:i] != id {
		return 0, false
	}
	n, err := strconv.ParseUint(line[i+1:], 10, 64)
	return n, err == nil
}

// writeCredentialCursor records that the stream with identity id was scanned in full up to seq, unless that is no
// further than from. It is best effort: a failure is ignored, and the next run scans again.
func (e *Endpoint) writeCredentialCursor(id string, seq, from uint64) {
	if e.cfg.StateDir == "" || seq <= from {
		return
	}
	dir, err := SpoolDir(e.cfg)
	if err != nil || os.MkdirAll(dir, 0o700) != nil {
		return
	}
	_ = replaceFile(filepath.Join(dir, credentialCursorFile), []byte(id+" "+strconv.FormatUint(seq, 10)+"\n"))
}

// ErrCredentialScanIncomplete is returned by TakeCredentials, with the reports collected so far, when the credential
// scan ran out of its own time budget while the caller's context was still live. The scan did not reach every message.
var ErrCredentialScanIncomplete = errors.New("mash: inbox: the credential scan ran out of time")

// credentialScanBudget is the budget of the scan given the caller's remaining time, and whether the caller set a
// deadline; tests shorten it through SetCredentialScanBudgetForTest.
var credentialScanBudget = func(remaining time.Duration, hasDeadline bool) time.Duration {
	if !hasDeadline {
		return credentialScanNoDeadline
	}
	return remaining / 2
}

// SetCredentialScanBudgetForTest replaces the scan budget with a fixed d and returns the function that restores it.
func SetCredentialScanBudgetForTest(d time.Duration) (restore func()) {
	old := credentialScanBudget
	credentialScanBudget = func(time.Duration, bool) time.Duration { return d }
	return func() { credentialScanBudget = old }
}

// credentialScanNoDeadline is the budget of the credential scan of TakeCredentials when the caller set no deadline.
const credentialScanNoDeadline = 6 * time.Second

// credentialScanContext is ctx bounded to half of what the caller has left (the configured call timeout governs it), so
// the command's own work after the scan keeps the other half.
func credentialScanContext(ctx context.Context) (context.Context, context.CancelFunc) {
	dl, ok := ctx.Deadline()
	budget := credentialScanBudget(time.Until(dl), ok)
	return context.WithTimeout(ctx, max(budget, 0))
}
