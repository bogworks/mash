package listset

import (
	"slices"
	"sort"

	"github.com/nats-io/jwt/v2"

	"github.com/bogworks/mash/internal/store"
)

// Tag names, the deny sentinel and the template layout (fixed by the contract, section 7; ADR 0102).
//
// A tag value is the address without its owner part, "group.instance", lower case: the owner is the account's and sits as
// a literal in every template line, so no tag can name an address outside the owner (INV-005) and a tag is as short as
// the naming grammar allows (REQ-008's size limit). Without rules (shape A) one allow tag expands in every verb's line, so an
// exception costs one tag across mail, prompt, status and heartbeat. Under a policy an exception covers mail and prompt
// only (see exceptionLines).
const (
	// AllowTag is the tag name of an allow entry: allow:<group>.<instance>.
	AllowTag = "allow"
	// DenyTag is the tag name of a deny entry: deny:<group>.<instance>.
	DenyTag = "deny"
	// NoDenyValue is the deny sentinel's value. It expands to agents.<verb>.<owner>._none, a four-token subject, never
	// the five tokens of an address; "_none" is also no part the naming grammar allows (a part starts with a letter),
	// so the sentinel addresses nothing and can never become an address.
	NoDenyValue = "_none"
	// NoDenyTag is the deny tag every user of a deny key carries when it has no real deny entry.
	NoDenyTag = DenyTag + ":" + NoDenyValue

	nameFn = "{{name()}}"
	allowT = "{{tag(" + AllowTag + ")}}"
	denyT  = "{{tag(" + DenyTag + ")}}"
)

// Compiled is the output of Compile: one scoped-key template per group that has a sender, and one user per
// sender. A user is modelled as its tags and nothing else: Permissions is the claims a user JWT must NOT carry (NATS
// refuses a permission list on a user signed by a scoped key), kept here so Check can refuse a user that has one.
type Compiled struct {
	Owner     string
	Templates []Template // sorted by Group
	Users     []User     // sorted by Sender
}

// Template is the permission template on the scoped signing key of one group.
type Template struct {
	// Group is "owner.group".
	Group       string
	Permissions jwt.Permissions
}

// User is the claims of one sender's user JWT that mash sets.
type User struct {
	// Sender is the three-part address.
	Sender string
	// Name is the JWT name claim, the sender's instance part. The template's {{name()}} expands to it.
	Name string
	// Tags are the lower-case tags, sorted.
	Tags []string
	// Permissions must stay empty: a user signed by a scoped key carries only tags.
	Permissions jwt.UserPermissionLimits
}

// Compile validates ls, derives the templates and tags, and checks its own output with Check. On any error it
// returns nil and the error: a *ValidationError, or a *CheckError.
func Compile(ls ListSet) (*Compiled, error) {
	m, err := validate(ls)
	if err != nil {
		return nil, err
	}
	c := build(m)
	if err := Check(ls, c); err != nil {
		return nil, err
	}
	return c, nil
}

// build derives the templates and tags of a validated model. It does not check them; DryRun uses it to collect the
// refusals of Check and SizeCheck together.
func build(m *model) *Compiled {
	c := &Compiled{Owner: m.owner}

	// A deny key is a group whose template carries deny lines and whose users all carry a deny tag. Under a policy (a
	// list set with rules, one lowered from a group file) every group with a sender is one, from the first issue: a
	// first deny exception then changes only its sender's tags, never a template or another user's tags, so no
	// other credential is re-issued. Without rules (shape A) a group is a deny key only when one of its senders has a deny.
	policy := len(m.rules) > 0
	denyKey := map[string]bool{}
	for _, s := range m.senders {
		if policy || len(s.deny) > 0 {
			denyKey[s.addr.groupKey()] = true
		}
	}
	groups := map[string]address{}
	for _, s := range m.senders {
		groups[s.addr.groupKey()] = s.addr
	}
	names := make([]string, 0, len(groups))
	for g := range groups {
		names = append(names, g)
	}
	sort.Strings(names)
	for _, g := range names {
		a := groups[g]
		c.Templates = append(c.Templates, Template{Group: g, Permissions: template(m, a.owner, a.group, denyKey[g])})
	}

	for _, s := range m.senders {
		var tags []string
		for _, a := range s.allow {
			tags = append(tags, AllowTag+":"+a.tail())
		}
		for _, d := range s.deny {
			tags = append(tags, DenyTag+":"+d.tail())
		}
		if denyKey[s.addr.groupKey()] && len(s.deny) == 0 {
			tags = append(tags, NoDenyTag)
		}
		sort.Strings(tags)
		c.Users = append(c.Users, User{Sender: s.addr.String(), Name: s.addr.instance, Tags: tags})
	}
	return c
}

