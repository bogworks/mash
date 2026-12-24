package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// resignedTag marks the issue record revision of a migrated credential. The credential itself carries no tag.
const resignedTag = store.IssuedTagResigned

// maxWait is the longest the script waits for the clock to pass the floor of a new credential. A floor further in the
// future than this means the issue record or a revocation is dated ahead of the clock, which is refused, not waited out.
const maxWait = 2 * time.Minute

// keyLockWait is how long the keys step waits for the key-store lock, as long as a revocation waits for it.
const keyLockWait = 5 * time.Second

// Issues is the issue record (internal/admin.Admin).
type Issues interface {
	Issued(ctx context.Context) ([]store.Issued, bool, error)
	IssuedHistoryByKey(ctx context.Context, publicKey string) (admin.IssuedTimes, bool, error)
	RecordIssuedChecked(ctx context.Context, r store.Issued) error
}

// Keys is the key store (internal/ctlkeys.Authority).
type Keys interface {
	EndpointKey(sender string, create bool) (nkeys.KeyPair, error)
	EndpointPublics() (map[string]string, error)
	// WriteAccount runs a write of the account JWT under the key-store lock.
	WriteAccount(wait time.Duration, write func() error) error
}

// Signer signs a user JWT with the scoped key of one endpoint (policyserve.EndpointSigner).
type Signer interface {
	SignUser(sender string, uc *jwt.UserClaims) (string, error)
}

// Account reads and writes the account JWT on every server.
type Account interface {
	// Limits are the size limits of every server.
	Limits(ctx context.Context) ([]listset.ServerLimits, error)
	// Claims are the distinct account records the servers hold now. It is an error unless every server answered.
	Claims(ctx context.Context) ([]*jwt.AccountClaims, error)
	// Tokens are the signed tokens of those records, in the order of Claims. Records are compared by these before a
	// push: two records signed in the same second share a claims ID.
	Tokens(ctx context.Context) ([]string, error)
	// Sign builds the account JWT of c from the record the servers hold, keeping every key that is not this owner's.
	// base is the signed token of the record it was built from.
	Sign(ctx context.Context, c *listset.Compiled) (token, base string, err error)
	// Write checks the token locally, pushes it to every server and proves it on every server. It is an error
	// unless all are proved. It is errRecordChanged, with nothing pushed, when a server holds a record that is
	// neither base nor token right before the push.
	Write(ctx context.Context, base, token string) error
}

// errRecordChanged: a server holds another account record than the one the new one was signed from.
var errRecordChanged = errors.New("the account record changed after the new one was signed")

// Conns lists the connections of the account on every server.
type Conns interface {
	Connz(ctx context.Context) ([]apply.ConnzServer, error)
}

// Revoker revokes user keys, each at its own time, on every server, and returns only when every server has it.
type Revoker interface {
	RevokeAt(ctx context.Context, at map[string]time.Time) error
}

// Clock gives the time and waits.
type Clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }
func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Migration is one run of the migration for one owner. State is the directory that holds the new credentials between
// the steps (one <address>.jwt file each; a credential carries no secret).
type Migration struct {
	Owner   string
	Account string
	State   string

	Issues  Issues
	Keys    Keys
	Signer  Signer
	Acct    Account
	Policy  PolicyState // nil: no policy
	Conns   Conns
	Revoker Revoker
	Clock   Clock

	Out io.Writer
}

// refusal is an error that is printed as the script's answer: what is wrong, whether anything was changed, and a
// typeable next step.
type refusal struct {
	msg, next string
	changed   bool
}

func (r *refusal) Error() string { return r.msg }

func refuse(next, format string, a ...any) *refusal {
	return &refusal{msg: wrapLines(fmt.Sprintf(format, a...)), next: next}
}

// wrapLines breaks each line of s that is over 79 columns, keeping its indent.
func wrapLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if len(l) <= 79 {
			continue
		}
		ind := l[:len(l)-len(strings.TrimLeft(l, " "))]
		lines[i] = wrap(ind, l[len(ind):], ind+"  ")
	}
	return strings.Join(lines, "\n")
}

// endpoint is one endpoint of the issue record that the migration covers.
type endpoint struct {
	Addr   sap.Address
	Sender string // owner.group.name, the role of its scoped key
	Key    string // its user public key
	Rec    store.Issued
}

