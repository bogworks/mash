package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// signer signs directory entries whose key a trusted source confirms. The sources are the signed issue record, creds
// files, public keys the administrator gives and the credentials of connected sessions. What an entry itself says is
// only compared with them.
type signer struct {
	adm      *admin.Admin
	account  string               // the account's public key
	held     map[string]bool      // the public keys mashctl signs credentials with
	canceled map[string]time.Time // the account's revocations
	dir      string               // the config directory, whose <address>.creds files are read
	given    []credential         // -creds
	keys     map[string]string    // -key: address to public key
	live     []credential         // of connected sessions
	now      time.Time
	out      io.Writer

	issued []store.Issued // the signed issue record

	recordAdmin func(context.Context) error // writes the issue record of the admin's own key, unless there is one
}

// credential is a user JWT and where it was found.
type credential struct {
	from   string
	claims *jwt.UserClaims
}

// source is a key that a trusted source names for an endpoint.
type source struct {
	key  string
	from string
	at   int64 // when the credential was issued; 0 when the source does not say
}

// stop ends the run: what is wrong and what to do.
type stop struct{ msg, next string }

func (s *stop) Error() string { return s.msg }

func stopf(next, format string, a ...any) error {
	return &stop{msg: fmt.Sprintf(format, a...), next: next}
}

// errNotAll: the run finished and an entry is still not signed. What is missing was printed.
var errNotAll = errors.New("not every record is signed")

func (s *signer) say(format string, a ...any) {
	fmt.Fprintln(s.out, cliframe.Fold(fmt.Sprintf(format, a...)))
}

// check says why c does not count for addr. Its signature was checked by its issuer key when it was decoded.
func (s *signer) check(c credential, addr sap.Address) error {
	uc := c.claims
	account := uc.IssuerAccount
	if account == "" {
		account = uc.Issuer
	}
	switch {
	case uc.Name != addr.String():
		return fmt.Errorf("it names %s, not %s", config.Clean(uc.Name), addr)
	case !nkeys.IsValidPublicUserKey(uc.Subject):
		return errors.New("it is of no user key")
	case account != s.account:
		return errors.New("it is of another account")
	case !s.held[uc.Issuer]:
		return errors.New("no key that mashctl holds signed it")
	case uc.Expires != 0 && uc.Expires <= s.now.Unix():
		return errors.New("it has expired")
	}
	return s.cancelled(uc.Subject, uc.IssuedAt)
}

// cancelled says why the key key, in a credential issued at iat (0: not known), is cancelled.
func (s *signer) cancelled(key string, iat int64) error {
	for _, k := range []string{key, jwt.All} {
		if at, ok := s.canceled[k]; ok && iat <= at.Unix() {
			return errors.New("it is cancelled")
		}
	}
	for _, r := range s.issued {
		if r.PublicKey == key && r.RevokedAt != "" {
			return errors.New("it is cancelled")
		}
	}
	return nil
}

// sources is every key that a source names for addr. A source that was given and does not count stops the run; one that
// was found and does not count is a note.
func (s *signer) sources(addr sap.Address) (found []source, notes []string, err error) {
	for _, r := range s.issued {
		if r.Kind != store.IssuedEndpoint || r.Address != addr.Flat() || r.EffectivePurpose() == store.PurposeProbe {
			continue
		}
		at, err := time.Parse(time.RFC3339, r.IssuedAt)
		if err != nil {
			return nil, nil, fmt.Errorf("the issue record of key %s: %w", r.PublicKey, err)
		}
		if s.cancelled(r.PublicKey, at.Unix()) == nil {
			found = append(found, source{r.PublicKey, "the issue record", at.Unix()})
		}
	}
	for _, c := range s.given {
		if c.claims.Name != addr.String() {
			continue
		}
		if err := s.check(c, addr); err != nil {
			return nil, nil, stopf("", "%s does not count for %s: %v", c.from, addr, err)
		}
		found = append(found, source{c.claims.Subject, c.from, c.claims.IssuedAt})
	}
	if k := s.keys[addr.String()]; k != "" {
		if s.cancelled(k, 0) != nil {
			return nil, nil, stopf("If a newer credential has the same key, give its file with -creds instead.", "the key given for %s is cancelled: %s", addr, k)
		}
		found = append(found, source{k, "the key you gave", 0})
	}
	for _, a := range config.InstalledEndpoints(s.dir) {
		if a != addr.String() {
			continue
		}
		c, err := readCreds(filepath.Join(s.dir, a+".creds"))
		if err == nil {
			err = s.check(c, addr)
		}
		if err != nil {
			notes = append(notes, fmt.Sprintf("not used: %s: %v", filepath.Join(s.dir, a+".creds"), err))
			continue
		}
		found = append(found, source{c.claims.Subject, c.from, c.claims.IssuedAt})
	}
	for _, c := range s.live {
		if c.claims.Name != addr.String() {
			continue
		}
		if err := s.check(c, addr); err != nil {
			if n := fmt.Sprintf("not used: %s: %v", c.from, err); !slices.Contains(notes, n) {
				notes = append(notes, n)
			}
			continue
		}
		found = append(found, source{c.claims.Subject, c.from, c.claims.IssuedAt})
	}
	return found, notes, nil
}