// template builds the permission template of group owner.group.
//
// Publish allow: the owner line of each shared publish verb; the literal line of each group rule (agents.<verb>.<owner>.<to
// group>.*, or .*.* for a rule to every group); the tag lines (exceptionLines: every verb without rules, mail and prompt under a policy); the fixed lines. Subscribe
// allow: the owner line of heartbeat when shared; the heartbeat tag line without rules; the fixed lines. Deny lines exist only
// when the key is a deny key (withDeny: a sender of the group has a deny entry, or the list set has rules), only for shared verbs and verbs a group rule allows: a deny beats an allow, and a closed verb has no
// owner line to take an address from.
//
// The fixed lines name the sender through {{name()}} and the key's own owner and group, never through a tag: the
// sender's own heartbeat, its inbox stream and consumer, its reply prefix, its own prompt and status subjects, the
// directory and its lease.
func template(m *model, owner, group string, withDeny bool) jwt.Permissions {
	g := owner + "." + group
	selfSubj := func(v Verb) string { return "agents." + v.subject() + "." + g + "." + nameFn }
	var pub, sub, pubDeny, subDeny []string
	for _, v := range []Verb{Mail, Prompt, Status} {
		if m.shared(g, v) {
			pub = append(pub, "agents."+v.subject()+"."+g+".*")
		}
		// The group rules add literal lines, the same mechanism as the shared-group line above.
		for _, l := range m.ruleLines(g, v) {
			if !slices.Contains(pub, l) {
				pub = append(pub, l)
			}
		}
		a, d := exceptionLines(m, owner, g, v, withDeny)
		pub = append(pub, a...)
		pubDeny = append(pubDeny, d...)
	}
	if m.shared(g, Heartbeat) {
		sub = append(sub, "agents.hb."+g+".*")
	}
	for _, l := range m.ruleLines(g, Heartbeat) {
		if !slices.Contains(sub, l) {
			sub = append(sub, l)
		}
	}
	a, d := exceptionLines(m, owner, g, Heartbeat, withDeny)
	sub = append(sub, a...)
	subDeny = append(subDeny, d...)

	flat := owner + "_" + group + "_" + nameFn
	pub = append(pub, fixedPub(selfSubj(Heartbeat), PolicySubject(owner), owner, flat)...)
	sub = append(sub,
		"_INBOX."+owner+"."+flat+".>",
		selfSubj(Prompt),
		selfSubj(Status),
		"$SRV.>",
	)

	var p jwt.Permissions
	p.Pub.Allow.Add(pub...)
	p.Pub.Deny.Add(pubDeny...)
	p.Sub.Allow.Add(sub...)
	p.Sub.Deny.Add(subDeny...)
	return p
}

// PolicySubject is the subject of the policy responder of owner: "agents.policy.<owner>". Every sender may publish
// to it, so `mash policy show` and `mash policy explain` can ask it; the answer returns on the sender's own _INBOX
// prefix. It has three tokens, so it is no address subject and no reach.
func PolicySubject(owner string) string { return "agents.policy." + owner }

// fixedPub is the part of a sender's publish allow list that names only the sender itself and the shared plumbing:
// its heartbeat, replies, the service API, and the JetStream and KV subjects of its own inbox, the directory and its
// lease, and the owner's policy responder. hb is the sender's own heartbeat subject, policy the responder's subject and flat its flat key (owner_group_instance).
// owner is the sender's SAP owner: replies are bound to _INBOX.<owner>.>, as internal/admin binds them to it. The lines and their order
// are those of internal/admin fixedPubKeyed (the unexported source); this copy lets the template name the sender
// through {{name()}}. It never names another address's inbox, stream or consumer (REQ-001), and has no tag.
func fixedPub(hb, policy, owner, flat string) []string {
	inbox := "inbox-" + flat
	dir := "KV_" + store.DirectoryBucket
	lease := "KV_" + store.LeaseBucket
	return []string{
		hb,
		policy,
		"_INBOX." + owner + ".>", // replies (SAP prompt chunks, $SRV answers) go to inboxes of its own SAP owner only (the owner here)
		"$SRV.>",
		"$JS.API.INFO",
		"$JS.API.STREAM.INFO." + inbox,
		"$JS.API.CONSUMER.INFO." + inbox + "." + store.Consumer,
		"$JS.API.CONSUMER.MSG.NEXT." + inbox + "." + store.Consumer,
		"$JS.ACK." + inbox + "." + store.Consumer + ".>",
		"$JS.API.DIRECT.GET." + inbox,
		"$JS.API.DIRECT.GET." + inbox + ".>",
		"$JS.API.STREAM.INFO." + dir,
		"$JS.API.DIRECT.GET." + dir + ".>",
		"$JS.API.STREAM.INFO." + lease,
		"$KV." + store.LeaseBucket + "." + flat,
		"$JS.API.DIRECT.GET." + lease + ".$KV." + store.LeaseBucket + "." + flat,
	}
}
