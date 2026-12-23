package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/mint"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/testenv"
)

// ad is the endpoint address <test owner>.g.<instance>.
func ad(instance string) sap.Address {
	return sap.Address{Owner: testenv.Owner, Group: "g", Instance: instance}
}

// fleetEnv is a server, a config directory with a key store (account key imported) and no endpoints: a test makes the
// endpoints it needs with seed, which provisions the directory record and writes the creds file.
type fleetEnv struct {
	t   *testing.T
	e   *testenv.Env
	dir string
	env map[string]string
}

func newFleetEnv(t *testing.T) *fleetEnv { return newFleetEnvAt(t, t.TempDir()) }

// newFleetEnvAt is newFleetEnv with the configuration folder at dir, which the test may make as long as it likes.
func newFleetEnvAt(t *testing.T, dir string) *fleetEnv {
	t.Helper()
	e := testenv.Start(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// the creds directory must not be group-writable, and t.TempDir is 0777 minus the umask (0775 under umask 002).
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	h := &fleetEnv{t: t, e: e, dir: dir, env: map[string]string{
		"HOME": t.TempDir(), "MASH_SERVER": e.URL, "MASH_ENDPOINT": e.Owner + ".dev." + "x", "MASH_ADMIN_CREDS": e.AdminCreds, "MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION": "1",
		"MASH_CONFIG_DIR": dir, "MASH_KEYS_DIR": filepath.Join(dir, "keys"),
	}}
	makeStorageFor(t, e)
	ka, err := ctlkeys.Open(h.env["MASH_KEYS_DIR"], "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ka.ImportAccount(e.AccountSeed); err != nil {
		t.Fatal(err)
	}
	// This server has no system account to read revocations back from, and the package's revocation stub revokes
	// nothing: with no system credentials it reads as an account that lost no cancellation. A test that configures
	// them reads the account.
	read, readAll := keyRevokedAt, keysRevokedAt
	allKeysCancelled(t)
	none, noneAll := keyRevokedAt, keysRevokedAt
	keyRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, k string, how revRead) (apply.KeyRevocationTimes, error) {
		if _, err := sysCredsPath("", env, cfg); err != nil {
			return none(ctx, cfg, env, n, k, how)
		}
		return read(ctx, cfg, env, n, k, how)
	}
	keysRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, n int, ks []string) (map[string]apply.KeyRevocationTimes, error) {
		if _, err := sysCredsPath("", env, cfg); err != nil {
			return noneAll(ctx, cfg, env, n, ks)
		}
		return readAll(ctx, cfg, env, n, ks)
	}
	return h
}

// realKeyRevokedAt is the read of one key that no test has replaced.
var realKeyRevokedAt = keyRevokedAt

// allKeysCancelled makes every server cancel every key, from a time long after any credential, for the test.
func allKeysCancelled(t *testing.T) {
	fakeRevocations(t, func(string) (apply.KeyRevocationTimes, error) {
		return revokedEverywhereAt(time.Now().Add(24 * time.Hour))
	})
}

// writeConfig writes raw as the config.json of the test's config folder.
func (h *fleetEnv) writeConfig(raw string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, "config.json"), []byte(raw), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *fleetEnv) run(args ...string) (string, string, int) {
	h.t.Helper()
	var out, errb bytes.Buffer
	code := runEnv(args, func(k string) string { return h.env[k] }, &out, &errb)
	return out.String(), errb.String(), code
}

func (h *fleetEnv) keys() *ctlkeys.Authority {
	ka, err := ctlkeys.Open(h.env["MASH_KEYS_DIR"], "")
	if err != nil {
		h.t.Fatal(err)
	}
	return ka
}

// creds is where the creds file of the endpoint at a lives: <config dir>/owner.group.instance.creds.
func (h *fleetEnv) creds(a sap.Address) string { return filepath.Join(h.dir, a.String()+".creds") }

// seed makes the endpoint at a: its directory record and its creds file, as an earlier create would have.
func (h *fleetEnv) seed(a sap.Address) { h.t.Helper(); h.seedWith(a, nil) }