// agree is the one key the sources name, with the latest issue time; key is "" when there is none. Two keys stop the run.
func agree(addr sap.Address, found []source) (key string, at int64, err error) {
	for _, f := range found {
		if f.key != found[0].key {
			return "", 0, stopf("One of them must be cancelled or left out. Nothing here says which one is right.",
				"two sources disagree about the key of %s; nothing was written for it:\n  %s\n    from %s\n  %s\n    from %s", addr, found[0].key, found[0].from, f.key, f.from)
		}
		key, at = f.key, max(at, f.at)
	}
	return key, at, nil
}

// record writes a signed issue record for the confirmed key, unless there is one.
func (s *signer) record(ctx context.Context, addr sap.Address, key string, at int64) error {
	have, found, err := s.adm.IssuedByKey(ctx, key)
	if err != nil {
		return err
	}
	if found && have.Address == addr.Flat() && have.RevokedAt == "" && have.EffectivePurpose() != store.PurposeProbe {
		return nil
	}
	r := store.Issued{PublicKey: key, Address: addr.Flat(), Owner: addr.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue}
	if at > 0 {
		r.IssuedAt = time.Unix(at, 0).UTC().Format(time.RFC3339)
	}
	return s.adm.RecordIssuedChecked(ctx, r)
}

// planned is one entry that signAll will sign or whose key it will only record.
type planned struct {
	addr  sap.Address
	entry admin.StoredRecord
	key   string
	at    int64
}

const howToName = "Give its credentials with -creds FILE, or its public key with -key ADDRESS=KEY, or run this again while its session is connected."

// signAll signs every entry of the directory that a source confirms. It looks at all of them first: a mismatch stops it
// before anything is written.
func (s *signer) signAll(ctx context.Context) error {
	entries, err := s.adm.StoredRecords(ctx)
	if err != nil {
		return err
	}
	var plan []planned
	var missing []string
	known := map[string]bool{}
	signed := 0
	for _, e := range entries {
		addr, err := sap.AddressFromFlat(e.Key)
		if err != nil {
			missing = append(missing, fmt.Sprintf("%s: not the name of an endpoint", config.Clean(e.Key)))
			continue
		}
		known[addr.String()] = true
		found, notes, err := s.sources(addr)
		if err != nil {
			return err
		}
		if e.Signed && e.Err == nil {
			signed++
			for _, f := range found { // the entry is the administrator's own word; only its issue record may be missing
				if f.key == e.Record.User {
					plan = append(plan, planned{addr, e, f.key, f.at})
					break
				}
			}
			continue
		}
		key, at, err := agree(addr, found)
		if err != nil {
			return err
		}
		repair := "To give it a new record, run it again with -address " + addr.String()
		switch {
		case key == "":
			line := fmt.Sprintf("%s: no source names its key", addr)
			for _, n := range notes {
				line += "\n  " + n
			}
			missing = append(missing, line)
			continue
		case e.Err != nil:
			return stopf(repair, "the record of %s is damaged; nothing was written", addr)
		case e.Record.User != key:
			return stopf(repair, "the record of %s names another key than its credential; nothing was written:\n  %s\n    in the record\n  %s\n    from %s", addr, config.Clean(e.Record.User), key, found[0].from)
		case e.Record.Account != s.account:
			return stopf(repair, "the record of %s names another account; nothing was written", addr)
		}
		plan = append(plan, planned{addr, e, key, at})
	}
	for _, a := range s.named() {
		if !known[a] {
			return stopf("If it should have one, run it again with -address "+a, "%s has no record; nothing was written", config.Clean(a))
		}
	}

	if err := s.recordAdmin(ctx); err != nil {
		return err
	}
	wrote := 0
	for _, p := range plan {
		rec := p.entry.Record
		rec.Agent = sap.AgentName
		err := s.adm.WithNameLock(ctx, p.addr, func(ctx context.Context, l admin.NameLock) error {
			if p.entry.Signed { // only its issue record may be missing
				return s.record(ctx, p.addr, p.key, p.at)
			}
			if err := s.adm.SignableLocked(ctx, l, p.addr); err != nil {
				return err
			}
			if err := s.record(ctx, p.addr, p.key, p.at); err != nil {
				return err
			}
			return s.adm.SignRecordLocked(ctx, l, p.addr, rec, p.entry.Revision)
		})
		if err != nil {
			missing = append(missing, fmt.Sprintf("%s: %v", p.addr, err))
			continue
		}
		if p.entry.Signed {
			continue
		}
		wrote++
		s.say("signed %s", p.addr)
	}
	s.say("Signed %d now, %d signed before.", wrote, signed)
	if wrote > 0 {
		s.say("Notes, roles, hosts, labels, descriptions and capabilities were kept as they stood. Nothing confirms them: look at them with mashctl endpoint show.")
	}
	if len(missing) == 0 {
		return nil
	}
	s.say("")
	s.say("Not signed, so mash does not use it (%d):", len(missing))
	for _, m := range missing {
		s.say("  %s", m)
	}
	s.say("%s", howToName)
	return errNotAll
}

