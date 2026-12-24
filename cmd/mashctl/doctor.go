package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/apply"
	"github.com/bogworks/mash/internal/cellwidth"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
	"github.com/bogworks/mash/internal/storedmsg"
)

// doctorUsage is the text of `mashctl doctor --help`.
const doctorUsage = `Usage: mashctl doctor [--strict] [--audit-users] [--json]

Check the server, mash's storage on it and every endpoint's records,
and say how to fix what is wrong.
It changes nothing.

options:
  --strict       exit 1 on a warning too
  --audit-users  fail if a user connected to the mash account was not
                 issued by mashctl; use it to check who is connected
                 now (--strict does not do this)
  --json         print the result as JSON

exit codes:
  0  no problem (and, with --strict, no warning)
  1  a problem was found
  2  the command line was wrong, or the server URL is a plain nats://
     one that is refused for TLS; nothing was attempted

Example: mashctl doctor
`

var doctorSpec = epSpec{name: "doctor", verb: "doctor", flags: []string{"--strict", "--audit-users"}, min: 0, max: 0, offline: true}

// The states of a check.
const (
	stateOK   = "ok"
	stateWarn = "warn"
	stateFail = "fail"
	stateSkip = "skip" // a row that could not run because an earlier one failed
)

// doctorCheck is one line of the report: the text form and one object of the JSON.
type doctorCheck struct {
	Name   string  `json:"name"`
	State  string  `json:"state"`
	Detail string  `json:"-"` // printed as "detail": null when empty (MarshalJSON)
	Fix    *string `json:"fix"`
}

// doctorCheckJSON is the wire form of a doctorCheck: the detail is null when empty, so an unset field is never "".
type doctorCheckJSON struct {
	Name   string  `json:"name"`
	State  string  `json:"state"`
	Detail *string `json:"detail"`
	Fix    *string `json:"fix"`
}

func (c doctorCheck) MarshalJSON() ([]byte, error) {
	w := doctorCheckJSON{Name: c.Name, State: c.State, Fix: c.Fix}
	if c.Detail != "" {
		w.Detail = &c.Detail
	}
	return json.Marshal(w)
}

func (c *doctorCheck) UnmarshalJSON(b []byte) error {
	var w doctorCheckJSON
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*c = doctorCheck{Name: w.Name, State: w.State, Fix: w.Fix}
	if w.Detail != nil {
		c.Detail = *w.Detail
	}
	return nil
}

// doctorReport is what `mashctl doctor --json` prints.
type doctorReport struct {
	Problems int           `json:"problems"`
	Warnings int           `json:"warnings"`
	Checks   []doctorCheck `json:"checks"`

	global cliframe.Global // the flags the commands a hint names must keep
}

// cmd is the command words followed by the global flags the person gave. --json is left out: the fix of a check is the
// same text in both forms.
func (r *doctorReport) cmd(words ...string) string {
	return strings.Join(runAgain(r.global, false, words...), " ")
}

func (r *doctorReport) add(name, state, detail, fix string) {
	c := doctorCheck{Name: name, State: state, Detail: detail}
	if fix != "" {
		c.Fix = &fix
	}
	r.Checks = append(r.Checks, c)
	switch state {
	case stateFail:
		r.Problems++
	case stateWarn:
		r.Warnings++
	}
}

// doctorRows are the rows in the order they are printed, and what each needs when it is skipped.
var doctorRows = []struct{ name, needs string }{
	{"config", ""}, {"server", "needs the config"}, {"sign-in", "needs the server"},
	{"storage", "needs sign-in"}, {"endpoints", "needs the storage"}, {"keys", "needs sign-in"},
}

// complete makes every row appear, in order: a row that did not run is skip, with what it needs.
func (r *doctorReport) complete() {
	have := map[string]doctorCheck{}
	for _, c := range r.Checks {
		have[c.Name] = c
	}
	r.Checks = r.Checks[:0:0]
	for _, row := range doctorRows {
		if c, ok := have[row.name]; ok {
			r.Checks = append(r.Checks, c)
			continue
		}
		r.Checks = append(r.Checks, doctorCheck{Name: row.name, State: stateSkip, Detail: row.needs})
	}
}

// doctorWord is how the text form says a state.
func doctorWord(s string) string {
	switch s {
	case stateFail:
		return "FAIL"
	case stateWarn:
		return "warn"
	case stateSkip:
		return "skip"
	}
	return "ok"
}

// summary is the line under the checks: "No problems.", "1 problem, 2 warnings.", "No problems, 1 warning.".
func (r doctorReport) summary() string {
	p := "No problems"
	if r.Problems > 0 {
		p = count(r.Problems, "problem")
	}
	end := p + "."
	if r.Warnings > 0 {
		end = p + ", " + count(r.Warnings, "warning") + "."
	}
	if r.Problems > 0 {
		return end
	}
	skipped := 0
	for _, c := range r.Checks {
		if c.State == stateSkip {
			skipped++
		}
	}
	switch {
	case skipped == 1:
		end += " 1 check was skipped."
	case skipped > 1:
		end += fmt.Sprintf(" %d checks were skipped.", skipped)
	}
	return end
}

// hint is the fix of the first problem, or with no problem the first warning ("" when that one names none).
func (r doctorReport) hint() string {
	st := stateWarn
	if r.Problems > 0 {
		st = stateFail
	}
	for _, c := range r.Checks {
		if c.State == st {
			if c.Fix != nil {
				return *c.Fix
			}
			return "" // the first problem (or warning) has no command that fixes it: no hint
		}
	}
	return ""
}

