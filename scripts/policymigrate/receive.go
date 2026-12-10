package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/config"
)

// Receive is the receiver check, run where the endpoint's creds file is. It replaces the creds file with the delivered
// credential, keeping the local seed, unless every check holds:
//
//  1. the delivered JWT has a valid signature;
//  2. it was issued for the account;
//  3. its name is the endpoint's address;
//  4. its public key is the public key of the seed in the local creds file;
//  5. it was issued later than the credential in the local creds file.
//
// A failed check replaces nothing and says which check failed.
type Receive struct {
	JWTFile   string
	CredsFile string
	Account   string
	Address   string
	Out       io.Writer
}

// checkError is a failed check: its number and words.
type checkError struct {
	n   int
	msg string
}

func (e *checkError) Error() string {
	return fmt.Sprintf("check %d of 5 failed: %s; nothing was changed", e.n, e.msg)
}

func (r Receive) Run() error {
	raw, err := os.ReadFile(r.JWTFile)
	if err != nil {
		return fmt.Errorf("read the delivered file: %w", err)
	}
	tok := strings.TrimSpace(string(raw))
	if strings.Contains(tok, "-----BEGIN") {
		if tok, err = jwt.ParseDecoratedJWT(raw); err != nil {
			return &checkError{1, "the delivered file holds no readable JWT"}
		}
	}
	uc, err := jwt.DecodeUserClaims(tok) // checks the signature against the issuer it names
	if err != nil {
		return &checkError{1, "the delivered credential's signature or form is not valid"}
	}
	vr := new(jwt.ValidationResults)
	uc.Validate(vr)
	if vr.IsBlocking(true) {
		return &checkError{1, "the delivered credential is not valid"}
	}
	if uc.IssuerAccount != r.Account {
		return &checkError{2, "the credential is for another account"}
	}
	if uc.Name != r.Address {
		return &checkError{3, "the credential is named for another endpoint"}
	}

	local, err := config.ReadCredsFile(r.CredsFile)
	if err != nil {
		return fmt.Errorf("read the local creds file: %w", err)
	}
	defer clear(local)
	kp, err := nkeys.ParseDecoratedNKey(local)
	if err != nil {
		return fmt.Errorf("the local creds file holds no usable seed")
	}
	defer kp.Wipe()
	pub, err := kp.PublicKey()
	if err != nil {
		return fmt.Errorf("the local creds file holds no usable seed")
	}
	if pub != uc.Subject {
		return &checkError{4, "the credential is for a different key than the seed in the local creds file"}
	}
	curTok, err := jwt.ParseDecoratedJWT(local)
	if err != nil {
		return fmt.Errorf("the local creds file holds no readable JWT")
	}
	cur, err := jwt.DecodeUserClaims(curTok)
	if err != nil {
		return fmt.Errorf("the local creds file's JWT does not decode")
	}
	if uc.IssuedAt <= cur.IssuedAt {
		return &checkError{5, fmt.Sprintf("the credential was issued at %d, not later than the current one at %d", uc.IssuedAt, cur.IssuedAt)}
	}

	seed, err := kp.Seed()
	if err != nil {
		return errors.New("the local creds file holds no usable seed")
	}
	defer clear(seed)
	out, err := jwt.FormatUserConfig(tok, seed)
	if err != nil {
		return errors.New("cannot format the new creds file")
	}
	defer clear(out)
	if err := writePrivate(r.CredsFile, out); err != nil {
		return fmt.Errorf("write the creds file: %w", err)
	}
	fmt.Fprintf(r.Out, "receive: %s replaced; same key, issued at %d (was %d)\n", r.CredsFile, uc.IssuedAt, cur.IssuedAt)
	fmt.Fprintf(r.Out, "A running mash serve keeps its connection and uses the new credential only at its\n")
	fmt.Fprintf(r.Out, "next connect: restart it before you run revoke.\n")
	return nil
}
