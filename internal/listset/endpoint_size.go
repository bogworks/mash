package listset

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// Size budget of the compiled output.
//
// The account JWT carries one scoped signing key for each endpoint, with that
// endpoint's full permission template, so the account grows with the number of endpoints (about 2.1 KB each, which puts
// the ceiling near 486 endpoints under the 1 MiB decoder cap jwt.MaxTokenSize; no server setting raises it). The user
// JWT carries only its name and no permissions.
//
// What is computed here is the dry run: it encodes the account JWT the way the issue path will, with throwaway keys,
// and never touches a real key. The final signed JWT is the authority: CheckSignedAccountWrite (and CheckSignedUser)
// run on the token that was really signed, and the estimate is only a preview of it. Nothing here drops, trims or
// merges anything to make it fit, and every result is sorted by Entry.

// EndpointSize is what the per-endpoint account needs on the wire.
type EndpointSize struct {
	// Endpoints is the number of scoped signing keys, one per endpoint.
	Endpoints int
	// AccountBytes is the encoded account JWT with every endpoint and the revocation entries.
	AccountBytes int
	// BaseBytes is the account JWT with no signing key and no revocation.
	BaseBytes int
	// AvgPerEndpoint is the average bytes one endpoint's scoped key entry adds, rounded up.
	AvgPerEndpoint int
	// MaxPerEndpoint is the bytes the largest single endpoint's scoped key entry adds.
	MaxPerEndpoint int
	// Limit is the account JWT limit measured against.
	Limit int
	// Ceiling is how many endpoints of average size fit Limit, after the revocation entries.
	Ceiling int
	// CeilingWorst is how many endpoints of the largest size fit Limit, after the revocation entries.
	CeilingWorst int
	// Revocations is the number of revocation entries the account also carries.
	Revocations int
}

// endpointMeasure is the limit-free part of a measure.
type endpointMeasure struct {
	account, base, revBytes, avg, max int
	userSizes                         map[string]int
}

func newAccountClaims() (nkeys.KeyPair, *jwt.AccountClaims, string, error) {
	op, err := nkeys.CreateOperator()
	if err != nil {
		return nil, nil, "", err
	}
	acct, err := nkeys.CreateAccount()
	if err != nil {
		return nil, nil, "", err
	}
	apub, err := acct.PublicKey()
	if err != nil {
		return nil, nil, "", err
	}
	claims := jwt.NewAccountClaims(apub)
	claims.Name = "size"
	return op, claims, apub, nil
}

func scopedKey() (nkeys.KeyPair, string, error) {
	kp, err := nkeys.CreateAccount()
	if err != nil {
		return nil, "", err
	}
	pub, err := kp.PublicKey()
	return kp, pub, err
}

func addEndpointSigner(claims *jwt.AccountClaims, e EndpointTemplate, pub string) {
	scope := jwt.NewUserScope()
	scope.Key = pub
	scope.Role = e.Sender
	scope.Template.Permissions = e.Permissions
	claims.SigningKeys.AddScopedSigner(scope)
}

func addRevocations(claims *jwt.AccountClaims, n int) error {
	at := time.Now()
	for i := 0; i < n; i++ {
		kp, err := nkeys.CreateUser()
		if err != nil {
			return err
		}
		pub, err := kp.PublicKey()
		if err != nil {
			return err
		}
		if claims.Revocations == nil {
			claims.Revocations = jwt.RevocationList{}
		}
		claims.Revocations.Revoke(pub, at)
	}
	return nil
}

func jsonLen(v any) int {
	b, _ := json.Marshal(v)
	return len(b)
}

