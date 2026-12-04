package policyapply

import (
	"context"
	"errors"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/listset"
)

// keysSigner is a Signer that also reads the signing keys the account JWT keeps (SignerKeys).
type keysSigner struct {
	Signer
	kept, foreign map[string]string
	plain         []string
	err           error
	calls         int
}

func (s *keysSigner) Kept(context.Context, uint64) (map[string]string, error) {
	s.calls++
	return s.kept, s.err
}
func (s *keysSigner) Plain(context.Context) ([]string, error) { s.calls++; return s.plain, s.err }
func (s *keysSigner) Foreign(context.Context) (map[string]string, error) {
	s.calls++
	return s.foreign, s.err
}

// multiWorld is a world whose JWTs also carry another owner's scoped key, another tool's scoped key and a plain key.
type multiWorld struct {
	*world
	kept, foreign map[string]string
	plain         []string
	extras        func(tok string) string
}

func newMultiWorld(t *testing.T) *multiWorld {
	m := &multiWorld{world: newWorld(t)}
	pk, _ := nkeys.CreateAccount()
	plain, _ := pk.PublicKey()
	m.plain = []string{plain}
	tok, keptPub := foreignScoped(t, m.k, m.j1, foreignGroup)
	m.kept = map[string]string{foreignGroup: keptPub}
	tok, foreignPub := addForeignScoped(t, m.k, tok, "tool.role", "tool.>")
	m.foreign = map[string]string{foreignPub: scopeOf(t, tok, foreignPub)}
	m.extras = func(in string) string {
		claims, err := jwt.DecodeAccountClaims(in)
		if err != nil {
			t.Fatal(err)
		}
		sc := jwt.NewUserScope()
		sc.Key, sc.Role = keptPub, foreignGroup
		claims.SigningKeys.AddScopedSigner(sc)
		fs := jwt.NewUserScope()
		fs.Key, fs.Role = foreignPub, "tool.role"
		fs.Template.Permissions.Pub.Allow.Add("tool.>")
		claims.SigningKeys.AddScopedSigner(fs)
		claims.SigningKeys.Add(plain)
		out, err := claims.Encode(m.k.acct)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	m.j1 = m.extras(m.j1)
	m.cluster = newCluster(m.j1, m.servers...)
	m.prober.cluster = m.cluster
	return m
}

func (m *multiWorld) input(s Signer) RunInput {
	in := m.run(NewMemLedgerWith(m.rec1(), InForceDetail{JWT: m.j1}), set2(), "bytes-2")
	in.Signer = s
	return in
}

func (m *multiWorld) signer() *keysSigner {
	return &keysSigner{
		Signer: SignerFuncs{SignFn: func(_ listset.Record, c *listset.Compiled) (string, error) {
			return m.extras(m.k.build(m.t, c, m.k.revoked)), nil
		}},
		kept: m.kept, foreign: m.foreign, plain: m.plain,
	}
}

func TestRunFillsSignerListsFromSignerKeys(t *testing.T) {
	m := newMultiWorld(t)
	in := m.input(m.signer())
	st, err := Run(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateApplied || !st.InForce {
		t.Fatalf("%+v", st)
	}
	if in.KeptSigners != nil || in.PlainSigners != nil || in.ForeignSigners != nil {
		t.Fatal("the caller's RunInput was modified")
	}
	// Without SignerKeys the same account is never read as the target.
	m = newMultiWorld(t)
	if st, _ := Run(context.Background(), m.input(m.signer().Signer)); st.State == StateApplied {
		t.Fatalf("applied without the signer lists: %+v", st)
	}
}

// A list the caller set wins, even when empty; SignerKeys is read only for the lists left nil.
func TestRunCallerSetSignerListsWin(t *testing.T) {
	m := newMultiWorld(t)
	s := m.signer()
	s.kept, s.foreign, s.plain = map[string]string{"x.y": "bogus"}, map[string]string{"bogus": "bogus"}, []string{"bogus"}
	in := m.input(s)
	in.KeptSigners, in.ForeignSigners, in.PlainSigners = m.kept, m.foreign, m.plain
	st, err := Run(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateApplied {
		t.Fatalf("%+v", st)
	}
	if s.calls != 0 {
		t.Fatalf("SignerKeys was read %d times though the caller set every list", s.calls)
	}
	// An empty non-nil list is the caller's too: it is not replaced by the signer's.
	m = newMultiWorld(t)
	in = m.input(m.signer())
	in.KeptSigners = map[string]string{}
	if st, _ := Run(context.Background(), in); st.State == StateApplied {
		t.Fatalf("an empty caller list was overwritten: %+v", st)
	}
}

func TestRunSignerKeysReadErrorPushesNothing(t *testing.T) {
	m := newMultiWorld(t)
	s := m.signer()
	s.err = errors.New("no resolver")
	l := NewMemLedgerWith(m.rec1(), InForceDetail{JWT: m.j1})
	in := m.input(s)
	in.Ledger = l
	st, err := Run(context.Background(), in)
	if err == nil || !errors.Is(err, s.err) {
		t.Fatalf("err = %v, status %+v", err, st)
	}
	if len(m.cluster.pushes) != 0 {
		t.Fatalf("pushed %d times", len(m.cluster.pushes))
	}
	if _, ok, _ := l.Pending(); ok {
		t.Fatal("a pending record was left")
	}
}
