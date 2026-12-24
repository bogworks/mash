package policyapply

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
)

// EndpointAdder builds the account record of an endpoint create (policyserve.Issuer). It is also the BaseReader of
// the record it built from.
type EndpointAdder interface {
	BaseReader
	// AddEndpoint returns the signed account record: the agreed one with the endpoint's scoped key added, everything
	// else unchanged. done is true, with tok the agreed record's token (it carries the key), when the agreed record
	// already carries that key and template: nothing is signed.
	AddEndpoint(ctx context.Context, ep listset.EndpointTemplate) (tok string, done bool, err error)
}

// ChangeNamer is optionally implemented by an EndpointAdder: it names the parts of the account record that changed
// since AddEndpoint read it, so that the refusal says what changed (apply.ChangedParts).
type ChangeNamer interface {
	Changes(ctx context.Context) ([]string, error)
}

// WriteEndpointInput is what WriteEndpoint needs.
type WriteEndpointInput struct {
	Cluster Cluster
	Issuer  EndpointAdder
	// Endpoint is the new endpoint's template (role = its address).
	Endpoint listset.EndpointTemplate
	// Owner and Account are the owner the account belongs to and the account's public key.
	Owner, Account string
	Trust          apply.Trust
	// Limits are the account JWT limits of the servers (listset.CheckSignedAccountWrite).
	Limits []listset.ServerLimits
	// Servers is the declared server count (0 none given).
	Servers int
	// CheckBase, if set, is called with the account record the servers agree on, the one the write is built from, before
	// anything is pushed, on a rerun too. An error stops the write with nothing pushed.
	CheckBase func(base string) error
	// BeforePush, if set, is called with the signed token after the account size check and before anything is checked
	// against the servers or pushed. An error stops the write with nothing pushed (the engine uses it to refuse a
	// record that the ledger could not store).
	BeforePush func(tok string) error
	// BeforeCompare, if set, is called once the servers are known and before the compare that precedes the push (the
	// engine checks that it still holds the ledger lock). An error stops the write with nothing pushed.
	BeforeCompare func(ctx context.Context) error
}

// EndpointSizeError is the refusal of a signed account record over a server's limit. Nothing was pushed.
type EndpointSizeError struct {
	Owner, Subject string
	Bytes          int
	Problems       []listset.Problem
}

func (e *EndpointSizeError) Error() string {
	var b strings.Builder
	b.WriteString("the account that holds " + e.Owner + " is full: ")
	for i, p := range e.Problems {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(p.String())
	}
	return b.String()
}

// EndpointWritten is what WriteEndpoint did. Token is the signed account record that was pushed; when Done, the account
// record the servers agree on, which already carries the key (nothing was signed). Done is true when the agreed record
// already carried the endpoint's key and template. Proved is the number of servers proved to apply the record, on a
// Done rerun too (the agreed record is proved on every server, stored copies included). ByApplied and ByStored name
// those servers by how they were proved: by the record they apply or by the record they store (REQ-011).
type EndpointWritten struct {
	Token  string
	Done   bool
	Proved int

	ByApplied, ByStored []string
}

// PartialWriteError says the write was proved on only some of the servers: Took are the servers proved to apply the
// record, NotTook each other server with the reason, both by server name. URLs, when the caller knows them, maps a server
// name to its client URL, for the rows that name each server. No credential may follow it.
type PartialWriteError struct {
	Took    []string
	NotTook map[string]string
	URLs    map[string]string
	// KeptPrevious says every server the push went to answered OK, none applies the pushed record and every server that
	// has loaded the account still applies the record the write was built from: the key that signed is likely not the
	// operator key (REQ-011).
	KeptPrevious bool
	// KeptGeneration, with KeptPrevious, is the generation of the record those servers still apply; nil when it is not
	// known (Run sets it).
	KeptGeneration *uint64
}

func (e *PartialWriteError) Error() string {
	return fmt.Sprintf("written to %d of %d servers", len(e.Took), len(e.Took)+len(e.NotTook))
}

