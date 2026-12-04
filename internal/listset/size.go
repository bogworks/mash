package listset

import (
	"fmt"
	"sort"
)

// Size limits (REQ-007, REQ-008). They mirror internal/policy/budget.go, which this package does not import.
const (
	// DefaultMaxConnectLine is nats-server's default max_control_line, 4096 bytes. A user's JWT travels in the CONNECT
	// line together with the signature, name and options, so the whole line must fit.
	DefaultMaxConnectLine = 4096
	// ConnectLineOverhead is what the CONNECT line holds besides the user JWT: the signature, nkey, client name and
	// options. It is the headroom budget.go leaves between the server default and its UserJWTLimit (4096 - 3750 = 346
	// bytes), measured there against a 3,802 byte JWT that connects and a 3,838 byte one that fails (#179). A user
	// fits a server when its JWT size plus this overhead is at most the server's MaxConnectLine.
	ConnectLineOverhead = 346
	// DefaultMaxAccountJWT is the largest account claims nats-server accepts, 1 MiB: the jwt library's decoder cap
	// (jwt.MaxTokenSize), which the server applies to every account JWT whatever max_payload says. It is
	// budget.go's AccountJWTLimit.
	DefaultMaxAccountJWT = 1 << 20
)

// ServerLimits are the size limits of one NATS server. A zero limit means the default (DefaultMaxConnectLine,
// DefaultMaxAccountJWT).
type ServerLimits struct {
	Server         string
	MaxConnectLine int
	MaxAccountJWT  int
}

func (s ServerLimits) connectLine() int {
	if s.MaxConnectLine <= 0 {
		return DefaultMaxConnectLine
	}
	return s.MaxConnectLine
}

// accountJWT is the server's account JWT limit, never above the jwt decoder's fixed cap: a larger configured value
// cannot make the server decode a larger token.
func (s ServerLimits) accountJWT() int {
	if s.MaxAccountJWT <= 0 || s.MaxAccountJWT > DefaultMaxAccountJWT {
		return DefaultMaxAccountJWT
	}
	return s.MaxAccountJWT
}

// CheckSignedUser checks the final signed user JWT of sender against each server's connect line: the token's length
// plus ConnectLineOverhead must be at most the server's MaxConnectLine. It returns one Problem for each server that is
// exceeded, naming the real size, the overhead, the limit and the server. With no servers it checks one server with
// the defaults, named "default". It reads the token and nothing else: it never trims, merges or drops anything to
// make it fit, and the result is sorted by Entry. This, not SizeCheck, is the authority; the issue path calls it on the
// token it signed and refuses before sending.
func CheckSignedUser(sender, token string, servers []ServerLimits) []Problem {
	if len(servers) == 0 {
		servers = []ServerLimits{{Server: "default"}}
	}
	var ps []Problem
	for _, s := range servers {
		line := len(token) + ConnectLineOverhead
		if limit := s.connectLine(); line > limit {
			ps = append(ps, Problem{
				fmt.Sprintf("sender %s, server %s", sender, quote(s.Server)),
				fmt.Sprintf("its signed user JWT is %d bytes, which with %d bytes of connect options makes a connect line of %d bytes, over the %d byte limit of server %s: a shorter sender name",
					len(token), ConnectLineOverhead, line, limit, quote(s.Server)),
			})
		}
	}
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].Entry < ps[j].Entry })
	return ps
}