// writeText prints every row, then a blank line and the count, on w; the one hint goes to hintW (stderr at a shell:
// every hint line does, whatever stream the rest uses).
func (r doctorReport) writeText(w, hintW io.Writer) {
	for _, c := range r.Checks {
		// a detail of several lines continues under the detail column (11 + 6)
		// and folds at the 63 columns that are left of the name and state columns
		detail := strings.ReplaceAll(cliframe.FoldAt(c.Detail, detailWidth, ""), "\n", "\n"+strings.Repeat(" ", 17))
		fmt.Fprintln(w, strings.TrimRight(fmt.Sprintf("%-11s%-6s%s", c.Name, doctorWord(c.State), detail), " "))
	}
	fmt.Fprintf(w, "\n%s\n", r.summary())
	if h := r.hint(); h != "" {
		line := "hint: " + h
		if cliframe.ProseHint(h) { // prose folds; a command to paste stays on one line, as in cliframe.Report
			line = cliframe.Fold(line)
		}
		fmt.Fprintln(hintW, line)
	}
}

// runDoctor is `mashctl doctor`: it runs the checks in order, a failed check stopping the ones that depend on it, and
// changes nothing.
func runDoctor(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	in, err := parseEpInput(doctorSpec, args, g)
	jsonOut := in.json || g.JSON
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, err, jsonRequested(args))
	}
	rep := doctorReport{Checks: []doctorCheck{}, global: g}
	doctorChecks(&rep, env, lookup, in.flags["--audit-users"])
	rep.complete()
	if jsonOut {
		writeJSON(stdout, rep)
	} else {
		rep.writeText(stdout, stderr)
	}
	if rep.Problems > 0 || (in.flags["--strict"] && rep.Warnings > 0) {
		return 1
	}
	return 0
}

// oneLine is a message as one cleaned line without mash's own prefixes.
func oneLine(s string) string {
	s = strings.SplitN(s, "\n", 2)[0]
	for _, p := range []string{"mashctl: ", "mash: "} {
		s = strings.TrimPrefix(s, p)
	}
	return config.Clean(s)
}

// doctorChecks runs the six checks and adds each result to rep.
func doctorChecks(rep *doctorReport, env func(string) string, lookup config.Lookup, auditUsers bool) {
	// 1. config
	cfg, err := loadCtlConfig(env, lookup, true)
	why := ""
	fix := setupFix
	switch {
	case err != nil:
		why = oneLine(err.Error())
	case notSetUp(cfg):
		why = "mash is not set up here"
	case cfg.URL == "":
		why = "no server is configured"
	case cfg.Owner == "":
		why = notSetUpErr(cfg, false).Msg
	case cfg.AdminCreds == "":
		why = "no admin_creds in the configuration"
	}
	if why != "" {
		rep.add("config", stateFail, why, fix)
		return
	}
	rep.add("config", stateOK, "", "")

	// 2. server: the first one listed answers over TLS
	var servers []string
	for _, s := range strings.Split(cfg.URL, ",") {
		if s = strings.TrimSpace(s); s != "" {
			servers = append(servers, s)
		}
	}
	bad := natsauth.MalformedUserinfo(cfg.URL) // the server or the reason may be a piece of a password
	// Every entry of the list is judged, and the whole list at once, never one entry: a piece of a password with a comma
	// in it would be named as a host. Nothing is dialed after a refusal.
	if _, _, err := natsauth.RequireTLS(cfg.URL, cfg.SkipEncryption); err != nil {
		why, hint := serverAddrWords(err)
		if why == "" {
			why = strings.TrimPrefix(err.Error(), "mash: ") // in full
			if bad {
				hint = "mashctl status"
			}
		}
		rep.add("server", stateFail, why, hint)
		return
	}
	why, kept := probeServer(cfg, servers[0])
	shown := maskURL(servers[0])
	if bad {
		shown = hiddenServer(cfg.URL, 0, len(servers))
		if why != "" {
			why = natsauth.HiddenReason
			if kept != "" {
				why = kept
			}
		}
	}
	if why != "" {
		rep.add("server", stateFail, why, "")
		return
	}
	rep.add("server", stateOK, shown, "")

	// 3. sign-in: the admin credentials connect
	adm, ctx, closeAdmin, err := ctl.OpenAdmin("mashctl", cfg, env)
	if err != nil {
		msg := oneLine(err.Error())
		rep.add("sign-in", stateFail, msg, setupFix)
		return
	}
	defer closeAdmin()
	rep.add("sign-in", stateOK, "", "")

	// 4. storage, then 5. endpoints (which read what storage found)
	if snap, ok := doctorStorage(rep, ctx, adm, cfg); ok {
		cancelled, err := cancelledRecords(ctx, adm, cfg, env, snap.Records)
		doctorEndpoints(rep, snap, noneUsable(ctx, adm, snap), cancelled, err)
	}

	// 6. keys
	doctorKeys(rep, ctx, adm, cfg, env, auditUsers)
}

// probeServer connects to one server, with the TLS settings of the configuration and no credentials. A server that
// answers, or that refuses the connection for want of credentials, is up; the reason a server is not is returned, and
// again as kept when it is mash's own text or a local file's, which hold no part of the address.
func probeServer(cfg config.Config, server string) (why, kept string) {
	tlsReq, _, err := natsauth.RequireTLS(server, cfg.SkipEncryption)
	if err != nil {
		why = oneLine(err.Error())
		if serverAddrErr(err) != nil { // it names the entry, which may be a piece of a password
			return why, ""
		}
		return why, why
	}
	return probe(cfg, server, tlsReq)
}

