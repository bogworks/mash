package policyapply

import (
	"encoding/json"
	"slices"
	"sort"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/listset"
)

// Candidate is a generation a server may hold: its number, compiled templates and the keys it revokes.
type Candidate struct {
	Generation uint64
	// Compiled is the group-keyed form (one template per owner group, role = group). Endpoints is the endpoint-keyed
	// form (one template per endpoint, role = sender). Exactly one of them is set.
	Compiled    *listset.Compiled
	Endpoints   *listset.CompiledEndpoints
	RevokedKeys []string
	// Signers maps each template's role (group or endpoint) to the public key of the scoped signing key expected for it. When
	// non-nil the JWT must carry exactly those scoped keys, each with its role and the template's
	// permissions, and no other signing key, scoped or plain. When nil, generations are told apart by role,
	// permissions and revocations alone, so a JWT with a different or an extra signer can be read as the generation:
	// that is for tests only. A caller in production MUST pass Signers; Run and Gate refuse a target without it.
	Signers map[string]string
	// Kept maps role (group or endpoint) -> public key of the scoped signing keys of other owners that the account JWT keeps beside this
	// owner's (the serve signer leaves them alone). When Kept is non-nil each must be present as a scoped signer
	// with its role as role, its role must not be a template of this candidate, and no key beyond Signers and Kept
	// may be present. A kept key missing, or with another role, fails the read.
	Kept map[string]string
	// Foreign maps public key -> ScopeKey of another tool's scoped signing keys that the account JWT carries unchanged
	// beside Signers and Kept (ADR 0204): scoped keys that are not owner group keys of mash's key store, whatever
	// their template. When non-nil each must be present, scoped, with exactly that scope (role, template and every other scope
	// field), and none is counted as a key beyond Signers and Kept. A foreign key never stands for a group of this
	// candidate: a foreign role equal to a template group is left out of the role lookup, and mash's key for that group
	// is found by Signers (when Signers is nil, two scoped keys under one role fail the read). A foreign key that is
	// also listed in Signers or Kept fails. When nil, a foreign key is a key beyond the expected ones and fails the
	// read when Signers is set.
	Foreign map[string]string
	// Plain are the plain (unscoped) signing keys the account JWT carries (PlainKeys): the configured account signing
	// key and any other issuer's key. They may be present beside Signers and Kept and are not counted as keys beyond
	// them. A plain key not listed still fails the read.
	Plain []string
	// RequiredPlain are plain signing keys that MUST be in the account JWT, unscoped: the configured account signing
	// key (signing.nk). Plain is derived from the JWT itself, so only this field catches a JWT that lost the key.
	RequiredPlain []string
}

// GenerationOf says which candidate the account JWT carries. The JWT carries no marker: a scoped signing key whose
// role is a template's role (the group "owner.group" of a Compiled template, the sender "owner.group.name" of an endpoint)
// carries that generation's Template.Permissions, and the revocation list holds every key the generation revokes. A
// scoped key for a group of another candidate that this one lacks must be absent. When several candidates match the
// first wins, so list the target first. A target equal in content to the previous generation therefore matches the
// previous JWT too: Gate tells them apart by the target's signed token (GateInput.TargetJWT). ok is false when the JWT does not decode or no candidate matches.
func GenerationOf(accountJWT string, candidates []Candidate) (gen uint64, ok bool) {
	claims, err := jwt.DecodeAccountClaims(accountJWT)
	if err != nil {
		return 0, false
	}
	return generationOfClaims(claims, candidates)
}

func generationOfClaims(claims *jwt.AccountClaims, candidates []Candidate) (uint64, bool) {
	for _, c := range candidates {
		if (c.Compiled != nil || c.Endpoints != nil) && matches(claims, c, candidates) {
			return c.Generation, true
		}
	}
	return 0, false
}

// scoped is a scoped signing key as found in the JWT.
type scoped struct{ key, perms string }

// roleTemplate is one template of a candidate: its role and its permissions.
type roleTemplate struct {
	role  string
	perms jwt.Permissions
}

// templatesOf lists the templates of c by role: the group of each Compiled template, or the sender of each endpoint.
func templatesOf(c Candidate) []roleTemplate {
	var out []roleTemplate
	if c.Compiled != nil {
		for _, t := range c.Compiled.Templates {
			out = append(out, roleTemplate{t.Group, t.Permissions})
		}
	}
	if c.Endpoints != nil {
		for _, e := range c.Endpoints.Endpoints {
			out = append(out, roleTemplate{e.Sender, e.Permissions})
		}
	}
	return out
}