// WriteEndpoint writes the account record of an endpoint create, in the order of Run without a generation: build the
// record, check its size, check it locally, compare the record the servers apply now with the one it was built from
// (nothing is pushed when it moved, and the change is named), push it to every server, then prove it on every server
// (REQ-011). The token comes back from the push on, also with an error: the record may be on some servers. It returns a nil error only when every server is proved. A rerun (the record already carries the endpoint's key)
// pushes nothing but proves the agreed record on every server the same way, so that a server that has not loaded the
// account and stores an older record is not passed over. A partial result is a *PartialWriteError.
func WriteEndpoint(ctx context.Context, in WriteEndpointInput) (EndpointWritten, error) {
	return keepingRevocations(func() (EndpointWritten, error) { return writeEndpointOnce(ctx, in) })
}

// keepingRevocations runs write, and once more when it refused because a copy of the account record revokes a key that
// the record it built does not: the second build carries what the first read found (BaseReader.LostRevocation).
func keepingRevocations(write func() (EndpointWritten, error)) (EndpointWritten, error) {
	got, err := write()
	if lost := (*LostRevocationError)(nil); errors.As(err, &lost) {
		return write()
	}
	return got, err
}

func writeEndpointOnce(ctx context.Context, in WriteEndpointInput) (EndpointWritten, error) {
	tok, done, err := in.Issuer.AddEndpoint(ctx, in.Endpoint)
	// Checked also when AddEndpoint refused the record it read, so that the refusal names what differs.
	if base := in.Issuer.SignedFrom(); in.CheckBase != nil && (err == nil || base != "") {
		if cerr := in.CheckBase(base); cerr != nil {
			return EndpointWritten{}, cerr
		}
	}
	var over *listset.OverCapError
	if errors.As(err, &over) {
		ps := listset.CheckAccountSize(in.Owner, over.Bytes, over.Keys, over.Revocations, in.Limits)
		return EndpointWritten{}, &EndpointSizeError{Owner: in.Owner, Subject: in.Endpoint.Sender, Bytes: over.Bytes, Problems: ps}
	}
	if err != nil {
		return EndpointWritten{}, err
	}
	return writeAccount(ctx, writeAccountInput{
		Cluster: in.Cluster, Issuer: in.Issuer, Subject: in.Endpoint.Sender, Owner: in.Owner, Account: in.Account,
		Trust: in.Trust, Limits: in.Limits, Servers: in.Servers, BeforePush: in.BeforePush, BeforeCompare: in.BeforeCompare,
	}, tok, done)
}

// EndpointRemover builds the account record of an endpoint delete (policyserve.Issuer). It is also the BaseReader of
// the record it built from, and optionally a ChangeNamer.
type EndpointRemover interface {
	BaseReader
	// RemoveEndpoint returns the signed account record: the agreed one without the user's scoped key (the endpoint
	// sender's), everything else unchanged. done is true, with tok the agreed record's token, when the agreed record
	// already lacks that key: nothing is signed.
	RemoveEndpoint(ctx context.Context, sender, user string, at time.Time, committed []string, gone bool, kept []string) (tok string, done bool, err error)
}

// DeleteEndpointInput is what DeleteEndpoint needs: the fields of WriteEndpointInput, with the endpoint named by its
// Sender and User and the time At of the removal in place of a template.
type DeleteEndpointInput struct {
	Cluster Cluster
	Issuer  EndpointRemover
	// Sender and User are the endpoint's address and its user key; At is the time of the removal.
	Sender, User string
	At           time.Time
	// Committed are the endpoint's scoped keys that the record in force names: what is removed when the key store's key
	// is missing or is another one.
	Committed []string
	// Gone says the list set in force no longer has the endpoint: an earlier run of this delete replaced the record.
	Gone bool
	// Kept, with Gone, are the scoped keys under the endpoint's role that the record in force still holds.
	Kept []string
	// Owner and Account are the owner the account belongs to and the account's public key.
	Owner, Account string
	Trust          apply.Trust
	// Limits are the account JWT limits of the servers (listset.CheckSignedAccountWrite).
	Limits []listset.ServerLimits
	// Servers is the declared server count (0 none given).
	Servers int
	// CheckBase, BeforePush and BeforeCompare are as in WriteEndpointInput.
	CheckBase     func(base string) error
	BeforePush    func(tok string) error
	BeforeCompare func(ctx context.Context) error
}