func (m *Migration) endpoints(ctx context.Context) ([]endpoint, error) {
	recs, present, err := m.Issues.Issued(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the issue record: %w", err)
	}
	var out []endpoint
	seen := map[string]string{}
	for _, r := range recs {
		if r.Owner != m.Owner || r.Kind != store.IssuedEndpoint || r.RevokedAt != "" || r.EffectivePurpose() == store.PurposeProbe {
			continue
		}
		a, err := sap.AddressFromFlat(r.Address)
		if err != nil || a.Owner != m.Owner {
			return nil, refuse("", "the issue record holds an endpoint of owner %s named %q, which is not an address; nothing was changed", m.Owner, r.Address)
		}
		if other, dup := seen[a.String()]; dup {
			return nil, refuse("", "two live keys are recorded for %s (%.8s... and %.8s...); retire one first; nothing was changed", a, other, r.PublicKey)
		}
		seen[a.String()] = r.PublicKey
		out = append(out, endpoint{Addr: a, Sender: a.String(), Key: r.PublicKey, Rec: r})
	}
	if len(out) == 0 {
		why := "holds no endpoint of owner " + m.Owner
		if !present {
			why = "does not exist"
		}
		return nil, refuse("", "the issue record %s; there is nothing to migrate; nothing was changed", why)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Sender < out[j].Sender })
	return out, nil
}

// compile is step 1's template: exactly the 0.5.x permission set of each endpoint, so no reach changes.
func (m *Migration) compile(eps []endpoint) (*listset.Compiled, error) {
	c := &listset.Compiled{Owner: m.Owner}
	for _, e := range eps {
		p := admin.Permissions(e.Addr)
		if p == nil {
			return nil, fmt.Errorf("no permission set can be built for %s", e.Sender)
		}
		c.Endpoints = append(c.Endpoints, listset.EndpointTemplate{Sender: e.Sender, Name: e.Addr.Instance, Permissions: *p})
	}
	return c, nil
}

func sortedCopy(s jwt.StringList) []string {
	o := slices.Clone([]string(s))
	sort.Strings(o)
	return o
}

func permsEqual(a, b jwt.Permissions) bool {
	return slices.Equal(sortedCopy(a.Pub.Allow), sortedCopy(b.Pub.Allow)) &&
		slices.Equal(sortedCopy(a.Pub.Deny), sortedCopy(b.Pub.Deny)) &&
		slices.Equal(sortedCopy(a.Sub.Allow), sortedCopy(b.Sub.Allow)) &&
		slices.Equal(sortedCopy(a.Sub.Deny), sortedCopy(b.Sub.Deny)) &&
		a.Resp == nil && b.Resp == nil
}

// keyInPlace reports whether every record holds the scoped key pub with role sender and exactly want as its template.
func keyInPlace(claims []*jwt.AccountClaims, pub, sender string, want jwt.Permissions) bool {
	if len(claims) == 0 {
		return false
	}
	for _, ac := range claims {
		sc, ok := ac.SigningKeys.GetScope(pub)
		us, isUser := sc.(*jwt.UserScope)
		if !ok || !isUser || us.Role != sender || !permsEqual(us.Template.Permissions, want) {
			return false
		}
	}
	return true
}

// revokedAt is the latest revocation time of user key k in any record (0 when none).
func revokedAt(claims []*jwt.AccountClaims, k string) int64 {
	var t int64
	for _, ac := range claims {
		t = max(t, ac.Revocations[k])
	}
	return t
}

// revokedOn reports whether every record revokes k at or after at.
func revokedOn(claims []*jwt.AccountClaims, k string, at int64) bool {
	if len(claims) == 0 || at <= 0 {
		return false
	}
	for _, ac := range claims {
		if ac.Revocations[k] < at {
			return false
		}
	}
	return true
}

func (m *Migration) printf(format string, a ...any) { fmt.Fprintf(m.Out, format, a...) }

// stateFile is where the credential of e is kept between the steps.
func (m *Migration) stateFile(e endpoint) string { return filepath.Join(m.State, e.Sender+".jwt") }