func probe(cfg config.Config, server string, tlsReq []nats.Option) (why, kept string) {
	opts := append(append(natsauth.TLSOptions(cfg.TLSCA, cfg.TLSCert, cfg.TLSKey), tlsReq...),
		nats.Name("mashctl-doctor"), nats.NoReconnect(), nats.IgnoreDiscoveredServers(), nats.Timeout(statusDeadline))
	nc, err := nats.Connect(server, opts...)
	if err == nil {
		nc.Close()
		return "", ""
	}
	if natsauth.Refused(err) {
		return "", ""
	}
	if isUnreachable(err) || strings.Contains(err.Error(), "no servers available") {
		// the kept text names no address: it is shown when the address may hold a password
		return (&natsauth.ServerSilentError{URL: maskURL(server)}).Error(), serverSilent
	}
	if ferr := natsauth.CheckTLSFiles(cfg.TLSCA, cfg.TLSCert, cfg.TLSKey); ferr != nil {
		kept = oneLine(ferr.Error())
	}
	return oneLine(config.RedactErr(natsauth.NoServersHint(natsauth.TLSHint(err)), server).Error()), kept
}

// bucketStatus is the byte cap and use of one bucket.
func bucketStatus(ctx context.Context, js jetstream.JetStream, name string) (cap int64, used uint64, err error) {
	kv, err := js.KeyValue(ctx, name)
	if err != nil {
		return 0, 0, err
	}
	st, err := kv.Status(ctx)
	if err != nil {
		return 0, 0, err
	}
	if bs, ok := st.(*jetstream.KeyValueBucketStatus); ok {
		cap = bs.StreamInfo().Config.MaxBytes
	}
	return cap, st.Bytes(), nil
}

// doctorStorage is the storage check: the buckets exist, the directory and lease buckets are not capped below what the
// configuration says and are not nearly full, and the lease bucket is hardened. It returns the snapshot the endpoints
// check reads, and false when there is none.
func doctorStorage(rep *doctorReport, ctx context.Context, adm *admin.Admin, cfg config.Config) (admin.AuditSnapshot, bool) {
	fail := func(detail string) (admin.AuditSnapshot, bool) {
		rep.add("storage", stateFail, detail, setupFix)
		return admin.AuditSnapshot{}, false
	}
	var fails, warns []string
	missing, err := adm.MissingBuckets(ctx)
	if err != nil {
		return fail(oneLine(admin.RewordUnavailable(err.Error())))
	}
	core := false
	for _, b := range missing {
		if b == store.DirectoryBucket || b == store.LeaseBucket {
			core = true
			fails = append(fails, "the "+config.Clean(b)+" bucket is missing")
		} else {
			warns = append(warns, "the "+config.Clean(b)+" bucket is missing")
		}
	}
	if core {
		return fail(strings.Join(fails, "; "))
	}
	snap, err := adm.Audit(ctx)
	if err != nil {
		return fail(oneLine(admin.RewordUnavailable(err.Error())))
	}
	switch {
	case snap.LeaseRollup:
		fails = append(fails, "the "+store.LeaseBucket+" bucket allows rollup writes")
	case snap.LeaseError != "":
		fails = append(fails, "the "+store.LeaseBucket+" bucket's configuration could not be read: "+oneLine(snap.LeaseError))
	}
	js, err := jetstream.New(adm.Conn())
	if err != nil {
		return fail(oneLine(err.Error()))
	}
	for _, b := range []struct {
		name       string
		configured int64
	}{{store.DirectoryBucket, cfg.Limits.DirectoryMaxBytes}, {store.LeaseBucket, cfg.Limits.LeaseMaxBytes}} {
		capBytes, used, err := bucketStatus(ctx, js, b.name)
		if err != nil {
			return fail(oneLine(admin.RewordUnavailable(err.Error())))
		}
		switch {
		case capBytes > 0 && b.configured > 0 && capBytes < b.configured:
			warns = append(warns, fmt.Sprintf("the %s bucket's cap is %s, below the configured %s", b.name, sizeText(capBytes), sizeText(b.configured)))
		case capBytes > 0 && used*100 >= uint64(capBytes)*store.InboxNearFullPercent:
			warns = append(warns, fmt.Sprintf("the %s bucket is %d%% full (%s of %s)", b.name, used*100/uint64(capBytes), sizeText(int64(used)), sizeText(capBytes)))
		}
	}
	switch {
	case len(fails) > 0:
		rep.add("storage", stateFail, strings.Join(append(fails, warns...), "; "), setupFix)
	case len(warns) > 0:
		rep.add("storage", stateWarn, strings.Join(warns, "; "), setupFix)
	default:
		rep.add("storage", stateOK, "", "")
	}
	return snap, true
}

// finding is one thing the endpoints or keys check found: a sentence and the command that fixes it.
type finding struct {
	text, fix string
	own       bool // the text starts a line of its own (and a text of several lines ends one): no "; " joins it
}

// dotted is the address a flat key names, else the key cleaned.
func dotted(flat string) string {
	if a, err := sap.AddressFromFlat(flat); err == nil {
		return a.String()
	}
	return config.Clean(flat)
}

// names lists up to three of names, then "and N more".
func names(list []string) string {
	if len(list) > 3 {
		return strings.Join(list[:3], ", ") + fmt.Sprintf(" and %d more", len(list)-3)
	}
	return strings.Join(list, ", ")
}

// keyLines lists, each whole on a line of its own after a newline, the one line for the keyless connections (when
// there are any) and then the keys, three lines at most, then "and N more". N counts the remaining users, not lines:
// every key not shown is one user (the keyless line comes first, so it is always shown).
func keyLines(keys []string, keyless int) string {
	var lines []string
	if keyless > 0 {
		lines = append(lines, keylessLine(keyless))
	}
	room := 3 - len(lines)
	for _, k := range keys[:min(room, len(keys))] {
		lines = append(lines, shownKey(k))
	}
	out := "\n" + strings.Join(lines, "\n")
	if len(keys) > room {
		out += fmt.Sprintf("\nand %d more", len(keys)-room)
	}
	return out
}

// notUserKey is what a connected user's key is shown as when the server's value is not a user key.
const notUserKey = "(not a user key)"