// DeleteEndpoint writes the account record of an endpoint delete exactly as WriteEndpoint writes that of a create:
// size check, local check, compare with the record it was built from, push to every server, proof on every server. A
// rerun (the agreed record already lacks the key) pushes nothing and proves the agreed record on every server.
func DeleteEndpoint(ctx context.Context, in DeleteEndpointInput) (EndpointWritten, error) {
	return keepingRevocations(func() (EndpointWritten, error) { return deleteEndpointOnce(ctx, in) })
}

func deleteEndpointOnce(ctx context.Context, in DeleteEndpointInput) (EndpointWritten, error) {
	tok, done, err := in.Issuer.RemoveEndpoint(ctx, in.Sender, in.User, in.At, in.Committed, in.Gone, in.Kept)
	// Checked as in WriteEndpoint, also when RemoveEndpoint refused the record it read.
	if base := in.Issuer.SignedFrom(); in.CheckBase != nil && (err == nil || base != "") {
		if cerr := in.CheckBase(base); cerr != nil {
			return EndpointWritten{}, cerr
		}
	}
	if err != nil {
		return EndpointWritten{}, err
	}
	return writeAccount(ctx, writeAccountInput{
		Cluster: in.Cluster, Issuer: in.Issuer, Subject: in.Sender, Owner: in.Owner, Account: in.Account,
		Trust: in.Trust, Limits: in.Limits, Servers: in.Servers, BeforePush: in.BeforePush, BeforeCompare: in.BeforeCompare,
	}, tok, done)
}

// UserRevoker builds the account record that revokes user keys (policyserve.Issuer). It is also the BaseReader of
// the record it built from, and optionally a ChangeNamer.
type UserRevoker interface {
	BaseReader
	// RevokeUsers returns the signed account record that revokes the user keys users of the endpoint sender, everything
	// else unchanged. done is true, with tok the agreed record's token, when the agreed record already revokes them all
	// at or after at: nothing is signed. An older revocation (a migrated key carries one) is raised to at and pushed.
	// The endpoint must have its scoped key in the account, except with keysOnly.
	RevokeUsers(ctx context.Context, sender string, users []string, at time.Time, keysOnly bool) (tok string, done bool, err error)
}

// RevokeUsersInput is what RevokeEndpointUsers needs: the fields of DeleteEndpointInput, with a UserRevoker.
type RevokeUsersInput struct {
	Cluster Cluster
	Issuer  UserRevoker
	// Sender and Users are the endpoint's address and the user keys of it to revoke; At is the time of the revocation.
	Sender string
	Users  []string
	At     time.Time
	// KeysOnly is a write that no credential follows: the endpoint need not have a scoped key in the account.
	KeysOnly bool
	// Owner and Account are the owner the account belongs to and the account's public key.
	Owner, Account string
	Trust          apply.Trust
	// Limits are the account JWT limits of the servers (listset.CheckSignedAccountWrite).
	Limits []listset.ServerLimits
	// Servers is the declared server count (0 none given).
	Servers int
	// CheckBase, BeforePush and BeforeCompare are as in WriteEndpointInput.
	CheckBase     func(base string) error
	BeforePush    func(tok string) error
	BeforeCompare func(ctx context.Context) error
}

// RevokeEndpointUsers writes the account record that revokes user keys of an endpoint exactly as DeleteEndpoint writes
// that of a delete: size check, local check, compare with the record it was built from, push to every server, proof
// on every server. A rerun (the agreed record already revokes the keys) pushes nothing and proves the agreed record on
// every server.
func RevokeEndpointUsers(ctx context.Context, in RevokeUsersInput) (EndpointWritten, error) {
	return keepingRevocations(func() (EndpointWritten, error) { return revokeEndpointUsersOnce(ctx, in) })
}

func revokeEndpointUsersOnce(ctx context.Context, in RevokeUsersInput) (EndpointWritten, error) {
	tok, done, err := in.Issuer.RevokeUsers(ctx, in.Sender, in.Users, in.At, in.KeysOnly)
	// Checked as in WriteEndpoint, also when RevokeUsers refused the record it read.
	if base := in.Issuer.SignedFrom(); in.CheckBase != nil && (err == nil || base != "") {
		if cerr := in.CheckBase(base); cerr != nil {
			return EndpointWritten{}, cerr
		}
	}
	if err != nil {
		return EndpointWritten{}, err
	}
	return writeAccount(ctx, writeAccountInput{
		Cluster: in.Cluster, Issuer: in.Issuer, Subject: in.Sender, Owner: in.Owner, Account: in.Account,
		Trust: in.Trust, Limits: in.Limits, Servers: in.Servers, BeforePush: in.BeforePush, BeforeCompare: in.BeforeCompare,
	}, tok, done)
}