// stored returns the migrated credential of e: its issue record revision carries the marker, its file in the state
// directory decodes, is for e's key and has the issue time the record gives.
func (m *Migration) stored(e endpoint) (tok string, iat int64, ok bool) {
	if !slices.Contains(e.Rec.Tags, resignedTag) {
		return "", 0, false
	}
	b, err := os.ReadFile(m.stateFile(e))
	if err != nil {
		return "", 0, false
	}
	tok = strings.TrimSpace(string(b))
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil || uc.Subject != e.Key {
		return "", 0, false
	}
	at, err := time.Parse(time.RFC3339, e.Rec.IssuedAt)
	if err != nil || at.Unix() != uc.IssuedAt {
		return "", 0, false
	}
	return tok, uc.IssuedAt, true
}

// limitOf is the smallest account JWT limit of the servers, the fixed cap at most.
func limitOf(limits []listset.ServerLimits) int {
	l := listset.DefaultMaxAccountJWT
	for _, s := range limits {
		if s.MaxAccountJWT > 0 && s.MaxAccountJWT < l {
			l = s.MaxAccountJWT
		}
	}
	return l
}

func problems(ps []listset.Problem) string {
	var b strings.Builder
	for _, p := range ps {
		b.WriteString(wrap("  "+p.Entry+": ", p.Reason, "    ") + "\n")
	}
	return b.String()
}

// withRevocations is token with a revocation entry for each key added and signed by a throwaway key: the account JWT
// as step 4 will leave it, which is what step 1 must fit.
func withRevocations(token string, keys []string) (string, error) {
	ac, err := jwt.DecodeAccountClaims(token)
	if err != nil {
		return "", err
	}
	for _, k := range keys {
		ac.Revoke(k)
	}
	kp, err := nkeys.CreateOperator()
	if err != nil {
		return "", err
	}
	defer kp.Wipe()
	return listset.SignAccount(ac, kp)
}

// StepKeys is step 1: one scoped key per endpoint, each with its 0.5.x permission set as its template, in one account
// write that is proved on every server. The size is checked first with room for the revocations of step 4.
func (m *Migration) StepKeys(ctx context.Context) error {
	return m.Keys.WriteAccount(keyLockWait, func() error { return m.stepKeys(ctx) })
}