func measureEndpoints(c *Compiled, revocations int) (endpointMeasure, error) {
	var m endpointMeasure
	if c == nil {
		return m, fmt.Errorf("compiled endpoints is nil")
	}
	if revocations < 0 {
		revocations = 0
	}
	op, claims, apub, err := newAccountClaims()
	if err != nil {
		return m, err
	}
	m.base, err = accountLen(claims, op)
	if err != nil {
		return m, err
	}

	// One single-endpoint encode for each distinct template; the sender (the role) differs by its JSON length only.
	type cost struct{ bytes, senderLen int }
	cache := map[[sha256.Size]byte]cost{}
	total := 0
	for _, e := range c.Endpoints {
		pj, err := json.Marshal(e.Permissions)
		if err != nil {
			return m, err
		}
		key := sha256.Sum256(pj)
		k, ok := cache[key]
		if !ok {
			_, one, _, err := newAccountClaims()
			if err != nil {
				return m, err
			}
			_, pub, err := scopedKey()
			if err != nil {
				return m, err
			}
			addEndpointSigner(one, e, pub)
			n, err := accountLen(one, op) // one template alone can be over the cap
			if err != nil {
				return m, err
			}
			k = cost{bytes: n - m.base, senderLen: jsonLen(e.Sender)}
			cache[key] = k
		}
		n := k.bytes + jsonLen(e.Sender) - k.senderLen
		total += n
		if n > m.max {
			m.max = n
		}
	}
	_ = total // the single-endpoint sums overstate the average (shared JSON framing); avg comes from the full encode below

	// The real full account, with the endpoints and the revocations, and the user JWTs.
	full := jwt.NewAccountClaims(apub)
	full.Name = "size"
	signers := map[string]nkeys.KeyPair{}
	for _, e := range c.Endpoints {
		kp, pub, err := scopedKey()
		if err != nil {
			return m, err
		}
		signers[e.Sender] = kp
		addEndpointSigner(full, e, pub)
	}
	noRev, err := accountLen(full, op)
	if err != nil {
		return m, err
	}
	if n := len(c.Endpoints); n > 0 {
		m.avg = (noRev - m.base + n - 1) / n
		m.max = max(m.max, m.avg)
	}
	if err := addRevocations(full, revocations); err != nil {
		return m, err
	}
	if m.account, err = accountLen(full, op); err != nil {
		return m, err
	}
	m.revBytes = m.account - noRev

	ukp, err := nkeys.CreateUser()
	if err != nil {
		return m, err
	}
	upub, err := ukp.PublicKey()
	if err != nil {
		return m, err
	}
	m.userSizes = map[string]int{}
	for _, e := range c.Endpoints {
		uc := jwt.NewUserClaims(upub)
		uc.SetScoped(true)
		uc.Name = e.Name
		uc.IssuerAccount = apub
		t, err := uc.Encode(signers[e.Sender])
		if err != nil {
			return m, err
		}
		m.userSizes[e.Sender] = len(t)
	}
	return m, nil
}

// fits is how many endpoints of size per fit limit after the base and the revocation bytes.
func fits(limit, base, revBytes, per int) int {
	if per <= 0 || limit-base-revBytes < 0 {
		return 0
	}
	return (limit - base - revBytes) / per
}

// MeasureEndpoints encodes the account JWT of c the way the issue path will (one scoped signing key per endpoint, Role
// the sender, the endpoint's full permissions as its template, plus revocations throwaway revocation entries) with
// throwaway keys, and reports its size, the cost of one endpoint and how many endpoints fit limit. limit <= 0 means
// DefaultMaxAccountJWT. The cost of an endpoint is measured by encoding one account with that endpoint alone, once for
// each distinct template. It is the dry run: the final signed JWT is the authority (CheckSignedAccountWrite).
func MeasureEndpoints(c *Compiled, revocations int, limit int) (EndpointSize, error) {
	m, err := measureEndpoints(c, revocations)
	if err != nil {
		return EndpointSize{}, err
	}
	if limit <= 0 {
		limit = DefaultMaxAccountJWT
	}
	return EndpointSize{
		Endpoints:      len(c.Endpoints),
		AccountBytes:   m.account,
		BaseBytes:      m.base,
		AvgPerEndpoint: m.avg,
		MaxPerEndpoint: m.max,
		Limit:          limit,
		Ceiling:        fits(limit, m.base, m.revBytes, m.avg),
		CeilingWorst:   fits(limit, m.base, m.revBytes, m.max),
		Revocations:    max(revocations, 0),
	}, nil
}

