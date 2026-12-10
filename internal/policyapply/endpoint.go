package policyapply

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
)

// EndpointAdder builds the account record of an endpoint create (policyserve.Issuer). It is also the BaseReader of
// the record it built from.
type EndpointAdder interface {
	BaseReader
	// AddEndpoint returns the signed account record: the agreed one with the endpoint's scoped key added, everything
	// else unchanged. done is true, with no token, when the agreed record already carries that key and template.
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

// PartialWriteError says the write was proved on only some of the servers: Took are the servers proved to apply the
// record, NotTook each other server with the reason. No credential may follow it.
type PartialWriteError struct {
	Took    []string
	NotTook map[string]string
}

func (e *PartialWriteError) Error() string {
	return fmt.Sprintf("written to %d of %d servers", len(e.Took), len(e.Took)+len(e.NotTook))
}

// WriteEndpoint writes the account record of an endpoint create, in the order of Run without a generation: build the
// record, check its size, check it locally, compare the record the servers apply now with the one it was built from
// (nothing is pushed when it moved, and the change is named), push it to every server, then prove it on every server
// (REQ-011). It returns nil only when every server is proved, or when the record already carries the endpoint's key
// and every server agrees on it (a rerun: the agreed record is the proof). A partial result is a *PartialWriteError.
func WriteEndpoint(ctx context.Context, in WriteEndpointInput) error {
	tok, done, err := in.Issuer.AddEndpoint(ctx, in.Endpoint)
	if err != nil {
		return err
	}
	if done {
		return nil
	}
	claims, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		return fmt.Errorf("the signed account record does not decode: %w", err)
	}
	if ps := listset.CheckSignedAccountWrite(in.Owner, tok, len(claims.SigningKeys), len(claims.Revocations), in.Limits); len(ps) > 0 {
		return &EndpointSizeError{Owner: in.Owner, Subject: in.Endpoint.Sender, Bytes: len(tok), Problems: ps}
	}
	if err := apply.CheckBeforePush(tok, in.Account, in.Trust); err != nil {
		return err
	}
	from := in.Issuer.SignedFrom()
	now, err := in.Issuer.AppliedNow(ctx)
	if err != nil {
		return fmt.Errorf("read the account record again before the push: %w (nothing was pushed)", err)
	}
	if now != from {
		msg := fmt.Sprintf("the account record changed after the plan was made (built from %s, the servers apply %s now)", apply.ShortJTI(from), apply.ShortJTI(now))
		if cn, ok := in.Issuer.(ChangeNamer); ok {
			if parts, err := cn.Changes(ctx); err == nil && len(parts) > 0 {
				msg += ": " + strings.Join(parts, ", ") + " changed"
			}
		}
		return fmt.Errorf("%s: nothing was pushed; run again", msg)
	}
	set, err := in.Cluster.Servers(ctx)
	if err != nil {
		return fmt.Errorf("server set: %w (nothing was pushed)", err)
	}
	if !set.Complete(in.Servers) {
		return fmt.Errorf("%s (nothing was pushed)", set.Why(in.Servers))
	}
	if _, err := in.Cluster.Push(ctx, tok, set.Names); err != nil {
		return fmt.Errorf("push: %w", err)
	}
	wp, err := ProveWrite(ctx, in.Cluster, in.Account, tok, set.Servers, in.Trust)
	if err != nil {
		return fmt.Errorf("the write could not be proved: %w", err)
	}
	if wp.All() {
		return nil
	}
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