// stepKeys is StepKeys under the key-store lock. The endpoints are read under it too: a delete or reissue that held the
// lock before this run is then in the list that is signed.
func (m *Migration) stepKeys(ctx context.Context) error {
	// Step 1 rebuilds every key of the owner with its 0.5.x permissions, which would widen a policy.
	if _, no := m.policy(ctx, nothingChanged); no != nil {
		return no
	}
	eps, err := m.endpoints(ctx)
	if err != nil {
		return err
	}
	c, err := m.compile(eps)
	if err != nil {
		return err
	}
	claims, err := m.Acct.Claims(ctx)
	if err != nil {
		return fmt.Errorf("read the account record: %w", err)
	}
	pubs, err := m.Keys.EndpointPublics()
	if err != nil {
		return fmt.Errorf("read the endpoint keys: %w", err)
	}
	all := true
	for i, e := range eps {
		if !keyInPlace(claims, pubs[e.Sender], e.Sender, c.Endpoints[i].Permissions) {
			all = false
		}
	}
	if all {
		m.printf("keys: all %d endpoints already have their key (%d servers)\n", len(eps), len(claims))
		m.printf("Next: policymigrate credentials\n")
		return nil
	}

	limits, err := m.Acct.Limits(ctx)
	if err != nil {
		return fmt.Errorf("read the server limits: %w", err)
	}
	// Step 4 revokes one key per endpoint; revocations the account already carries for other keys stay.
	other := 0
	if len(claims) > 0 {
		for k := range claims[0].Revocations {
			if !slices.ContainsFunc(eps, func(e endpoint) bool { return e.Key == k }) {
				other++
			}
		}
	}
	revs := len(eps) + other
	tooBig := func(ps []listset.Problem) *refusal {
		return refuse("delete the endpoints you no longer use (mashctl endpoint delete <name>), then run: policymigrate keys",
			"account %s does not fit with room for the %d revocations of step 4 "+
				"(limit %d bytes):\n%sIt never drops, merges or shortens an entry; nothing was changed.",
			m.Owner, revs, limitOf(limits), problems(ps))
	}
	if ps := listset.SizeCheck(c, revs, limits); len(ps) > 0 {
		return tooBig(ps)
	}

	for _, e := range eps {
		kp, err := m.Keys.EndpointKey(e.Sender, true)
		if err != nil {
			return fmt.Errorf("endpoint key of %s: %w", e.Sender, err)
		}
		kp.Wipe()
	}
	held, err := m.Acct.Tokens(ctx)
	if err != nil {
		return fmt.Errorf("read the account record: %w", err)
	}
	base, token := m.resumeKeys(eps, pubs, c, held)
	resumed := token != ""
	if !resumed {
		token, base, err = m.Acct.Sign(ctx, c)
		if over := (*listset.OverCapError)(nil); errors.As(err, &over) {
			// the record that did not sign has none of step 4's revocations yet
			return tooBig(listset.CheckAccountSize(m.Owner, over.Bytes, len(eps), over.Revocations, limits))
		}
		if err != nil {
			return fmt.Errorf("sign the account record: %w", err)
		}
	}
	ukeys := make([]string, len(eps))
	for i, e := range eps {
		ukeys[i] = e.Key
	}
	final, err := withRevocations(token, ukeys)
	if over := (*listset.OverCapError)(nil); errors.As(err, &over) {
		return tooBig(listset.CheckAccountSize(m.Owner, over.Bytes, len(eps), revs, limits))
	}
	if err != nil {
		return fmt.Errorf("measure the account record: %w", err)
	}
	if ps := listset.CheckSignedAccountWrite(m.Owner, final, len(eps), revs, limits); len(ps) > 0 {
		return tooBig(ps)
	}
	// Read the policy again: there is no ledger lock, and the record this write is built on was read after the first
	// check. Apply records its generation as pending before its first push, so a record that it narrowed cannot have
	// been read without this check seeing the generation.
	if _, no := m.policy(ctx, "the account is unchanged, but endpoint keys may have been made in the key store"); no != nil {
		return no
	}
	// The signed record is kept before it is pushed, so a retry after a partial write pushes this same record.
	// A resumed run keeps the file as it is: it already holds the base record, which held[0] may no longer be.
	if !resumed {
		if err := os.MkdirAll(m.State, 0o700); err != nil {
			return err
		}
		if err := writePrivate(m.keysPath(), []byte(base+"\n"+token+"\n")); err != nil {
			return fmt.Errorf("keep the signed account record: %w", err)
		}
	}
	if err := m.Acct.Write(ctx, base, token); err != nil {
		if errors.Is(err, errRecordChanged) {
			return refuse("policymigrate keys", "%v; nothing was pushed", err)
		}
		r := refuse("policymigrate keys", "the account write was not proved on every server: %v\nRun the same command again to finish it.", err)
		r.changed = true
		return r
	}
	os.Remove(m.keysPath())
	m.printf("keys: %d endpoints, one key each, written and proved on every server\n", len(eps))
	m.printf("keys: account record %d of %d bytes with the %d revocations of step 4 counted\n", len(final), limitOf(limits), revs)
	m.printf("Next: policymigrate credentials\n")
	return nil
}

func (m *Migration) keysPath() string { return filepath.Join(m.State, "keys-target.jwt") }

// resumeKeys returns the signed record kept by an earlier partial run of step 1 when the servers hold only the base
// record and that record (some server has each), or "" when there is nothing to resume. A split that is anything else
// returns "", and Sign refuses it. base is the record the kept one was signed from.
func (m *Migration) resumeKeys(eps []endpoint, pubs map[string]string, c *listset.Compiled, held []string) (base, token string) {
	b, err := os.ReadFile(m.keysPath())
	if err != nil {
		return "", ""
	}
	base, token, _ = strings.Cut(strings.TrimSpace(string(b)), "\n")
	tc, err := jwt.DecodeAccountClaims(token)
	if err != nil || tc.Subject != m.Account {
		return "", ""
	}
	inPlace := func(ac *jwt.AccountClaims) bool {
		for i, e := range eps {
			if !keyInPlace([]*jwt.AccountClaims{ac}, pubs[e.Sender], e.Sender, c.Endpoints[i].Permissions) {
				return false
			}
		}
		return true
	}
	if !inPlace(tc) {
		return "", ""
	}
	for _, t := range held {
		if t != token && t != base {
			return "", ""
		}
	}
	return base, token
}