// writeAccountInput is what writeAccount needs, the part the create and the delete share.
type writeAccountInput struct {
	Cluster        Cluster
	Issuer         BaseReader
	Subject        string
	Owner, Account string
	Trust          apply.Trust
	Limits         []listset.ServerLimits
	Servers        int
	BeforePush     func(tok string) error
	BeforeCompare  func(ctx context.Context) error
}

// writeAccount runs what follows the signing of an endpoint create or delete (see WriteEndpoint).
func writeAccount(ctx context.Context, in writeAccountInput, tok string, done bool) (EndpointWritten, error) {
	if done {
		// A rerun: the servers that loaded the account agree on a record that carries the key. That is not the proof:
		// a server that has not loaded the account may still store the old record. The agreed token is proved on every
		// server, stored copies included, before a credential may follow.
		set, err := in.Cluster.Servers(ctx)
		if err != nil {
			return EndpointWritten{Token: tok, Done: true}, fmt.Errorf("server set: %w (nothing was pushed)", err)
		}
		if !set.Complete(in.Servers) {
			return EndpointWritten{Token: tok, Done: true}, fmt.Errorf("%s (nothing was pushed)", set.Why(in.Servers))
		}
		wp, err := ProveWrite(ctx, in.Cluster, in.Account, tok, set.Servers, in.Trust)
		if err != nil {
			return EndpointWritten{Token: tok, Done: true}, fmt.Errorf("the record could not be proved on every server: %w", err)
		}
		if !wp.All() {
			return EndpointWritten{Token: tok, Done: true}, partialOf(wp)
		}
		return EndpointWritten{Token: tok, Done: true, Proved: wp.Proved(),
			ByApplied: wp.ByApplied, ByStored: wp.ByStored}, nil
	}
	// The size is checked before anything decodes the token: the decoder refuses one over its own cap.
	keys, revs := accountCounts(tok)
	if ps := listset.CheckSignedAccountWrite(in.Owner, tok, keys, revs, in.Limits); len(ps) > 0 {
		return EndpointWritten{}, &EndpointSizeError{Owner: in.Owner, Subject: in.Subject, Bytes: len(tok), Problems: ps}
	}
	if in.BeforePush != nil {
		if err := in.BeforePush(tok); err != nil {
			return EndpointWritten{}, err
		}
	}
	if err := apply.CheckBeforePush(tok, in.Account, in.Trust); err != nil {
		return EndpointWritten{}, err
	}
	// Asking for the server set waits for replies, so it comes before the compare: nothing that waits is between the
	// compare and the push (REQ-014).
	set, err := in.Cluster.Servers(ctx)
	if err != nil {
		return EndpointWritten{}, fmt.Errorf("server set: %w (nothing was pushed)", err)
	}
	if !set.Complete(in.Servers) {
		return EndpointWritten{}, fmt.Errorf("%s (nothing was pushed)", set.Why(in.Servers))
	}
	if in.BeforeCompare != nil {
		if err := in.BeforeCompare(ctx); err != nil {
			return EndpointWritten{}, fmt.Errorf("%w (nothing was pushed)", err)
		}
	}
	from := in.Issuer.SignedFrom()
	now, lost, err := in.Issuer.ReadBeforePush(ctx, tok)
	if err != nil {
		return EndpointWritten{}, fmt.Errorf("read the account record again before the push: %w (nothing was pushed)", err)
	}
	if now != from {
		ids := RecordIDs(from, now)
		msg := fmt.Sprintf("the account record changed after the plan was made (built from %s, the servers apply %s now)", ids[0], ids[1])
		if cn, ok := in.Issuer.(ChangeNamer); ok {
			if parts, err := cn.Changes(ctx); err == nil && len(parts) > 0 {
				msg += ": " + strings.Join(parts, ", ") + " changed"
			}
		}
		return EndpointWritten{}, fmt.Errorf("%s: nothing was pushed; run again", msg)
	}
	if lost != "" {
		return EndpointWritten{}, &LostRevocationError{Key: lost}
	}
	acks, err := in.Cluster.Push(ctx, tok, set.Names)
	if err != nil {
		return EndpointWritten{Token: tok}, fmt.Errorf("push: %w", err)
	}
	judged := set.Servers
	if un := unlistedAcks(set, acks); len(un) > 0 {
		// A server that joined since took the push too: it is asked, and one that is gone again is not proved.
		now, err := in.Cluster.Servers(ctx)
		if err != nil {
			return EndpointWritten{Token: tok}, fmt.Errorf("the write could not be proved: server set: %w", err)
		}
		if !now.Complete(in.Servers) {
			return EndpointWritten{Token: tok}, fmt.Errorf("the write could not be proved: %s", now.Why(in.Servers))
		}
		judged = toProve(set.Servers, now.Servers, un)
	}
	wp, err := ProveWrite(ctx, in.Cluster, in.Account, tok, judged, in.Trust)
	if err != nil {
		return EndpointWritten{Token: tok}, fmt.Errorf("the write could not be proved: %w", err)
	}
	if wp.All() {
		return EndpointWritten{Token: tok, Proved: wp.Proved(), ByApplied: wp.ByApplied, ByStored: wp.ByStored}, nil
	}
	pe := partialOf(wp)
	pe.KeptPrevious = allOK(set, acks) && keptPrevious(wp, from)
	return EndpointWritten{Token: tok}, pe
}