// shownKey is a key the server reported, for the terminal: as given when it is a public user key, else a placeholder.
// The value is the server's, so it is never echoed unless it parses.
func shownKey(k string) string {
	if nkeys.IsValidPublicUserKey(k) {
		return k
	}
	return notUserKey
}

// plural picks the verb form for n things: "1 inbox has", "2 inboxes have".
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// addFindings adds one check from its findings: fail when any of fails, else warn when any of warns, else ok with
// okDetail. The detail is the sentences joined, failures first; the fix is the first one's.
func addFindings(rep *doctorReport, name, okDetail string, fails, warns []finding) {
	all := append(slices.Clone(fails), warns...)
	if len(all) == 0 {
		rep.add(name, stateOK, okDetail, "")
		return
	}
	var detail strings.Builder
	fix := ""
	prevOwn := false
	for i, f := range all {
		if i > 0 {
			if f.own || prevOwn {
				detail.WriteString("\n")
			} else {
				detail.WriteString("; ")
			}
		}
		detail.WriteString(f.text)
		prevOwn = f.own
		if fix == "" {
			fix = f.fix
		}
	}
	state := stateWarn
	if len(fails) > 0 {
		state = stateFail
	}
	rep.add(name, state, detail.String(), fix)
}

// noneUsable is why no record of snap is usable, "" when one is, or when the issue record has a signed entry of an
// endpoint: then the records were signed, and those that are bad now are damaged. It is "" too when the issue record
// cannot be read: the bad records are named, and nothing says that they were never signed.
func noneUsable(ctx context.Context, adm *admin.Admin, snap admin.AuditSnapshot) string {
	why := snap.NoneUsable(adm.Conn().ConnectedServerVersion())
	if why == "" {
		return ""
	}
	recs, _, err := adm.Issued(ctx)
	if err != nil || slices.ContainsFunc(recs, func(r store.Issued) bool { return r.Kind == store.IssuedEndpoint }) {
		return ""
	}
	return why
}

// doctorEndpoints is the endpoints check: every directory record has an inbox and every inbox a record, no inbox lost
// mail unread, no inbox is nearly full, the retired-name bucket has room and no unfinished retirement, no record names a
// cancelled key, and the issue record has room. unusable is the one line that says why no record is usable, "" to name the
// bad ones; cancelled is what cancelledRecords found and unchecked why it could not look at all of them.
func doctorEndpoints(rep *doctorReport, snap admin.AuditSnapshot, unusable string, cancelled []string, unchecked error) {
	a := buildAudit(snap)
	var fails, warns []finding

	var bad, orphan, noInbox, lost, pending, otherRetired []string
	var otherRetiredErr string
	for _, p := range a.Problems {
		switch {
		case p.What == "record":
			bad = append(bad, dotted(p.Item))
		case p.What == "inbox":
			lost = append(lost, dotted(p.Item))
		case p.What == "retired" && strings.HasPrefix(p.Error, "pending retired marker"):
			pending = append(pending, dotted(p.Item))
		case p.What == "retired":
			otherRetired = append(otherRetired, dotted(p.Item))
			if otherRetiredErr == "" {
				otherRetiredErr = oneLine(p.Error)
			}
		}
	}
	for _, s := range a.Orphans.Streams {
		orphan = append(orphan, dotted(strings.TrimPrefix(s.Stream, sap.InboxStream(""))))
	}
	for _, r := range a.Records {
		if !r.Inbox.Present {
			noInbox = append(noInbox, r.Address)
		}
	}
	show := func(first string) string { return rep.cmd("mashctl endpoint show", first) }
	if unusable != "" {
		fails = append(fails, finding{unusable, "", false})
	} else if n := len(bad); n > 0 {
		fails = append(fails, finding{fmt.Sprintf("%s unreadable: %s", count(n, "endpoint record")+" "+plural(n, "is", "are"), names(bad)), rep.cmd("mashctl endpoint list"), false})
	}
	if n := len(orphan); n > 0 {
		fails = append(fails, finding{fmt.Sprintf("%s no endpoint record: %s", count(n, "inbox")+" "+plural(n, "has", "have"), names(orphan)), show(orphan[0]), false})
	}
	if n := len(noInbox); n > 0 {
		what := noInbox[0] + " has no inbox, so it cannot receive mail"
		if n > 1 {
			what = fmt.Sprintf("%s have no inbox, so they cannot receive mail: %s", count(n, "endpoint record"), names(noInbox))
		}
		fails = append(fails, finding{what, rep.cmd("mashctl endpoint delete", noInbox[0]), false})
	}
	if n := len(lost); n > 0 {
		fails = append(fails, finding{fmt.Sprintf("%s lost mail unread: %s", count(n, "inbox")+" "+plural(n, "has", "have"), names(lost)), rep.cmd("mashctl endpoint inbox", lost[0]), false})
	}
	if n := len(pending); n > 0 {
		fails = append(fails, finding{fmt.Sprintf("%s not finished: %s", count(n, "retirement")+" "+plural(n, "is", "are"), names(pending)), rep.cmd("mashctl endpoint delete", pending[0]), false})
	}
	// A removal that found the list of retired names full, or a reissue that was stopped, leaves its record with a
	// cancelled key. One with a pending marker is named above.
	cancelled = slices.DeleteFunc(slices.Clone(cancelled), func(a string) bool { return slices.Contains(pending, a) })
	if n := len(cancelled); n > 0 {
		fails = append(fails, finding{fmt.Sprintf("the %s of %s cancelled: %s\nrun the stopped delete or reissue again", plural(n, "key", "keys"), count(n, "endpoint")+" "+plural(n, "is", "are"), names(cancelled)), "", true})
	}
	if unchecked != nil {
		fails = append(fails, finding{"cancelled keys were not checked: " + admin.RewordUnavailable(oneLine(unchecked.Error())), "", true})
	}
	if n := len(otherRetired); n > 0 {
		fails = append(fails, finding{fmt.Sprintf("retired-name bucket: %s", otherRetiredErr), "", false})
	}
	var near []string
	for _, r := range a.Records {
		if inboxNote(r.Key, r.Inbox) != "" {
			near = append(near, r.Address)
		}
	}
	if n := len(near); n > 0 {
		warns = append(warns, finding{fmt.Sprintf("%s %d%% full or more: %s", count(n, "inbox")+" "+plural(n, "is", "are"), int(store.InboxNearFullPercent), names(near)), "mashctl limits apply " + near[0], false})
	}
	if rt := a.Retired; rt != nil && rt.Alarm {
		warns = append(warns, finding{fmt.Sprintf("the retired-name bucket is %.0f%% full", rt.PercentUsed), "", false})
	}
	if retiredAlarm(snap.IssuedBytes, snap.IssuedMaxBytes) {
		warns = append(warns, finding{fmt.Sprintf("the issue record is %.0f%% full", float64(snap.IssuedBytes)*100/float64(snap.IssuedMaxBytes)), "", false})
	}
	if n := len(a.Orphans.Leases); n > 0 {
		var keys []string
		for _, l := range a.Orphans.Leases {
			keys = append(keys, dotted(l.Key))
		}
		warns = append(warns, finding{fmt.Sprintf("%s no endpoint record: %s", count(n, "lease")+" "+plural(n, "has", "have"), names(keys)), show(keys[0]), false})
	}
	okDetail := fmt.Sprintf("%s, %s", count(len(a.Records), "record"), count(len(snap.Streams), "inbox"))
	addFindings(rep, "endpoints", okDetail, fails, warns)
	if n := a.NoNames; n > 0 { // no finding: nobody can do anything about them
		c := &rep.Checks[len(rep.Checks)-1]
		c.Detail += fmt.Sprintf("; %d %s with a name that no endpoint can have %s no harm", n, plural(n, "entry", "entries"), plural(n, "does", "do"))
	}
}