func (m *Migration) requireKeys(ctx context.Context, eps []endpoint) (map[string]string, []*jwt.AccountClaims, error) {
	c, err := m.compile(eps)
	if err != nil {
		return nil, nil, err
	}
	claims, err := m.Acct.Claims(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read the account record: %w", err)
	}
	pubs, err := m.Keys.EndpointPublics()
	if err != nil {
		return nil, nil, fmt.Errorf("read the endpoint keys: %w", err)
	}
	var missing []string
	var without []endpoint
	for i, e := range eps {
		if !keyInPlace(claims, pubs[e.Sender], e.Sender, c.Endpoints[i].Permissions) {
			missing = append(missing, e.Sender)
			without = append(without, e)
		}
	}
	if len(missing) > 0 {
		if gen, no := m.policy(ctx, nothingChanged); gen > 0 {
			return nil, nil, m.credentialsUnderPolicy(gen, without, pubs, claims)
		} else if no != nil {
			return nil, nil, no // pending, or unreadable
		}
		return nil, nil, refuse("policymigrate keys", "step 1 is not done on every server for: %s; nothing was changed", strings.Join(missing, ", "))
	}
	return pubs, claims, nil
}

// StepCredentials is step 2: for each endpoint without one, a new credential for the same public key, name only,
// signed by the endpoint's own scoped key and issued strictly later than its current credential and any revocation of
// its key. It is recorded in the issue record before it is written down.
func (m *Migration) StepCredentials(ctx context.Context) error {
	eps, err := m.endpoints(ctx)
	if err != nil {
		return err
	}
	pubs, claims, err := m.requireKeys(ctx, eps)
	if err != nil {
		return err
	}
	type job struct {
		e     endpoint
		floor int64
	}
	var jobs []job
	for _, e := range eps {
		if _, _, ok := m.stored(e); ok {
			continue
		}
		t, found, err := m.Issues.IssuedHistoryByKey(ctx, e.Key)
		if err != nil {
			return fmt.Errorf("read the issue history of %s: %w", e.Sender, err)
		}
		if !found {
			return refuse("", "%s has no issue history; nothing was changed", e.Sender)
		}
		if t.PushedOut && !t.Covered {
			return refuse("", "the issue record of %s holds entries the administrator did not sign, and older ones may be gone, so a new "+
				"credential could not be shown to be later than every old one; give the endpoint a new key with mashctl endpoint reissue; nothing was changed", e.Sender)
		}
		if t.Truncated && !t.Covered {
			return refuse("", "the issue history of %s is at its cap and no entry in it carries the newest issue time, so a new "+
				"credential could not be shown to be later than every old one; nothing was changed", e.Sender)
		}
		if t.NextUnprovable {
			return refuse("", "the issue record of %s has no room for another entry: its bucket has no history marker, so with "+
				"one more entry mashctl could not show that the history is complete, and could not cancel a credential of its key; "+
				"nothing was changed", e.Sender)
		}
		// As endpoint renew: such a revocation cancels every credential recorded for the key, and a new one would undo it.
		revoked := revokedAt(claims, e.Key)
		if revoked > 0 && revoked >= t.Max.Unix() {
			return refuse("", "the key of %s has a revocation dated %s, at or after its newest recorded credential, so the key was revoked; "+
				"give the endpoint a new key with mashctl endpoint reissue; nothing was changed", e.Sender, time.Unix(revoked, 0).UTC().Format(time.RFC3339))
		}
		floor := max(t.Max.Unix(), revoked)
		if floor-m.Clock.Now().Unix() > int64(maxWait/time.Second) {
			return refuse("", "%s has an issue or revocation time more than %s ahead of this clock; check the clock; nothing was changed", e.Sender, maxWait)
		}
		jobs = append(jobs, job{e, floor})
	}
	if len(jobs) > 0 {
		if err := os.MkdirAll(m.State, 0o700); err != nil {
			return fmt.Errorf("state directory: %w", err)
		}
	}
	done := map[string]int64{}
	for _, j := range jobs {
		for m.Clock.Now().Unix() <= j.floor {
			if err := m.Clock.Sleep(ctx, 50*time.Millisecond); err != nil {
				return err
			}
		}
		uc := jwt.NewUserClaims(j.e.Key)
		uc.SetScoped(true)
		uc.Name = j.e.Addr.String()
		uc.IssuerAccount = m.Account
		tok, err := m.Signer.SignUser(j.e.Sender, uc)
		if err != nil {
			return fmt.Errorf("sign the credential of %s: %w", j.e.Sender, err)
		}
		got, err := jwt.DecodeUserClaims(tok)
		if err != nil {
			return fmt.Errorf("the credential of %s does not decode: %w", j.e.Sender, err)
		}
		if got.Subject != j.e.Key || got.Issuer != pubs[j.e.Sender] || got.IssuerAccount != m.Account {
			return fmt.Errorf("the credential of %s names the wrong key or issuer", j.e.Sender)
		}
		if got.IssuedAt <= j.floor {
			return fmt.Errorf("the credential of %s was issued at %d, not later than %d; check the clock; it was not recorded", j.e.Sender, got.IssuedAt, j.floor)
		}
		rec := store.Issued{
			PublicKey: j.e.Key, Address: j.e.Rec.Address, Owner: m.Owner, Kind: store.IssuedEndpoint,
			Tags: []string{resignedTag}, IssuedAt: time.Unix(got.IssuedAt, 0).UTC().Format(time.RFC3339), Purpose: store.PurposeIssue,
		}
		if err := m.Issues.RecordIssuedChecked(ctx, rec); err != nil {
			return fmt.Errorf("record the credential of %s: %w", j.e.Sender, err)
		}
		if err := writePrivate(m.stateFile(j.e), []byte(tok+"\n")); err != nil {
			return fmt.Errorf("keep the credential of %s: %w", j.e.Sender, err)
		}
		done[j.e.Sender] = got.IssuedAt
	}
	for _, e := range eps {
		if iat, ok := done[e.Sender]; ok {
			m.printf("%-28s issued, iat %d\n", e.Sender, iat)
		} else {
			_, iat, _ := m.stored(e)
			m.printf("%-28s already issued, iat %d\n", e.Sender, iat)
		}
	}
	m.printf("credentials: %d new, %d already there\n", len(done), len(eps)-len(done))
	m.printf("Next: policymigrate deliver -out <dir>\n")
	return nil
}