// allOK reports whether every server of set answered the push with OK, no responder answered otherwise, and none
// outside set answered: a proof may not ask that one.
func allOK(set apply.ServerSet, acks []apply.ServerAck) bool {
	if len(unlistedAcks(set, acks)) > 0 {
		return false
	}
	ok := map[string]bool{}
	for _, a := range acks {
		if !a.OK() {
			return false
		}
		ok[a.ID] = true
	}
	return len(set.Servers) > 0 && !slices.ContainsFunc(set.Servers, func(r apply.ServerRef) bool { return !ok[r.ID] })
}

// keptPrevious reports whether the proof wp of a push shows that no server applied it: none applies the pushed record,
// at least one has loaded the account, every one that has applies exactly from, the record the push was built from, and
// every other one has not loaded it. An unidentified responder may apply the pushed record, so with one it shows
// nothing. It reads wp only, so the verdict is of one moment. The whole token is compared, never the jti (see
// BaseReader).
func keptPrevious(wp apply.WriteProof, from string) bool {
	if len(wp.ByApplied) > 0 || len(wp.AppliesOther) == 0 || wp.Unidentified > 0 {
		return false
	}
	for srv, why := range wp.NotProved {
		if tok, loaded := wp.AppliesOther[srv]; loaded {
			if tok != from {
				return false
			}
		} else if !strings.HasPrefix(why, "has not loaded the account") {
			return false
		}
	}
	return true
}

// accountCounts is the number of signing keys and revocation entries of the account record tok, read from its payload
// without the decoder's size cap. A token that cannot be read counts none: CheckBeforePush refuses it.
func accountCounts(tok string) (keys, revocations int) {
	var c struct {
		Nats struct {
			SigningKeys []json.RawMessage `json:"signing_keys"`
			Revocations map[string]int64  `json:"revocations"`
		} `json:"nats"`
	}
	if parts := strings.Split(tok, "."); len(parts) == 3 {
		if b, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil && json.Unmarshal(b, &c) == nil {
			return len(c.Nats.SigningKeys), len(c.Nats.Revocations)
		}
	}
	return 0, 0
}

// partialOf is the *PartialWriteError of a proof that is not complete.
func partialOf(wp apply.WriteProof) *PartialWriteError {
	took := append(slices.Clone(wp.ByApplied), wp.ByStored...)
	slices.Sort(took)
	notTook := map[string]string{}
	for srv, why := range wp.NotProved {
		notTook[srv] = why
	}
	if len(notTook) == 0 {
		notTook["servers"] = "no server was proved to apply the record"
	}
	return &PartialWriteError{Took: took, NotTook: notTook}
}