// cancelledRecords is the addresses of the records whose key the account's JWT cancels, on any server, and that were not
// given a later credential for it. An error means that it could not look at all of them. Without system credentials it
// looks at none and says nothing: the keys check does.
func cancelledRecords(ctx context.Context, adm *admin.Admin, cfg config.Config, env func(string) string, recs []store.Record) ([]string, error) {
	if cfg.SysCreds == "" || len(recs) == 0 {
		return nil, nil
	}
	ks, err := openKeys(cfg, env)
	if err != nil {
		return nil, err
	}
	copies, err := readAccountCopies(ctx, cfg, env, ks)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range recs {
		var at int64
		for _, c := range copies {
			at = max(at, c.Revocations[r.User])
		}
		if at == 0 {
			continue
		}
		is, found, err := adm.IssuedByKey(ctx, r.User)
		if err != nil {
			return out, err
		}
		if found && is.RevokedAt == "" {
			if t, err := time.Parse(time.RFC3339, is.IssuedAt); err == nil && t.Unix() > at {
				continue
			}
		}
		out = append(out, sap.Address{Owner: r.Owner, Group: r.Group, Instance: r.Instance}.String())
	}
	return out, nil
}

// connScan is what every server's CONNZ said about the account's connections, and how much of the picture it is.
type connScan struct {
	Conns []apply.ConnzServer
	// Incomplete says why the scan is not the whole picture ("" when it is): the server set is incomplete, a server did
	// not answer the connection list, or a list was not read whole.
	Incomplete string
	// Unsettled is true when the only reason for Incomplete is that some server's list kept changing while it was read:
	// the server set is complete and every server answered. Another read may settle; it is not a missing server.
	Unsettled bool
}

// churnTries is how many times the keys check reads the connections when the lists keep changing; churnPause is the
// short wait between two reads (tests set it to 0).
const churnTries = 3

var churnPause = 300 * time.Millisecond

// scanConns reads the connections; a variable so tests can script a sequence of results.
var scanConns = scanConnections

// scanConnections reads the connections of account from every server over nc (a system account connection). An error is
// a failure to ask at all; a partial answer is reported in Incomplete, never passed over.
func scanConnections(ctx context.Context, nc *nats.Conn, account string, servers int) (connScan, error) {
	res := apply.NATS{Conn: nc, Inventory: servers, ReadWait: readWait}
	set, err := res.Servers(ctx)
	if err != nil {
		return connScan{}, err
	}
	conns, err := res.Connz(ctx, account, set.Names, 0)
	if err != nil {
		return connScan{}, err
	}
	sc := connScan{Conns: conns}
	answered := map[string]bool{}
	var unreconciled, missing []string
	for _, s := range conns {
		answered[s.Name] = true
		if s.Incomplete != "" {
			unreconciled = append(unreconciled, s.Incomplete)
		}
	}
	for _, n := range set.Names {
		if !answered[n] {
			missing = append(missing, n)
		}
	}
	switch {
	case !set.Complete(servers):
		sc.Incomplete = set.Why(servers)
	case len(missing) > 0:
		sc.Incomplete = fmt.Sprintf("%d server(s) answered the ping but not the connection list: %s", len(missing), config.Clean(strings.Join(missing, ", ")))
	}
	if len(unreconciled) > 0 {
		sc.Unsettled = sc.Incomplete == ""
		why := strings.Join(unreconciled, "\n") // one line for each server
		if sc.Incomplete != "" {
			why = sc.Incomplete + "\n" + why
		}
		sc.Incomplete = why
	}
	return sc, nil
}