// writePrivate writes data to path with mode 0600, replacing a file there.
func writePrivate(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// StepDeliver is step 3 for either route: one <address>.jwt file per endpoint in dir (mode 0700; files 0600). A file
// already there is written over, with a warning. No credential is printed.
func (m *Migration) StepDeliver(ctx context.Context, dir string) error {
	eps, err := m.endpoints(ctx)
	if err != nil {
		return err
	}
	toks := map[string]string{}
	var missing []string
	for _, e := range eps {
		tok, _, ok := m.stored(e)
		if !ok {
			missing = append(missing, e.Sender)
			continue
		}
		toks[e.Sender] = tok
	}
	if len(missing) > 0 {
		return refuse("policymigrate credentials", "no new credential yet for: %s; nothing was changed", strings.Join(missing, ", "))
	}
	if dir == "" {
		return refuse("policymigrate deliver -out <dir>", "no output directory is named; nothing was changed")
	}
	fi, err := os.Stat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("output directory: %w", err)
		}
	case err != nil:
		return fmt.Errorf("output directory: %w", err)
	case !fi.IsDir():
		return refuse("policymigrate deliver -out <dir>", "%s is not a directory; nothing was changed", dir)
	case fi.Mode().Perm()&0o077 != 0:
		return refuse("policymigrate deliver -out <dir>", "%s can be read by other users (mode %o); name a private directory or run chmod 700 on it; nothing was changed", dir, fi.Mode().Perm())
	}
	for _, e := range eps {
		path := filepath.Join(dir, e.Sender+".jwt")
		if _, err := os.Lstat(path); err == nil {
			m.printf("warning: %s already existed and was written over\n", path)
		}
		if err := writePrivate(path, []byte(toks[e.Sender]+"\n")); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
	}
	m.printf("deliver: %d files in %s (no secret key in them)\n", len(eps), dir)
	m.printf("Next: take each file to its endpoint's host and run there:\n")
	m.printf("  policymigrate receive -jwt <file> -creds <its creds file> \\\n")
	m.printf("    -account %s -address <owner.group.name>\n", m.Account)
	return nil
}

