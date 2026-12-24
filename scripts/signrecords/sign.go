package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/keysource"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// signer signs directory entries whose key a trusted source confirms. The sources are the signed issue record, creds
// files, public keys the administrator gives and the credentials of connected sessions. What an entry itself says is
// only compared with them.
type signer struct {
	keysource.Sources
	adm   *admin.Admin
	given []keysource.Credential // -creds
	keys  map[string]string      // -key: address to public key
	full  map[string]bool        // keys whose signed issue record unsigned entries may have pushed out
	out   io.Writer

	recordAdmin func(context.Context) error // writes the issue record of the admin's own key, unless there is one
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

// sources is every key that a source names for addr. A source that was given and does not count stops the run; one that
// was found and does not count is a note.
func (s *signer) sources(addr sap.Address) (found []keysource.Source, notes []string, err error) {
	issued, err := s.IssueRecord(addr)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range s.given {
		if c.Claims.Name != addr.String() {
			continue
		}
		if err := s.Check(c, addr); err != nil {
			return nil, nil, stopf("", "%s does not count for %s: %v", c.From, addr, err)
		}
		found = append(found, keysource.Source{Key: c.Claims.Subject, From: c.From, At: c.Claims.IssuedAt})
	}
	if k := s.keys[addr.String()]; k != "" {
		// Nothing says then whether the key was renewed after it was cancelled, so the administrator's word counts.
		renewed := s.full[k] && s.Cancelled(k, ctl.RevokedForAll.Unix()) == nil
		if s.Cancelled(k, 0) != nil && !renewed {
			return nil, nil, stopf("If a newer credential has the same key, give its file with -creds instead.", "the key given for %s is cancelled: %s", addr, k)
		}
		found = append(found, keysource.Source{Key: k, From: "the key you gave"})
	}
	creds, notes := s.Credentials(addr)
	found = slices.Concat(issued, found, creds)
	return slices.DeleteFunc(found, func(f keysource.Source) bool { return f.Err != nil }), notes, nil
}

// agree is the one key the sources name, with the latest issue time; key is "" when there is none. Two keys stop the run.
func agree(addr sap.Address, found []keysource.Source) (key string, at int64, err error) {
	for _, f := range found {
		if f.Key != found[0].Key {
			return "", 0, stopf("One of them must be cancelled or left out. Nothing here says which one is right.",
				"two sources disagree about the key of %s; nothing was written for it:\n  %s\n    from %s\n  %s\n    from %s", addr, found[0].Key, found[0].From, f.Key, f.From)
		}
		key, at = f.Key, max(at, f.At)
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
// before anything is written. A damaged one is named and left as it is.
func (s *signer) signAll(ctx context.Context) error {
	entries, err := s.adm.StoredRecords(ctx)
	if err != nil {
		return err
	}
	var plan []planned
	var missing, noNames []string
	unnamed := false // one of them has no source
	known := map[string]bool{}
	signed := 0
	for _, e := range entries {
		addr, err := sap.AddressFromFlat(e.Key)
		if err != nil && !storedmsg.Name(e.Key) {
			noNames = append(noNames, config.Clean(e.Key))
			continue
		}
		if err != nil {
			missing = append(missing, fmt.Sprintf("%s: not the name of an endpoint\n  How to remove it: docs/operations.md, Signed records", config.Clean(e.Key)))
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
				if f.Key == e.Record.User {
					plan = append(plan, planned{addr, e, f.Key, f.At})
					break
				}
			}
			continue
		}
		repair := "To give it a new record, run it again with -address " + addr.String()
		if e.Err != nil { // whoever damages it does not hold up the others
			missing = append(missing, fmt.Sprintf("%s: its record is damaged\n  %s", addr, repair))
			continue
		}
		key, at, err := agree(addr, found)
		if err != nil {
			return err
		}
		switch {
		case key == "":
			line := fmt.Sprintf("%s: no source names its key", addr)
			for _, n := range notes {
				line += "\n  " + n
			}
			missing = append(missing, line)
			unnamed = true
			continue
		case e.Record.User != key:
			return stopf(repair, "the record of %s names another key than its credential; nothing was written:\n  %s\n    in the record\n  %s\n    from %s", addr, config.Clean(e.Record.User), key, found[0].From)
		case e.Record.Account != s.Account:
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
	if len(noNames) > 0 {
		s.say("Entries whose names no endpoint can have. They do no harm. Leave them: %s", strings.Join(noNames, ", "))
	}
	if len(missing) == 0 {
		return nil
	}
	s.say("")
	s.say("Not signed, so mash does not use it (%d):", len(missing))
	for _, m := range missing {
		s.say("  %s", m)
	}
	if unnamed {
		s.say("%s", howToName)
	}
	return errNotAll
}

// named is every address that -creds and -key name.
func (s *signer) named() []string {
	var out []string
	for _, c := range s.given {
		out = append(out, c.Claims.Name)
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
		Owner: addr.Owner, Group: addr.Group, Instance: addr.Instance, Agent: sap.AgentName, Account: s.Account, User: key,
		MailSubject: store.MailSubjectFor(addr), Created: s.Now.UTC().Format(time.RFC3339),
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
				if intact = e.Record.User == key && e.Record.Account == s.Account; intact {
					return s.record(ctx, addr, key, at)
				}
				if s.Cancelled(e.Record.User, 0) == nil {
					return stopf("One of them must be cancelled or left out. Nothing here says which one is right.",
						"the signed record of %s names another key; nothing was written:\n  %s\n    in the record\n  %s\n    from %s", addr, e.Record.User, key, found[0].From)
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
	s.say("Repaired %s: a new signed record with key\n  %s\n    from %s", addr, key, found[0].From)
	s.say("Its credentials stay as they are. Its note, role, host, labels, description and capabilities are empty now: set them again with mashctl endpoint set.")
	return nil
}