// keylessLine stands, on one line, for the connections whose entry carries no user key.
func keylessLine(n int) string {
	if n == 1 {
		return "(no key reported)"
	}
	return fmt.Sprintf("(no key reported, %d connections)", n)
}

// connectedFindings returns the distinct unrecorded keys and, apart, the number of connections that report no key (each
// is a user, so the users not issued by mashctl number len(unrecorded)+keyless), and the revoked keys still connected.
// It sorts the connected keys against the issue record: the keys no record holds, and the keys the
// record holds as revoked. No key is exempt: the admin user is in the account and init records it, and the system
// account's users are never in the mash account's connection list. A connection with no key counts as unrecorded.
func connectedFindings(conns []apply.ConnzServer, recs []store.Issued) (unrecorded []string, keyless int, revoked []string) {
	recorded := map[string]store.Issued{}
	for _, r := range recs {
		recorded[r.PublicKey] = r
	}
	seenU, seenR := map[string]bool{}, map[string]bool{}

	for _, s := range conns {
		for _, c := range s.Conns {
			if c.Key == "" { // a user that cannot be identified was not issued by mashctl as far as anyone can tell
				keyless++
				continue
			}
			r, ok := recorded[c.Key]
			switch {
			case !ok && !seenU[c.Key]:
				seenU[c.Key] = true
				unrecorded = append(unrecorded, c.Key)
			case ok && r.RevokedAt != "" && !seenR[c.Key]:
				seenR[c.Key] = true
				revoked = append(revoked, c.Key)
			}
		}
	}
	slices.Sort(unrecorded)
	slices.Sort(revoked)
	return unrecorded, keyless, revoked
}

// doctorKeys is the keys check: no key the issue record holds as revoked is still connected; with auditUsers, every
// connected user was also issued by mashctl. It fails when the issue record is missing, in every mode, because the
// record is mashctl's own state. It needs the system account credentials; without them it warns and checks nothing,
// or fails under auditUsers; the signing key check of the key store still runs without them.
func doctorKeys(rep *doctorReport, ctx context.Context, adm *admin.Admin, cfg config.Config, env func(string) string, auditUsers bool) {
	sig := signingKeyFinding(ctx, cfg, env) // the key store part needs no system_creds; the account lookup does
	n := len(rep.Checks)
	doctorKeysRow(rep, ctx, adm, cfg, env, auditUsers)
	if sig.text == "" {
		return
	}
	// The signing key failure goes first, on lines of its own; what the row found follows it, as with any two
	// failures of the row. An ok row has nothing to add but the count of other users.
	c := &rep.Checks[n]
	detail := sig.text
	if c.State != stateOK {
		detail += "\n" + c.Detail
	} else if rest, ok := strings.CutPrefix(c.Detail, "mashctl's users ok; "); ok {
		detail += "\n" + rest
	}
	// the hint is the signing finding's own, or none: the row's hint (say, mashctl init) cannot fix the signing key
	fix := sig.fix
	switch c.State { // the row is counted again, as a failure
	case stateFail:
		rep.Problems--
	case stateWarn:
		rep.Warnings--
	}
	rep.Checks = rep.Checks[:n]
	rep.add("keys", stateFail, detail, fix)
}

// revokedAddresses are the addresses the issue record gives for the revoked keys (an admin key has none), sorted,
// and the command that cancels the keys of the first of them that has one: delete for a deleted endpoint or
// one whose delete was stopped, else reissue for an endpoint in the directory. A lookup that fails only leaves the hint out.
func revokedAddresses(ctx context.Context, adm *admin.Admin, recs []store.Issued, revoked []string,
	cmd func(words ...string) string) (addrs []string, fix string) {
	for _, r := range recs {
		if r.Kind != store.IssuedAdmin && r.Address != "" && slices.Contains(revoked, r.PublicKey) && !slices.Contains(addrs, dotted(r.Address)) {
			addrs = append(addrs, dotted(r.Address))
		}
	}
	slices.Sort(addrs)
	for _, name := range addrs {
		a, err := sap.ParseAddress(name)
		if err != nil {
			continue // a legacy name
		}
		// First whether it was deleted: a delete that was stopped may leave the directory entry, and reissue refuses then.
		state, err := adm.RetireState(ctx, a)
		if err != nil {
			continue
		}
		if state != "" {
			return addrs, cmd("mashctl endpoint delete", a.String())
		}
		if _, _, err := adm.UserOf(ctx, a); err == nil {
			return addrs, cmd("mashctl endpoint reissue", a.String())
		}
	}
	return addrs, ""
}

// signingKeyFinding is the signing key part of the keys row: the key store holds the signing key that config.json's
// signing_key_pub names, and the account JWT lists it as a plain signing key. A configuration with no signing_key_pub
// is not a finding here; an account JWT that cannot be read is one, since the key cannot be shown listed.
func signingKeyFinding(ctx context.Context, cfg config.Config, env func(string) string) finding {
	if cfg.SigningKeyPub == "" {
		return finding{}
	}
	say := func(what, fix string) finding {
		return finding{text: what, fix: fix, own: true}
	}
	const noStore = "the signing key is not in the key store"
	ks, err := openKeys(cfg, env)
	if err != nil {
		return say(noStore, setupFix)
	}
	kp, pub, err := ks.Signing()
	if err != nil {
		return say(noStore, setupFix)
	}
	kp.Wipe()
	if pub != cfg.SigningKeyPub {
		return say(noStore, setupFix)
	}
	if cfg.SysCreds == "" { // the account cannot be read without system_creds; the row says so itself
		return finding{}
	}
	copies, err := readAccountCopies(ctx, cfg, env, ks)
	if errors.Is(err, apply.ErrServerHasNoAccountJWT) { // that server's account lists no key
		return say("the signing key is not listed in the account", "")
	}
	if why, hint := serverAddrWords(err); why != "" {
		return say(why, hint)
	}
	if err != nil { // the key cannot be shown listed, so the row does not pass
		return say("the account could not be read: "+oneLine(admin.RewordUnavailable(err.Error())), "")
	}
	for _, claims := range copies { // every server's copy: an older one that lacks the key is still one a server may act on
		if !claims.SigningKeys.Contains(pub) {
			return say("the signing key is not listed in the account", "")
		}
		if sc, _ := claims.SigningKeys.GetScope(pub); sc != nil { // a scoped key is not a plain signing key
			return say("the signing key is not listed in the account", "")
		}
	}
	return finding{}
}