// seen reports, per user key, whether a server shows it connected with the new credential: the key, the issuer (its
// scoped key) and the issue time all match. A server that answers Incomplete counts as not answered.
func (m *Migration) seen(ctx context.Context, eps []endpoint, pubs map[string]string) (map[string]bool, int, error) {
	servers, err := m.Conns.Connz(ctx)
	if err != nil {
		return nil, 0, err
	}
	answered := 0
	out := map[string]bool{}
	for _, s := range servers {
		if s.Incomplete != "" {
			continue
		}
		answered++
		for _, c := range s.Conns {
			for _, e := range eps {
				_, iat, ok := m.stored(e)
				if ok && c.Key == e.Key && c.IssuerKey == pubs[e.Sender] && c.IssuedAt == iat {
					out[e.Key] = true
				}
			}
		}
	}
	return out, answered, nil
}

// StepRevoke is step 4: each proved key is revoked one second before its new credential's issue time. An endpoint not
// seen on its new credential is revoked only when named in unproved.
func (m *Migration) StepRevoke(ctx context.Context, unproved []string) error {
	eps, err := m.endpoints(ctx)
	if err != nil {
		return err
	}
	pubs, err := m.Keys.EndpointPublics()
	if err != nil {
		return fmt.Errorf("read the endpoint keys: %w", err)
	}
	byAddr := map[string]endpoint{}
	iats := map[string]int64{}
	for _, e := range eps {
		byAddr[e.Sender] = e
		if _, iat, ok := m.stored(e); ok {
			iats[e.Sender] = iat
		}
	}
	if len(iats) == 0 {
		return refuse("policymigrate credentials", "no endpoint has a new credential yet; nothing was changed")
	}
	named := map[string]bool{}
	for _, u := range unproved {
		e, ok := byAddr[u]
		switch {
		case !ok:
			return refuse("policymigrate status", "-revoke-unproved names %s, which is not an endpoint of owner %s; nothing was changed", u, m.Owner)
		case iats[u] == 0:
			return refuse("policymigrate credentials", "-revoke-unproved names %s, which has no new credential and would never connect again; nothing was changed", e.Sender)
		}
		named[u] = true
	}
	seen, answered, err := m.seen(ctx, eps, pubs)
	if err != nil {
		return fmt.Errorf("list the connections: %w", err)
	}
	held, err := m.Acct.Claims(ctx)
	if err != nil {
		return fmt.Errorf("read the account record: %w", err)
	}
	at := map[string]time.Time{}
	var proved, cutoff, left, gone []string
	for _, e := range eps {
		switch {
		case iats[e.Sender] > 0 && seen[e.Key]:
			proved = append(proved, e.Sender)
			at[e.Key] = time.Unix(iats[e.Sender]-1, 0).UTC()
		case named[e.Sender]:
			cutoff = append(cutoff, e.Sender)
			at[e.Key] = time.Unix(iats[e.Sender]-1, 0).UTC()
		case iats[e.Sender] > 0 && revokedOn(held, e.Key, iats[e.Sender]-1):
			gone = append(gone, e.Sender) // revoked by an earlier run: nothing left to do for it
		default:
			left = append(left, e.Sender)
		}
	}
	m.printf("revoke: %d servers answered the connection list\n", answered)
	for _, a := range proved {
		m.printf("  %-28s proved (connected on its new credential)\n", a)
	}
	for _, a := range cutoff {
		m.printf("  %-28s CUTOFF, revoked because you named it\n", a)
	}
	for _, a := range gone {
		m.printf("  %-28s already revoked, not yet seen on its new credential\n", a)
	}
	for _, a := range left {
		m.printf("  %-28s not proved: a cutoff, left as it is\n", a)
	}
	if len(left) > 0 {
		m.printf("A running mash serve uses its new credential only at its next connect: restart the\n")
		m.printf("serve of each endpoint not proved, then run revoke again.\n")
	}
	if len(at) > 0 {
		m.printf("A key revoked before its new credential arrived cannot connect until it does.\n")
		if err := m.Revoker.RevokeAt(ctx, at); err != nil {
			var later *apply.LaterRevocationError
			if errors.As(err, &later) {
				// Nothing was pushed, and every rerun is refused the same way (#2691).
				for _, e := range eps {
					if e.Key == later.Key {
						return refuse("mashctl endpoint reissue "+e.Sender, "the revocation was not completed: %v\n"+
							"Running this again gives the same answer. Reissue %s (add --out PATH if it runs on another machine), "+
							"then run policymigrate credentials, deliver and revoke again.", err, e.Sender)
					}
				}
			}
			r := refuse("policymigrate revoke", "the revocation was not completed: %v\nRun the same command again to finish it.", err)
			r.changed = true
			return r
		}
		claims, err := m.Acct.Claims(ctx)
		if err != nil {
			return fmt.Errorf("prove the revocation: %w", err)
		}
		var bad []string
		for _, e := range eps {
			if t, ok := at[e.Key]; ok && !revokedOn(claims, e.Key, t.Unix()) {
				bad = append(bad, e.Sender)
			}
		}
		if len(bad) > 0 {
			r := refuse("policymigrate revoke", "the revocation is not on every server for: %s", strings.Join(bad, ", "))
			r.changed = true
			return r
		}
		m.printf("revoke: %d old credentials revoked, proved on %d servers\n", len(at), len(claims))
	}
	if len(left) > 0 {
		next := "policymigrate deliver, then run revoke again, or name them: policymigrate revoke -revoke-unproved " + strings.Join(left, ",")
		r := refuse(next, "%d endpoints are not proved; their old credentials still work", len(left))
		r.changed = len(at) > 0
		return r
	}
	if len(gone) > 0 {
		m.printf("Done: every old credential is revoked. %s cannot connect until its new credential is delivered.\n", strings.Join(gone, ", "))
		return nil
	}
	m.printf("Done: every old credential is revoked, every new one works.\n")
	return nil
}