// seedWith is seed, then applies edit to the claims and signs them again with the account key; a nil edit leaves the
// JWT as a mint made it. The directory record has the same user key.
func (h *fleetEnv) seedWith(a sap.Address, edit func(*jwt.UserClaims)) {
	h.t.Helper()
	h.seedMeta(a, admin.Meta{}, edit)
}

// seedMeta is seedWith with the metadata (role, host, labels) the record is provisioned with.
func (h *fleetEnv) seedMeta(a sap.Address, meta admin.Meta, edit func(*jwt.UserClaims)) {
	h.t.Helper()
	m, err := mint.Mint(h.keys(), a, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	creds := m.Creds
	if edit != nil {
		uc, err := jwt.DecodeUserClaims(m.JWT)
		if err != nil {
			h.t.Fatal(err)
		}
		edit(uc)
		akp, _, err := h.keys().Account()
		if err != nil {
			h.t.Fatal(err)
		}
		tok, err := uc.Encode(akp)
		if err != nil {
			h.t.Fatal(err)
		}
		kp, err := jwt.ParseDecoratedNKey(m.Creds)
		if err != nil {
			h.t.Fatal(err)
		}
		seed, _ := kp.Seed()
		if creds, err = jwt.FormatUserConfig(tok, seed); err != nil {
			h.t.Fatal(err)
		}
	}
	if err := os.WriteFile(h.creds(a), creds, 0o600); err != nil {
		h.t.Fatal(err)
	}
	adm := h.adminOf()
	if _, err := adm.Provision(context.Background(), a, m.UserPub, m.AccountPub, "", meta); err != nil {
		h.t.Fatal(err)
	}
	// the issue record, as the mint of a create writes it: public information only
	rec := store.Issued{PublicKey: m.UserPub, Address: a.Flat(), Owner: a.Owner, Kind: store.IssuedEndpoint, Tags: []string{}, Purpose: store.PurposeIssue}
	if uc, err := jwt.DecodeUserClaims(m.JWT); err == nil && uc.IssuedAt > 0 {
		rec.IssuedAt = time.Unix(uc.IssuedAt, 0).UTC().Format(time.RFC3339)
	}
	if err := adm.RecordIssued(context.Background(), rec); err != nil {
		h.t.Fatal(err)
	}
}

func (h *fleetEnv) credsClaims(a sap.Address) (*jwt.UserClaims, string) {
	h.t.Helper()
	raw, err := os.ReadFile(h.creds(a))
	if err != nil {
		h.t.Fatal(err)
	}
	tok, err := jwt.ParseDecoratedJWT(raw)
	if err != nil {
		h.t.Fatal(err)
	}
	uc, err := jwt.DecodeUserClaims(tok)
	if err != nil {
		h.t.Fatal(err)
	}
	return uc, uc.Subject
}

var seedLike = regexp.MustCompile(`(^|[^A-Z2-7])SU[A-Z2-7]{20}`)

func noSecrets(t *testing.T, outs ...string) {
	t.Helper()
	for _, o := range outs {
		for _, bad := range []string{"BEGIN NATS USER JWT", "BEGIN USER NKEY SEED", "eyJ"} {
			if strings.Contains(o, bad) {
				t.Errorf("output holds %q: %q", bad, o)
			}
		}
		// A user seed is "SU" then base32; a bare "SU" also turns up inside a public key id (e.g. "UC7MSUKQ...") by chance.
		if seedLike.MatchString(o) {
			t.Errorf("output holds a seed: %q", o)
		}
	}
}

// records is "owner.group.instance//user" for every directory record.
func (h *fleetEnv) records() []string {
	h.t.Helper()
	recs, _, err := h.adminOf().List(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, r := range recs {
		a, err := r.Address()
		if err != nil {
			h.t.Fatal(err)
		}
		out = append(out, a.String()+"//"+r.User)
	}
	return out
}

// record is the directory record of the endpoint at a, or false when there is none.
func (h *fleetEnv) record(a sap.Address) (store.Record, bool) {
	h.t.Helper()
	recs, _, err := h.adminOf().List(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return findRecord(recs, a)
}

// adminOf is an Admin on the fleetEnv server.
func (h *fleetEnv) adminOf() *admin.Admin {
	h.t.Helper()
	a, err := admin.New(h.e.Conn(h.t, h.e.AdminCreds), h.e.Owner)
	if err != nil {
		h.t.Fatal(err)
	}
	return a
}

func (h *fleetEnv) accountPub() string {
	h.t.Helper()
	akp, pub, err := h.keys().Account()
	if err != nil {
		h.t.Fatal(err)
	}
	akp.Wipe()
	return pub
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

func issuedRecords(t *testing.T, adm *admin.Admin) ([]store.Issued, error) {
	t.Helper()
	recs, _, err := adm.Issued(context.Background())
	return recs, err
}

type revokeCall struct {
	users []string
	at    time.Time // the revocation time the caller passed; zero when it passed none
}

// fakeAcked is the server count every test fake of revokeUsers reports as having taken the update.
// A test that checks the count sets it with setFakeAcked.
var fakeAcked = 1

func setFakeAcked(t *testing.T, n int) {
	t.Helper()
	prev := fakeAcked
	fakeAcked = n
	t.Cleanup(func() { fakeAcked = prev })
}

// fakeRevoke replaces the revocation seam for the test; err, when set, is what every call returns.
func fakeRevoke(t *testing.T, err error) *[]revokeCall {
	t.Helper()
	var calls []revokeCall
	prev := revokeUsers
	revokeUsers = func(_ context.Context, _ config.Config, _ func(string) string, _ int, users []string, _ io.Writer, now func() time.Time) (int, error) {
		c := revokeCall{users: slices.Clone(users)}
		if now != nil {
			c.at = now()
		}
		calls = append(calls, c)
		if err != nil {
			return 0, err
		}
		return fakeAcked, nil
	}
	t.Cleanup(func() { revokeUsers = prev })
	// The fake revokes nothing, so it stands for an account that lost no earlier cancellation: every server cancels
	// every key from a time long after any credential. The read of one key, which create, reissue and renew ask before
	// they sign, finds no revocation.
	allKeysCancelled(t)
	fakeKeyRevoked(t, func(string) (bool, error) { return false, nil })
	return &calls
}

// fakeKeyRevoked replaces the account revocation read of one key for the test: f answers for a user public key. A
// revoked key has an entry of its own on every server, dated long after any credential.
func fakeKeyRevoked(t *testing.T, f func(pub string) (bool, error)) {
	t.Helper()
	fakeSigningRead(t)
	prev := keyRevokedAt
	keyRevokedAt = func(_ context.Context, _ config.Config, _ func(string) string, _ int, pub string, _ revRead) (apply.KeyRevocationTimes, error) {
		revoked, err := f(pub)
		if err != nil || !revoked {
			return apply.KeyRevocationTimes{}, err
		}
		return revokedEverywhereAt(time.Now().Add(24 * time.Hour))
	}
	t.Cleanup(func() { keyRevokedAt = prev })
}

// fakeSigningRead makes the read of a key to be signed and of the earlier keys ask the two other reads, as they are when
// it is made: keyRevokedAt for the key to be signed, keysRevokedAt for the earlier ones.
func fakeSigningRead(t *testing.T) {
	t.Helper()
	prev := signingRevokedAt
	signingRevokedAt = func(ctx context.Context, cfg config.Config, env func(string) string, servers int, pub string, earlier []string) (map[string]apply.KeyRevocationTimes, error) {
		rev, err := keyRevokedAt(ctx, cfg, env, servers, pub, revReadFull)
		if err != nil {
			return nil, err
		}
		out := map[string]apply.KeyRevocationTimes{}
		if len(earlier) > 0 {
			if out, err = keysRevokedAt(ctx, cfg, env, servers, earlier); err != nil {
				return nil, err
			}
		}
		out[pub] = rev
		return out, nil
	}
	t.Cleanup(func() { signingRevokedAt = prev })
}