// readAccountCopies is doctorAccountClaims; a test replaces it.
var readAccountCopies = doctorAccountClaims

// doctorAccountClaims is every distinct verified copy of the account's JWT the servers hold, read through the system
// account.
func doctorAccountClaims(ctx context.Context, cfg config.Config, env func(string) string, ks *ctlkeys.Authority) ([]*jwt.AccountClaims, error) {
	acctKP, acctPub, err := ks.Account()
	if err != nil {
		return nil, err
	}
	acctKP.Wipe()
	trust, err := apply.LoadTrust(ks)
	if err != nil {
		return nil, err
	}
	nc, err := connectSys(cfg, "", env)
	if err != nil {
		return nil, err
	}
	defer nc.Close()
	ctx, cancel := context.WithTimeout(ctx, applyDeadline)
	defer cancel()
	servers := serverCount(cfg)
	return apply.AccountClaimsCopies(ctx, apply.NATS{Conn: nc, Inventory: servers, ReadWait: readWait}, acctPub, trust, servers)
}

func doctorKeysRow(rep *doctorReport, ctx context.Context, adm *admin.Admin, cfg config.Config, env func(string) string, auditUsers bool) {
	if cfg.SysCreds == "" && auditUsers {
		rep.add("keys", stateFail, "no system_creds: connected users cannot be audited", setupFix)
		return
	}
	if cfg.SysCreds == "" {
		rep.add("keys", stateWarn, "no system_creds in the configuration; connected keys were not checked", setupFix)
		return
	}
	failKeys := func(detail string) {
		rep.add("keys", stateFail, oneLine(admin.RewordUnavailable(detail)), setupFix)
	}
	account, err := credsAccountKey(cfg.AdminCreds)
	if err != nil {
		failKeys(err.Error())
		return
	}
	recs, unsigned, present, err := adm.IssuedUnsigned(ctx)
	if err != nil {
		failKeys(err.Error())
		return
	}
	if !present { // without the record every connected user would look foreign
		rep.add("keys", stateFail, "no issue record; mashctl cannot tell its users from others", setupFix)
		return
	}
	if len(recs) == 0 && unsigned > 0 { // the same: nothing in it says which users are mashctl's
		detail := "the issue record is not signed yet"
		if !slices.ContainsFunc(rep.Checks, func(c doctorCheck) bool { return strings.Contains(c.Detail, storedmsg.SignCommand) }) {
			detail += "\nafter the upgrade the administrator runs this once: `" + storedmsg.SignCommand + "`" // said once in the report
		}
		rep.add("keys", stateFail, detail, "")
		return
	}
	nc, err := connectSys(cfg, "", env)
	if why, hint := serverAddrWords(err); why != "" {
		rep.add("keys", stateFail, why, hint)
		return
	}
	if err != nil {
		failKeys(err.Error())
		return
	}
	defer nc.Close()
	unbounded := ctx // for the reads after the scans, which may have used up the scans' deadline
	ctx, cancel := context.WithTimeout(ctx, applyDeadline)
	defer cancel()
	var attempts []connScan
	stopped := false // the deadline or a cancel ended the reads after at least one complete one
	for i := 0; i < churnTries && !stopped; i++ {
		if i > 0 && churnPause > 0 {
			t := time.NewTimer(churnPause)
			select {
			case <-ctx.Done():
				t.Stop()
				stopped = true
			case <-t.C:
			}
			if stopped {
				break
			}
		}
		sc, err := scanConns(ctx, nc, account, serverCount(cfg))
		if err != nil {
			if len(attempts) > 0 && ctx.Err() != nil { // doctor's own deadline or a cancel; a page request's own timeout is a failure
				stopped = true
				break
			}
			failKeys(err.Error())
			return
		}
		attempts = append(attempts, sc)
		if !sc.Unsettled {
			break
		}
	}
	scan := attempts[len(attempts)-1]
	var warns []finding
	churn := false
	if scan.Unsettled {
		// Every read so far was unsettled (the loop ends early only on a settled one): after the last try, or when the
		// deadline stopped the reads.
		reads := "read " + plural(len(attempts), "once", fmt.Sprintf("%d times", len(attempts)))
		if !auditUsers {
			// Churn among users mashctl did not issue is not a finding; churn of one of mashctl's users is.
			if churnIsMashs(attempts, recs) {
				warns = append(warns, finding{"mashctl's users kept connecting and leaving; " + reads + "\nwait a minute and run it again", "", true}) // two lines: one would pass 80 columns; rerunning is not a fix, so no hint
			}
			scan.Incomplete = ""
		} else {
			churn = true
			scan.Incomplete = scan.Incomplete + "\n" + reads // the churn-audit case below adds the wait to this line
		}
	}
	unrecorded, keyless, revoked := connectedFindings(scan.Conns, recs)
	// A key recorded as revoked that was connected in ANY read counts, even when the last read no longer saw it, and
	// even when it was seen in only some of a server's page scans (its Changed list).
	addRevoked := func(conns []apply.ConnzServer) {
		_, _, r := connectedFindings(conns, recs)
		for _, k := range r {
			if !slices.Contains(revoked, k) {
				revoked = append(revoked, k)
			}
		}
	}
	for i, a := range attempts {
		if i < len(attempts)-1 {
			addRevoked(a.Conns)
		}
		var changed []apply.ConnzServer
		for _, s := range a.Conns {
			changed = append(changed, apply.ConnzServer{Name: s.Name, Conns: s.Changed})
		}
		addRevoked(changed)
	}
	slices.Sort(revoked)
	var fails []finding
	auditFix := "revoke it with the tool that issued it (mashctl revokes only its own)"
	if len(unrecorded)+keyless > 1 {
		auditFix = "revoke them with the tool that issued them (mashctl revokes only its own)"
	}
	revokedFix := ""
	if n := len(revoked); n > 0 {
		text := fmt.Sprintf("%s still connected", count(n, "revoked key")+" "+plural(n, "is", "are"))
		lctx, lcancel := context.WithTimeout(unbounded, applyDeadline)
		var addrs []string
		addrs, revokedFix = revokedAddresses(lctx, adm, recs, revoked, rep.cmd)
		lcancel()
		if len(addrs) > 0 {
			text += ": " + strings.Join(addrs, ", ")
		}
		fails = append(fails, finding{text: text})
	}
	if scan.Incomplete != "" {
		f := finding{incompleteLines(scan.Incomplete), setupFix, true} // wrapped or not, it is lines of its own
		if churn && len(fails) == 0 && len(unrecorded)+keyless == 0 {
			f = finding{incompleteLines(scan.Incomplete + "; wait a minute and run it again"), "", true} // rerunning is not a fix, so no hint
		}
		fails = append(fails, f)
	}
	auditText := ""
	audited := auditUsers && len(unrecorded)+keyless > 0
	if audited { // last: its keys are lines of their own, so no "; ..." may follow
		n := len(unrecorded) + keyless
		auditText = fmt.Sprintf("%s not issued by mashctl:%s", count(n, "connected user")+" "+plural(n, "was", "were"), keyLines(unrecorded, keyless))
		fails = append(fails, finding{auditText, auditFix, true})
	}
	okDetail := "every connected user was issued by mashctl"
	other := ""
	if n := len(unrecorded) + keyless; n > 0 && !audited {
		other = fmt.Sprintf("%s, not issued by mashctl", count(n, "other user"))
		okDetail = "mashctl's users ok; " + other
	}
	if len(revoked) > 0 { // rerunning or revoking elsewhere does not end the connection: only the revoked keys have a hint
		for i := range fails {
			fails[i].fix = ""
		}
		for i := range warns {
			warns[i].fix = ""
		}
	}
	if len(revoked) > 0 {
		fails[0].fix = revokedFix // the revoked keys are the first failure
	}
	addFindings(rep, "keys", okDetail, fails, warns)
	if c := &rep.Checks[len(rep.Checks)-1]; other != "" && (c.State == stateFail || c.State == stateWarn) { // the count stays on a line of its own
		c.Detail += "\n" + other
	}
}