// StepStatus prints, per endpoint, which step it has reached.
func (m *Migration) StepStatus(ctx context.Context) error {
	eps, err := m.endpoints(ctx)
	if err != nil {
		return err
	}
	c, err := m.compile(eps)
	if err != nil {
		return err
	}
	pubs, perr := m.Keys.EndpointPublics()
	claims, cerr := m.Acct.Claims(ctx)
	var seenBy map[string]bool
	var zerr error
	if perr == nil {
		seenBy, _, zerr = m.seen(ctx, eps, pubs)
	} else {
		zerr = perr
	}
	yn := func(ok bool, err error) string {
		switch {
		case err != nil:
			return "?"
		case ok:
			return "yes"
		}
		return "no"
	}
	w := len("ENDPOINT")
	for _, e := range eps {
		w = max(w, len(e.Sender))
	}
	m.printf("%-*s  %-4s %-11s %-5s %s\n", w, "ENDPOINT", "KEY", "CREDENTIAL", "SEEN", "OLD REVOKED")
	var nextStep string
	for i, e := range eps {
		key := yn(perr == nil && keyInPlace(claims, pubs[e.Sender], e.Sender, c.Endpoints[i].Permissions), firstErr(perr, cerr))
		_, iat, haveCred := m.stored(e)
		cred := "no"
		if haveCred {
			cred = fmt.Sprint(iat)
		}
		sn := yn(haveCred && seenBy[e.Key], firstErr(zerr, perr))
		rv := yn(haveCred && revokedOn(claims, e.Key, iat-1), cerr)
		m.printf("%-*s  %-4s %-11s %-5s %s\n", w, e.Sender, key, cred, sn, rv)
		if nextStep == "" {
			switch {
			case key == "no":
				nextStep = "policymigrate keys"
			case !haveCred:
				nextStep = "policymigrate credentials"
			case sn == "no":
				nextStep = "policymigrate deliver -out <dir>, receive on each host, then policymigrate revoke"
			case rv == "no":
				nextStep = "policymigrate revoke"
			}
		}
	}
	for _, e := range []error{perr, cerr, zerr} {
		if e != nil {
			m.printf("? could not be read: %s\n", wrap("", e.Error(), "  "))
		}
	}
	// step 1 refuses under a policy, so it is not named as the next step there
	if nextStep == "policymigrate keys" {
		if _, no := m.policy(ctx, nothingChanged); no != nil {
			nextStep = no.next
		}
	}
	if nextStep != "" {
		m.printf("Next: %s\n", nextStep)
	} else {
		m.printf("Done: every endpoint has its key and new credential, and its old credential is revoked.\n")
	}
	return nil
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// wrap breaks text into lines of at most 78 columns; the first line starts with first, later lines with rest.
func wrap(first, text, rest string) string {
	var b strings.Builder
	line := first
	for i, w := range strings.Fields(text) {
		if i > 0 && len(line)+1+len(w) > 78 {
			b.WriteString(line + "\n")
			line = rest + w
			continue
		}
		if i > 0 && !strings.HasSuffix(line, " ") {
			line += " "
		}
		line += w
	}
	b.WriteString(line)
	return b.String()
}