// named is every address that -creds and -key name.
func (s *signer) named() []string {
	var out []string
	for _, c := range s.given {
		out = append(out, c.claims.Name)
	}
	for a := range s.keys {
		out = append(out, a)
	}
	slices.Sort(out)
	return out
}

// repairTries is how often repair writes again when somebody else's write came first.
const repairTries = 20

// repair writes a new record for addr with the key its sources name. Nothing of the old one is kept unless it is signed.
func (s *signer) repair(ctx context.Context, addr sap.Address) error {
	for _, a := range s.named() {
		if a != addr.String() {
			return stopf("", "a source you gave is for %s, not %s; nothing was written", config.Clean(a), addr)
		}
	}
	found, notes, err := s.sources(addr)
	if err != nil {
		return err
	}
	key, at, err := agree(addr, found)
	if err != nil {
		return err
	}
	if key == "" {
		return stopf(howToName, "%s", strings.Join(append([]string{fmt.Sprintf("no source names the key of %s; nothing was written", addr)}, notes...), "\n  "))
	}
	fresh := store.Record{
		Owner: addr.Owner, Group: addr.Group, Instance: addr.Instance, Agent: sap.AgentName, Account: s.account, User: key,
		MailSubject: store.MailSubjectFor(addr), Created: s.now.UTC().Format(time.RFC3339),
	}
	intact := false
	err = s.adm.WithNameLock(ctx, addr, func(ctx context.Context, l admin.NameLock) error {
		if err := s.adm.SignableLocked(ctx, l, addr); err != nil {
			return fmt.Errorf("%w; nothing was written", err)
		}
		for range repairTries {
			e, err := s.adm.StoredRecord(ctx, addr.Flat())
			if err != nil {
				return err
			}
			if e.Signed && e.Err == nil {
				if intact = e.Record.User == key && e.Record.Account == s.account; intact {
					return s.record(ctx, addr, key, at)
				}
				if s.cancelled(e.Record.User, 0) == nil {
					return stopf("One of them must be cancelled or left out. Nothing here says which one is right.",
						"the signed record of %s names another key; nothing was written:\n  %s\n    in the record\n  %s\n    from %s", addr, e.Record.User, key, found[0].from)
				}
			}
			if err := s.record(ctx, addr, key, at); err != nil {
				return err
			}
			if err := s.adm.SignRecordLocked(ctx, l, addr, fresh, e.Revision); !errors.Is(err, admin.ErrRecordChanged) {
				return err
			}
		}
		return stopf("Run it again.", "the record of %s changes all the time", addr)
	})
	if err != nil {
		return err
	}
	if err := s.recordAdmin(ctx); err != nil {
		return err
	}
	if intact {
		s.say("The record of %s is signed and names the right key: nothing to repair.", addr)
		return nil
	}
	s.say("Repaired %s: a new signed record with key\n  %s\n    from %s", addr, key, found[0].from)
	s.say("Its credentials stay as they are. Its note, role, host, labels, description and capabilities are empty now: set them again with mashctl endpoint set.")
	return nil
}

// credsOf reads the credentials of connected sessions.
func credsOf(servers []apply.ConnzServer) []credential {
	var out []credential
	for _, sv := range servers {
		for _, c := range sv.Conns {
			if c.Claims != nil && c.Claims.Subject == c.Key {
				out = append(out, credential{"a connected session", c.Claims})
			}
		}
	}
	return out
}

// readCreds reads the creds file at path. The key in it must be its JWT's.
func readCreds(path string) (credential, error) {
	raw, err := config.ReadCredsFile(path)
	if err != nil {
		return credential{}, err
	}
	if _, err := sap.IdentityFromCredsAt(path, raw); err != nil {
		return credential{}, err
	}
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		return credential{}, errors.New("it holds no readable JWT")
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		return credential{}, errors.New("it holds no readable user JWT")
	}
	return credential{path, uc}, nil
}