// incompleteLines is a scan's Incomplete text, one clean line for each of its lines, each at most detailWidth terminal
// cells wide (continued on the next line when longer; a word wider than that is split, between characters, never
// inside one, and a wide character that would overflow starts the next piece).
func incompleteLines(s string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		line, n := "", 0 // the line so far and its width in cells
		for _, w := range strings.Fields(oneLine(l)) {
			ww := cellwidth.String(w)
			if line != "" && n+1+ww > detailWidth {
				out = append(out, line)
				line, n = "", 0
			}
			for ww > detailWidth { // a word wider than a line is split
				if line != "" {
					out = append(out, line)
					line, n = "", 0
				}
				cut, cells := 0, 0
				for i, r := range w {
					rw := cellwidth.Rune(r)
					if cells+rw > detailWidth {
						break
					}
					cells += rw
					cut = i + utf8.RuneLen(r)
				}
				out = append(out, w[:cut])
				w = w[cut:]
				ww -= cells
			}
			if line != "" {
				line += " "
				n++
			}
			line += w
			n += ww
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// detailWidth is the terminal cells a row's detail has in an 80-column terminal: 80 less the name and state columns.
const detailWidth = 63

// churnIsMashs reports whether mashctl's users came or went between the reads: some key the issue record holds has a
// different set of connection ids in two reads (a recorded key appearing or disappearing counts). Foreign keys,
// keyless connections and a foreign key reconnecting are not mashctl's. With one read there is nothing to compare, and
// mashctl's users cannot be ruled out (the deadline stopped the reads), so it reports true. With several reads that
// differ in nothing, it reports false.
func churnIsMashs(attempts []connScan, recs []store.Issued) bool {
	recorded := map[string]bool{}
	for _, r := range recs {
		recorded[r.PublicKey] = true
	}
	// A connection that came or went between a server's own page scans, one of mashctl's users, is churn.
	for _, a := range attempts {
		for _, s := range a.Conns {
			for _, c := range s.Changed {
				if recorded[c.Key] {
					return true
				}
			}
		}
	}
	if len(attempts) < 2 {
		return true
	}
	sets := func(a connScan) map[string]map[string]bool {
		m := map[string]map[string]bool{}
		for _, s := range a.Conns {
			for _, c := range s.Conns {
				if !recorded[c.Key] {
					continue
				}
				if m[c.Key] == nil {
					m[c.Key] = map[string]bool{}
				}
				m[c.Key][fmt.Sprintf("%s/%d", s.Name, c.CID)] = true
			}
		}
		return m
	}
	first := sets(attempts[0])
	for _, a := range attempts[1:] {
		next := sets(a)
		if len(next) != len(first) {
			return true
		}
		for k, ids := range first {
			if !maps.Equal(ids, next[k]) {
				return true
			}
		}
	}
	return false
}
