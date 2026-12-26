package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/mint"
	"github.com/bogworks/mash/internal/natsfixture"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// mesh is a server with mash's storage and the administrator's files. An old one is as a mashctl before 0.6.6 left it:
// nothing in it is signed.
type mesh struct {
	suspend bool // endpoint suspends what it makes
	old     bool
	t       *testing.T
	ctx     context.Context
	root    string
	url     string
	env     map[string]string
	ks      *ctlkeys.Authority
	adm     *admin.Admin
	js      jetstream.JetStream
	sys     *nats.Conn
	minted  map[string]*mint.Minted
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newMesh(t *testing.T, old bool) *mesh {
	t.Helper()
	t.Parallel() // most of a test is waiting for every server's answer
	root := t.TempDir()
	keyDir := filepath.Join(root, "keys")
	ks, err := ctlkeys.Open(keyDir, "")
	ok(t, err)
	pl, err := natsfixture.Build(natsfixture.Params{Dir: filepath.Join(root, "server"), Owner: "acme", Port: 4222, JetStreamDisk: 256 << 20}, ks)
	ok(t, err)
	ok(t, pl.Write())
	opts, err := server.ProcessConfigFile(pl.ConfPath())
	ok(t, err)
	opts.Port, opts.NoLog, opts.NoSigs = -1, true, true
	opts.TLS, opts.TLSConfig, opts.TLSCert, opts.TLSKey, opts.TLSCaCert = false, nil, "", "", ""
	srv, err := server.NewServer(opts)
	ok(t, err)
	go srv.Start()
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("server did not start")
	}
	t.Cleanup(func() { srv.Shutdown(); srv.WaitForShutdown() })
	t.Logf("nats-server %s", server.VERSION)

	m := &mesh{t: t, old: old, root: root, url: srv.ClientURL(), ks: ks, minted: map[string]*mint.Minted{}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	m.ctx = ctx
	ok(t, os.MkdirAll(filepath.Join(root, "cfg"), 0o700))
	sysCreds := filepath.Join(pl.Dir, natsfixture.SysCreds)
	cfg, err := json.Marshal(map[string]string{"system_creds": sysCreds, "owner": "acme"})
	ok(t, err)
	ok(t, os.WriteFile(filepath.Join(root, "cfg", "config.json"), cfg, 0o600))
	m.env = map[string]string{"HOME": root, "MASH_CONFIG_DIR": filepath.Join(root, "cfg"), "MASH_SERVER": m.url,
		"MASH_DANGEROUSLY_SKIP_NATS_ENCRYPTION": "1", "MASH_KEYS_DIR": keyDir, "MASH_ADMIN_CREDS": pl.Creds}
	nc := m.connect(pl.Creds)
	m.sys = m.connect(sysCreds)
	m.js, err = jetstream.New(nc)
	ok(t, err)
	kp, pub, err := ks.Account()
	ok(t, err)
	kp.Wipe()
	m.adm, err = admin.New(nc, "acme", admin.AccountKey{Public: pub, Open: func() (nkeys.KeyPair, error) { kp, _, err := ks.Account(); return kp, err }})
	ok(t, err)
	ok(t, m.adm.Init(ctx))
	if !old {
		raw, err := os.ReadFile(pl.Creds)
		ok(t, err)
		ok(t, ctl.RecordAdminCreds(ctx, m.adm, "acme", raw))
	}
	return m
}

func (m *mesh) connect(creds string) *nats.Conn {
	m.t.Helper()
	nc, err := nats.Connect(m.url, nats.UserCredentials(creds), nats.Timeout(15*time.Second))
	ok(m.t, err)
	m.t.Cleanup(nc.Close)
	return nc
}

func address(t *testing.T, a string) sap.Address {
	t.Helper()
	addr, err := sap.ParseAddress(a)
	ok(t, err)
	return addr
}

// creds writes the credentials c to a file outside the config directory.
func (m *mesh) creds(name string, c []byte) string {
	m.t.Helper()
	p := filepath.Join(m.root, name+".creds")
	ok(m.t, os.WriteFile(p, c, 0o600))
	return p
}

// endpoint makes the endpoint a as mashctl does and returns its creds file. Nothing is left in the config directory.
func (m *mesh) endpoint(a string) string {
	m.t.Helper()
	addr := address(m.t, a)
	c, err := mint.Mint(m.ks, addr, nil)
	ok(m.t, err)
	m.minted[a] = c
	_, err = m.adm.Provision(m.ctx, addr, c.UserPub, c.AccountPub, "note of "+a, admin.Meta{Labels: map[string]string{"team": "red"}})
	ok(m.t, err)
	if m.suspend {
		_, err := m.adm.Suspend(m.ctx, addr)
		ok(m.t, err)
	}
	rec := store.Issued{PublicKey: c.UserPub, Address: addr.Flat(), Owner: addr.Owner, Kind: store.IssuedEndpoint,
		Tags: []string{}, Purpose: store.PurposeIssue, IssuedAt: time.Now().UTC().Format(time.RFC3339)}
	if m.old {
		val, err := json.Marshal(rec)
		ok(m.t, err)
		m.put(store.IssuedBucket, c.UserPub, val)
		m.put(store.DirectoryBucket, addr.Flat(), m.raw(store.DirectoryBucket, addr.Flat()))
	} else {
		ok(m.t, m.adm.RecordIssuedChecked(m.ctx, rec))
	}
	return m.creds(a, c.Creds)
}

// put stores val under key as an older mashctl does: with no signature.
func (m *mesh) put(bucket, key string, val []byte) {
	m.t.Helper()
	kv, err := m.js.KeyValue(m.ctx, bucket)
	ok(m.t, err)
	_, err = kv.Put(m.ctx, key, val)
	ok(m.t, err)
}

func (m *mesh) raw(bucket, key string) []byte {
	m.t.Helper()
	kv, err := m.js.KeyValue(m.ctx, bucket)
	ok(m.t, err)
	e, err := kv.Get(m.ctx, key)
	ok(m.t, err)
	return e.Value()
}

func (m *mesh) revoke(key string) {
	m.t.Helper()
	_, err := apply.RevokeUsers(m.ctx, apply.RevokeParams{Keys: m.ks, Resolver: apply.NATS{Conn: m.sys}}, []string{key})
	ok(m.t, err)
}

var secret = regexp.MustCompile(`\bS[UAO][A-Z2-7]{20,}|\beyJ`)

func (m *mesh) run(args ...string) (string, int) {
	m.t.Helper()
	var out, errs bytes.Buffer
	code := run(args, func(k string) (string, bool) { v, found := m.env[k]; return v, found }, &out, &errs)
	all := out.String() + errs.String()
	m.t.Logf("signrecords %s\n%s(exit %d)", strings.ReplaceAll(strings.Join(args, " "), m.root, "ROOT"), strings.ReplaceAll(all, m.root, "ROOT"), code)
	if secret.MatchString(all) {
		m.t.Error("a seed or a JWT was printed")
	}
	for _, l := range strings.Split(all, "\n") {
		if len(l) > 80 && !strings.Contains(l, m.root) {
			m.t.Errorf("a line of %d columns: %s", len(l), l)
		}
	}
	return all, code
}

// want runs the script and checks its exit code and that its output holds every text.
func (m *mesh) want(code int, texts []string, args ...string) {
	m.t.Helper()
	out, got := m.run(args...)
	if got != code {
		m.t.Errorf("exit %d, want %d", got, code)
	}
	flat := strings.Join(strings.Fields(out), " ")
	for _, x := range texts {
		if !strings.Contains(flat, x) {
			m.t.Errorf("the output does not say %q", x)
		}
	}
}

// signed checks that a has a signed entry with its own key and a signed issue record, and returns the entry.
func (m *mesh) signed(a string) store.Record {
	m.t.Helper()
	addr := address(m.t, a)
	recs, _, err := m.adm.List(m.ctx)
	ok(m.t, err)
	for _, r := range recs {
		if at, err := r.Address(); err != nil || at != addr {
			continue
		}
		if r.User != m.minted[a].UserPub {
			m.t.Errorf("%s has key %s, want %s", a, r.User, m.minted[a].UserPub)
		}
		if i, found, err := m.adm.IssuedByKey(m.ctx, r.User); err != nil || !found || i.Address != addr.Flat() || i.RevokedAt != "" {
			m.t.Errorf("%s: issue record %+v, found %v, %v", a, i, found, err)
		}
		return r
	}
	m.t.Errorf("%s has no signed entry", a)
	return store.Record{}
}

// unchanged runs f and checks that it wrote nothing to the two buckets the script writes.
func (m *mesh) unchanged(f func()) {
	m.t.Helper()
	last := func() (seqs [2]uint64) {
		for i, b := range []string{store.DirectoryBucket, store.IssuedBucket} {
			s, err := m.js.Stream(m.ctx, "KV_"+b)
			ok(m.t, err)
			info, err := s.Info(m.ctx)
			ok(m.t, err)
			seqs[i] = info.State.LastSeq
		}
		return seqs
	}
	before := last()
	f()
	if after := last(); after != before {
		m.t.Errorf("something was written: %v, then %v", before, after)
	}
}

const x, y, z = "acme.demo.x", "acme.demo.y", "acme.demo.z"

func TestSignsTheRecordsOfAnOlderMashctl(t *testing.T) {
	m := newMesh(t, true)
	files := map[string]string{x: m.endpoint(x), y: m.endpoint(y), z: m.endpoint(z)}

	// Without a source nothing is signed but the administrator's own issue record.
	m.want(1, []string{"Signed 0 now, 0 signed before.", "Not signed, so mash does not use it (3)", x + ": no source names its key", "-creds FILE"})

	// One source each: the config directory, a given file, a connected session.
	ok(t, os.WriteFile(filepath.Join(m.root, "cfg", x+".creds"), m.minted[x].Creds, 0o600))
	m.want(1, []string{"signed " + x, "Signed 1 now, 0 signed before.", y + ": no source"})
	m.want(1, []string{"signed " + y, "Signed 1 now, 1 signed before.", z + ": no source"}, "-creds", files[y])
	m.connect(files[z])
	m.want(0, []string{"signed " + z, "Signed 1 now, 2 signed before.", "Nothing confirms them"})
	for _, a := range []string{x, y, z} {
		if r := m.signed(a); r.Note != "note of "+a || r.Labels["team"] != "red" {
			t.Errorf("%s: note %q, labels %v", a, r.Note, r.Labels)
		}
	}
	m.unchanged(func() { m.want(0, []string{"Signed 0 now, 3 signed before."}) })
	recs, _, err := m.adm.Issued(m.ctx)
	ok(t, err)
	if !slices.ContainsFunc(recs, func(r store.Issued) bool { return r.Kind == store.IssuedAdmin }) {
		t.Errorf("no issue record of the administrator's own key in %+v", recs)
	}

	m.env["MASH_ADMIN_CREDS"] = filepath.Join(m.root, "none.creds")
	if out, code := m.run(); code != 1 || strings.Count(out, "signrecords:") != 1 {
		t.Errorf("without the admin credentials: exit %d %q", code, out)
	}
}

func TestAPublicKeyIsASource(t *testing.T) {
	m := newMesh(t, true)
	m.endpoint(x)
	m.want(0, []string{"signed " + x}, "-key", x+"="+m.minted[x].UserPub)
	m.signed(x)
}

func TestAMismatchStopsBeforeAnythingIsWritten(t *testing.T) {
	m := newMesh(t, true)
	fx, fy := m.endpoint(x), m.endpoint(y)
	var rec store.Record
	good := m.raw(store.DirectoryBucket, address(t, y).Flat())
	ok(t, json.Unmarshal(good, &rec))
	rec.User = m.minted[x].UserPub
	bad, err := json.Marshal(rec)
	ok(t, err)
	m.put(store.DirectoryBucket, address(t, y).Flat(), bad)
	m.unchanged(func() {
		m.want(1, []string{"the record of " + y + " names another key than its credential; nothing was written", m.minted[x].UserPub, m.minted[y].UserPub, "run it again with -address " + y}, "-creds", fx, "-creds", fy)
	})
	m.put(store.DirectoryBucket, address(t, y).Flat(), []byte("{"))
	m.unchanged(func() {
		m.want(1, []string{z + " has no record; nothing was written"}, "-key", z+"="+m.minted[x].UserPub)
	})
	// A damaged record does not stop the others, whether something vouches for it or not. It is named and left as it is.
	// Nor does an entry under a name that no endpoint can have.
	odd := []string{"a/b", "acme_demo_a/b"}
	for _, k := range odd {
		_, err := m.js.Publish(m.ctx, "$KV."+store.DirectoryBucket+"."+k, []byte("{}"))
		ok(t, err)
	}
	m.want(1, []string{"signed " + x, y + ": its record is damaged", "run it again with -address " + y, "a/b: not the name of an endpoint", "acme_demo_a/b: not the name of an endpoint", "(3):"}, "-creds", fx, "-creds", fy)
	m.unchanged(func() {
		m.want(1, []string{"Signed 0 now, 1 signed before.", y + ": its record is damaged"})
	})
	if got := m.raw(store.DirectoryBucket, address(t, y).Flat()); string(got) != "{" {
		t.Errorf("the damaged record is now %q", got)
	}
	m.want(0, []string{"Repaired " + y}, "-address", y, "-creds", fy)
	m.want(1, []string{"Signed 0 now, 2 signed before.", "(2): a/b: not the name of an endpoint"})
	for _, k := range odd { // as docs/operations.md says
		_, err := m.js.Conn().RequestWithContext(m.ctx, "$JS.API.STREAM.PURGE.KV_"+store.DirectoryBucket, []byte(`{"filter":"$KV.`+store.DirectoryBucket+"."+k+`"}`))
		ok(t, err)
	}
	m.want(0, []string{"Signed 0 now, 2 signed before."})
	m.signed(x)
	m.signed(y)
}

func TestRepairFromEachSource(t *testing.T) {
	for _, damage := range []string{"no record", "another key", "deleted"} {
		for _, src := range []string{"issue record", "creds file", "config directory", "public key", "session"} {
			t.Run(damage+", "+src, func(t *testing.T) {
				m := newMesh(t, src != "issue record")
				m.suspend = true
				file, flat := m.endpoint(x), address(t, x).Flat()
				switch damage {
				case "no record":
					m.put(store.DirectoryBucket, flat, []byte("{"))
				case "another key":
					var rec store.Record
					ok(t, json.Unmarshal(m.raw(store.DirectoryBucket, flat), &rec))
					rec.User = "UAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
					v, err := json.Marshal(rec)
					ok(t, err)
					m.put(store.DirectoryBucket, flat, v)
				case "deleted":
					kv, err := m.js.KeyValue(m.ctx, store.DirectoryBucket)
					ok(t, err)
					ok(t, kv.Delete(m.ctx, flat))
				}
				args := []string{"-address", x}
				if src != "issue record" {
					m.want(1, []string{"no source names the key of " + x + "; nothing was written"}, args...)
				}
				from := map[string]string{"issue record": "the issue record", "creds file": x + ".creds", "config directory": x + ".creds", "public key": "the key you gave", "session": "a connected session"}[src]
				switch src {
				case "creds file":
					args = append(args, "-creds", file)
				case "config directory":
					ok(t, os.WriteFile(filepath.Join(m.root, "cfg", x+".creds"), m.minted[x].Creds, 0o600))
				case "public key":
					args = append(args, "-key", x+"="+m.minted[x].UserPub)
				case "session":
					m.connect(file)
				}
				m.want(0, []string{"Repaired " + x, m.minted[x].UserPub, from, "are empty now"}, args...)
				if r := m.signed(x); r.Note != "" || len(r.Labels) != 0 || r.Role != "" || r.Host != "" {
					t.Errorf("something of the damaged record was kept: %+v", r)
				}
				if st, err := m.adm.Suspended(m.ctx, address(t, x)); err != nil || !st.Suspended {
					t.Errorf("the endpoint is not suspended any more: %+v %v", st, err)
				}
				m.unchanged(func() { m.want(0, []string{"nothing to repair"}, args...) })
			})
		}
	}
}

func TestWhatStopsARepair(t *testing.T) {
	m := newMesh(t, false)
	file, flat := m.endpoint(x), address(t, x).Flat()
	fy := m.endpoint(y)
	m.put(store.DirectoryBucket, flat, []byte("{"))
	other, err := mint.Mint(m.ks, address(t, x), nil)
	ok(t, err)
	m.unchanged(func() {
		m.want(1, []string{"two sources disagree about the key of " + x, "the issue record", other.UserPub, m.minted[x].UserPub}, "-address", x, "-creds", m.creds("other", other.Creds))
		m.want(1, []string{"a source you gave is for " + y}, "-address", x, "-creds", fy)
	})

	// A credential that another account signed for the same name.
	ks, err := ctlkeys.Open(filepath.Join(t.TempDir(), "keys"), "")
	ok(t, err)
	_, _, err = ks.InitAccount()
	ok(t, err)
	foreign, err := mint.Mint(ks, address(t, x), nil)
	ok(t, err)
	m.unchanged(func() {
		m.want(1, []string{"does not count for " + x + ": it is of another account"}, "-address", x, "-creds", m.creds("foreign", foreign.Creds))
	})

	// A credential whose JWT is somebody else's.
	mixed := append(append([]byte{}, m.minted[x].Creds[:bytes.Index(m.minted[x].Creds, []byte("-----BEGIN USER NKEY"))]...),
		m.minted[y].Creds[bytes.Index(m.minted[y].Creds, []byte("-----BEGIN USER NKEY")):]...)
	m.unchanged(func() { m.want(1, []string{"nothing was written"}, "-address", x, "-creds", m.creds("mixed", mixed)) })

	// A name that no endpoint has: its key is not bound to it either.
	m.unchanged(func() {
		m.want(1, []string{"endpoint " + z + " has no inbox; nothing was written"}, "-address", z, "-key", z+"="+other.UserPub)
	})

	m.revoke(m.minted[x].UserPub)
	m.unchanged(func() {
		m.want(1, []string{"does not count for " + x + ": it is cancelled"}, "-address", x, "-creds", file)
		m.want(1, []string{"the key given for " + x + " is cancelled"}, "-address", x, "-key", x+"="+m.minted[x].UserPub)
		m.want(1, []string{"no source names the key of " + x}, "-address", x)
	})
}

// A name whose removal has begun gets no new record.
func TestARemovedNameGetsNoRecord(t *testing.T) {
	m := newMesh(t, false)
	m.endpoint(x)
	ok(t, m.adm.Deprovision(m.ctx, address(t, x)))
	m.unchanged(func() { m.want(1, []string{"nothing was written"}, "-address", x, "-key", x+"="+m.minted[x].UserPub) })
}

func TestTheTimeIsAnOption(t *testing.T) {
	m := newMesh(t, true)
	m.endpoint(x)
	m.unchanged(func() { m.want(1, []string{"The time ran out", "longer -timeout"}, "-timeout", "1ns") })
	// With -address too, when it runs out after everything was read.
	m.unchanged(func() {
		ctx, cancel := context.WithCancel(m.ctx)
		defer cancel()
		s, finish, err := open(ctx, func(k string) (string, bool) { v, found := m.env[k]; return v, found })
		ok(t, err)
		defer finish()
		cancel()
		var out, errs bytes.Buffer
		s.out, s.keys = &out, map[string]string{x: m.minted[x].UserPub}
		if code := report(ctx, s.repair(ctx, address(t, x)), &errs); code != 1 || out.Len() > 0 || !strings.Contains(errs.String(), "The time ran out. Run it again with a longer -timeout.") {
			t.Errorf("-address: exit %d %q %q", code, out.String(), errs.String())
		}
	})
	m.want(1, []string{"Signed 0 now"}, "-timeout", "10m")
}

type fakeServers struct {
	set   apply.ServerSet
	conns []apply.ConnzServer
}

func (f fakeServers) Servers(context.Context) (apply.ServerSet, error) { return f.set, nil }

func (f fakeServers) Connz(context.Context, string, []string, int) ([]apply.ConnzServer, error) {
	return f.conns, nil
}

// A server whose sessions are not all seen stops the script before it writes anything: open fails then.
func TestEveryServerGivesItsSessions(t *testing.T) {
	one := apply.ServerSet{Names: []string{"s1"}}
	two := apply.ServerSet{Names: []string{"s1", "s2"}, Expected: 2, Cluster: "c"}
	s1, s2 := apply.ConnzServer{Name: "s1"}, apply.ConnzServer{Name: "s2"}
	changing := apply.ConnzServer{Name: "s2", Incomplete: "server s2's connected users kept changing"}
	for _, c := range []struct {
		name    string
		from    fakeServers
		servers int
		want    string // "" when it goes on
	}{
		{"one server", fakeServers{one, []apply.ConnzServer{s1}}, 0, ""},
		{"two servers", fakeServers{two, []apply.ConnzServer{s1, s2}}, 2, ""},
		{"one gave no list", fakeServers{two, []apply.ConnzServer{s1}}, 2, "1 server(s) answered the ping but not the connection list: s2"},
		{"the only one gave no list", fakeServers{one, nil}, 0, "1 server(s) answered the ping but not the connection list: s1"},
		{"a list was not read whole", fakeServers{two, []apply.ConnzServer{s1, changing}}, 2, "kept changing"},
		{"a server is missing", fakeServers{one, []apply.ConnzServer{s1}}, 2, "1 server(s) replied but the configuration lists 2"},
	} {
		_, err := liveSessions(context.Background(), c.from, "A", c.servers)
		var st *stop
		if (err == nil) != (c.want == "") || err != nil && (!errors.As(err, &st) || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "nothing was written")) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

func TestArguments(t *testing.T) {
	none := func(string) (string, bool) { return "", false }
	for _, args := range [][]string{{"extra"}, {"-address", "x"}, {"-key", x + "=SUAAAAAAAAAAAAAAAAAAAAAAAAAA"}, {"-key", "x=U"}, {"-nope"}, {"-timeout", "0s"}, {"-timeout", "x"}} {
		var out, errs bytes.Buffer
		if code := run(args, none, &out, &errs); code != 2 || secret.MatchString(errs.String()) {
			t.Errorf("%v: exit %d, %s", args, code, errs.String())
		}
	}
}