// SizeCheck measures what Compile's output needs on the wire and returns one Problem for each server
// whose account JWT limit the encoded account (with the revocations entries the apply must also write) exceeds, and
// one for each sender whose user JWT does not fit a server's connect line. With no servers it checks one server with
// the defaults, named "default". It never drops or trims anything to make it fit and the result is sorted by Entry.
//
// It is the dry-run estimate with throwaway keys. The final signed JWT is the authority: CheckSignedAccountWrite and
// CheckSignedUser run on the token that was really signed.
func SizeCheck(c *Compiled, revocations int, servers []ServerLimits) []Problem {
	if len(servers) == 0 {
		servers = []ServerLimits{{Server: "default"}}
	}
	m, err := measureEndpoints(c, revocations)
	if err != nil {
		return []Problem{{"size measure", err.Error()}}
	}
	revocations = max(revocations, 0)
	var ps []Problem
	for _, s := range servers {
		for _, e := range c.Endpoints {
			line := m.userSizes[e.Sender] + ConnectLineOverhead
			if limit := s.connectLine(); line > limit {
				ps = append(ps, Problem{
					fmt.Sprintf("sender %s, server %s", e.Sender, quote(s.Server)),
					fmt.Sprintf("its connect line would be %d bytes, over the %d byte limit (user JWT %d plus %d of options)",
						line, limit, m.userSizes[e.Sender], ConnectLineOverhead),
				})
			}
		}
		if limit := s.accountJWT(); m.account > limit {
			ps = append(ps, Problem{
				fmt.Sprintf("account %s, server %s", quote(c.Owner), quote(s.Server)),
				fmt.Sprintf("the account JWT with %d endpoints and %d revocation entries would be %d bytes, over the %d byte limit of server %s; about %d endpoints fit at this size: fewer exceptions, or fewer endpoints; an account holds one key per endpoint",
					len(c.Endpoints), revocations, m.account, limit, quote(s.Server), fits(limit, m.base, m.revBytes, m.avg)),
			})
		}
	}
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].Entry < ps[j].Entry })
	return ps
}

// CheckSignedAccountWrite checks the final signed account JWT of owner, from any account write (create, delete,
// reissue, revoke, migration step, apply), against each server's account JWT limit: the rule is one
// limit per server, and the message names the endpoints and revocation entries the token carries. One Problem for
// each server exceeded, the default server when none is given, nothing changed, sorted by Entry. This is the
// authority; the estimate of SizeCheck is only the dry run.
func CheckSignedAccountWrite(owner, token string, endpoints, revocations int, servers []ServerLimits) []Problem {
	if len(servers) == 0 {
		servers = []ServerLimits{{Server: "default"}}
	}
	return CheckAccountSize(owner, len(token), endpoints, revocations, servers)
}

// CheckAccountSize is CheckSignedAccountWrite for a record of the given size, such as one too large to be encoded.
func CheckAccountSize(owner string, size, endpoints, revocations int, servers []ServerLimits) []Problem {
	if len(servers) == 0 {
		servers = []ServerLimits{{Server: "default"}}
	}
	var ps []Problem
	for _, s := range servers {
		if limit := s.accountJWT(); size > limit {
			ps = append(ps, Problem{
				fmt.Sprintf("account %s, server %s", quote(owner), quote(s.Server)),
				fmt.Sprintf("the signed account JWT with %d endpoints and %d revocation entries is %d bytes, over the %d byte limit of server %s: fewer exceptions, or fewer endpoints; an account holds one key per endpoint",
					endpoints, revocations, size, limit, quote(s.Server)),
			})
		}
	}
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].Entry < ps[j].Entry })
	return ps
}