// rolesOf lists the scoped signing keys of claims by role, leaving out the candidate's foreign keys.
func rolesOf(claims *jwt.AccountClaims, c Candidate) map[string][]scoped {
	roles := map[string][]scoped{}
	for k := range claims.SigningKeys {
		if _, foreign := c.Foreign[k]; foreign {
			continue
		}
		sc, _ := claims.SigningKeys.GetScope(k)
		if us, isUser := sc.(*jwt.UserScope); isUser && us != nil {
			roles[us.Role] = append(roles[us.Role], scoped{key: k, perms: canonPerms(us.Template.Permissions)})
		}
	}
	return roles
}

// pick is the scoped key of one role: the one at Signers[group] when Signers is set, else the only one.
func pick(list []scoped, signers map[string]string, group string) (scoped, bool) {
	if signers != nil {
		for _, s := range list {
			if s.key == signers[group] {
				return s, true
			}
		}
		return scoped{}, false
	}
	if len(list) != 1 {
		return scoped{}, false
	}
	return list[0], true
}

func matches(claims *jwt.AccountClaims, c Candidate, all []Candidate) bool {
	roles := rolesOf(claims, c)
	own := map[string]bool{}
	for _, t := range templatesOf(c) {
		own[t.role] = true
		got, has := pick(roles[t.role], c.Signers, t.role)
		if !has || got.perms != canonPerms(t.perms) {
			return false
		}
	}
	for pub, want := range c.Foreign {
		for _, k := range c.Signers {
			if k == pub {
				return false
			}
		}
		for _, k := range c.Kept {
			if k == pub {
				return false
			}
		}
		sc, _ := claims.SigningKeys.GetScope(pub)
		if sc == nil || ScopeKey(sc) != want {
			return false // a foreign key missing, plain, or with another scope
		}
	}
	for g, pub := range c.Kept {
		if own[g] {
			return false // a kept key never stands for a group of this candidate
		}
		sc, _ := claims.SigningKeys.GetScope(pub)
		if us, isUser := sc.(*jwt.UserScope); !isUser || us == nil || us.Role != g {
			return false // a kept signer missing, plain, or with another role
		}
	}
	for _, k := range c.RequiredPlain {
		if _, has := claims.SigningKeys[k]; !has {
			return false // the configured signing key is missing
		}
		if sc, _ := claims.SigningKeys.GetScope(k); sc != nil {
			return false // present but scoped: no longer the plain key
		}
	}
	n := len(claims.SigningKeys)
	for _, k := range c.Plain {
		if sc, _ := claims.SigningKeys.GetScope(k); sc == nil {
			if _, has := claims.SigningKeys[k]; has {
				n--
			}
		}
	}
	if c.Signers != nil && n != len(own)+len(c.Kept)+len(c.Foreign) {
		return false // a plain, a duplicate-role or any other signing key beyond the expected ones
	}
	for _, o := range all {
		for _, t := range templatesOf(o) {
			if len(roles[t.role]) > 0 && !own[t.role] {
				return false
			}
		}
	}
	for _, k := range c.RevokedKeys {
		if _, has := claims.Revocations[k]; !has {
			return false
		}
	}
	return true
}

// ScopeKey is a canonical form of a signing key's scope, for Candidate.Foreign: the scope as JSON with its permissions
// in canonPerms form. A nil scope (a plain key) is "".
func ScopeKey(sc jwt.Scope) string {
	if sc == nil {
		return ""
	}
	var perms string
	if us, ok := sc.(*jwt.UserScope); ok && us != nil {
		cp := *us
		perms = canonPerms(cp.Template.Permissions)
		cp.Template.Permissions = jwt.Permissions{}
		sc = &cp
	}
	b, err := json.Marshal(sc)
	if err != nil {
		return "unmarshalable:" + err.Error()
	}
	return string(b) + perms
}

// canonPerms is a canonical JSON form of a permission set, independent of line order and of nil versus empty.
func canonPerms(p jwt.Permissions) string {
	norm := func(l jwt.StringList) []string {
		out := slices.Clone([]string(l))
		if out == nil {
			out = []string{}
		}
		slices.Sort(out)
		return out
	}
	type perm struct {
		Allow []string `json:"allow"`
		Deny  []string `json:"deny"`
	}
	v := struct {
		Pub  perm                    `json:"pub"`
		Sub  perm                    `json:"sub"`
		Resp *jwt.ResponsePermission `json:"resp"`
	}{
		Pub:  perm{norm(p.Pub.Allow), norm(p.Pub.Deny)},
		Sub:  perm{norm(p.Sub.Allow), norm(p.Sub.Deny)},
		Resp: p.Resp,
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// PlainKeys is every plain (unscoped) signing key of claims, sorted: the keys mash carries unchanged.
func PlainKeys(claims *jwt.AccountClaims) []string {
	if claims == nil {
		return nil
	}
	var out []string
	for _, k := range claims.SigningKeys.Keys() {
		if sc, _ := claims.SigningKeys.GetScope(k); sc == nil {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}
