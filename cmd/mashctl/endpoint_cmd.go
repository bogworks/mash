package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/ctlkeys"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// epSpec is one command of `mashctl endpoint` that reads its arguments through parseEpInput.
type epSpec struct {
	name    string
	verb    string   // the words after "mashctl" when the command is not an endpoint command ("limits apply"); its help is the hint
	usage   string   // the text of --help; its first line is the usage line and it ends with an Example
	flags   []string // options without a value, besides --json
	values  []string // options that take a value
	min     int      // fewest positional arguments
	max     int      // most positional arguments, -1 for any number
	need    string   // what a missing positional argument is, for the error
	offline bool     // reads no server
	writes  bool     // changes something: a refusal says nothing was changed
	// check reads the positional arguments and values into in, before anything connects. Its errors are usage errors.
	check func(in *epInput) error
}

// epInput is what the command line of an endpoint command holds.
type epInput struct {
	global cliframe.Global // the global flags, for the commands a hint names
	pos    []string
	flags  map[string]bool
	values map[string]string
	json   bool
	detail bool // --detail: the target warnings always print

	// set by a command's check
	addr     sap.Address
	prefix   []string
	limit    int
	after    uint64
	afterSet bool
	edit     metaEdit
	wait     time.Duration
}

// epRuntime is what a command's body works with.
type epRuntime struct {
	in     *epInput
	stdout io.Writer
	stderr io.Writer
	adm    *admin.Admin
	ctx    context.Context
}

// parseEpInput reads args by the spec. -h and --help are handled before this. A positional argument is never echoed in
// an error: a mistyped one may be a secret.
func parseEpInput(s epSpec, args []string, g ...cliframe.Global) (epInput, error) {
	in := epInput{flags: map[string]bool{}, values: map[string]string{}}
	if len(g) > 0 {
		in.global = g[0]
	}
	isFlag := map[string]bool{}
	for _, f := range s.flags {
		isFlag[f] = true
	}
	isValue := map[string]bool{}
	for _, f := range s.values {
		isValue[f] = true
	}
	hint := "mashctl endpoint " + s.name + " --help"
	if s.verb != "" {
		hint = "mashctl " + s.verb + " --help"
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, inline, hasInline := strings.Cut(a, "=")
		switch {
		case a == "--json":
			in.json = true
		case isFlag[name] && !hasInline:
			in.flags[name] = true
		case isValue[name]:
			v, err := flagValue(args, &i, name, inline, hasInline)
			if err != nil {
				return in, cliframe.Usagef("%v", err).WithHint(hint)
			}
			in.values[name] = v
		case isFlag[name]: // with a value: the flag takes none
			return in, noValueFlag(name).WithHint(hint)
		case a != "-" && strings.HasPrefix(a, "-"):
			if s.takesAddress() && addressFlags[name] && len(in.pos) == 0 {
				return in, addressIsArgument(s, args, i, in.global)
			}
			return in, unknownFlag(a).WithHint(hint)
		default:
			in.pos = append(in.pos, a)
		}
	}
	if len(in.pos) < s.min {
		return in, cliframe.Usagef("missing %s", s.need).WithHint(hint)
	}
	if s.max == 0 && len(in.pos) > 0 { // a command that takes no argument: name the one it does not know
		return in, unknownArgument(in.pos[0]).WithHint(hint)
	}
	if s.max >= 0 && len(in.pos) > s.max {
		return in, cliframe.Usagef("too many arguments").WithHint(hint)
	}
	if s.check != nil {
		if err := s.check(&in); err != nil {
			if ce, ok := err.(*cliframe.Error); ok && ce.Hint == "" {
				err = ce.WithHint(hint)
			}
			return in, err
		}
	}
	return in, nil
}

// takesAddress reports whether the command's argument is an endpoint address.
func (s epSpec) takesAddress() bool { return strings.HasPrefix(s.need, "the endpoint address") }

// addressFlags are the options a person who has used another tool tries for the endpoint address.
var addressFlags = map[string]bool{"--address": true, "--addr": true, "--name": true}

// addressIsArgument is the error of an address given as an option. The hint is the command with the address in its
// place, only when the value the person gave is an endpoint address (the parser the verbs use): built from their own
// arguments and never more than they typed, the keys of set and unset (KEY when the word is not a key the verb takes,
// and never a value), every flag of the command by name, and each flag that takes a value with VALUE for it. An
// argument the command does not know is left out. When the value is missing or is not an address, the hint is the help
// of the verb: never an example address, never a command that acts. A word that starts with - is never the value of
// the address option (it is the next flag, and stays where it is). at is where the option stands in args.
func addressIsArgument(s epSpec, args []string, at int, g cliframe.Global) error {
	helpHint := "mashctl endpoint " + s.name + " --help"
	if s.verb != "" {
		helpHint = "mashctl " + s.verb + " --help"
	}
	msg := "the address is an argument, not a flag"
	addr, flagWords := "", 1
	if _, v, ok := strings.Cut(args[at], "="); ok {
		addr = v
	} else if at+1 < len(args) && !strings.HasPrefix(args[at+1], "-") {
		flagWords = 2
		addr = args[at+1]
	}
	if _, err := sap.ParseAddress(addr); err != nil {
		return cliframe.Usagef("%s", msg).WithHint(helpHint)
	}
	isFlag, isValue := map[string]bool{}, map[string]bool{}
	for _, f := range s.flags {
		isFlag[f] = true
	}
	for _, f := range s.values {
		isValue[f] = true
	}
	var keys, opts []string
	for i := 0; i < len(args); i++ {
		if i == at {
			i += flagWords - 1
			continue
		}
		name, _, hasInline := strings.Cut(args[i], "=")
		switch {
		case isFlag[name] && !hasInline:
			opts = append(opts, name)
		case isValue[name]:
			opts = append(opts, name+" VALUE")
			if !hasInline && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
		case strings.HasPrefix(args[i], "-") && args[i] != "-":
		case s.name == "set":
			k, _, _ := strings.Cut(args[i], "=")
			if !metaKeyOK(k) {
				k = "KEY"
			}
			keys = append(keys, k+"=VALUE")
		case s.name == "unset":
			if !metaKeyOK(args[i]) {
				keys = append(keys, "KEY")
			} else {
				keys = append(keys, args[i])
			}
		}
	}
	if len(keys) == 0 {
		switch s.name {
		case "set":
			keys = []string{"KEY=VALUE"}
		case "unset":
			keys = []string{"KEY"}
		}
	}
	hint := append([]string{"mashctl endpoint " + s.name, addr}, keys...)
	return cliframe.Usagef("%s", msg).WithHint(strings.Join(runAgain(g, false, append(hint, opts...)...), " "))
}

// jsonRequested reports whether args hold --json (bare, or with a value: the flag takes none, and that is the error
// answered), so a usage error is answered in JSON wherever it stands, also after a flag that lost its value.
func jsonRequested(args []string) bool {
	for _, a := range args {
		if name, _, _ := strings.Cut(a, "="); name == "--json" {
			return true
		}
	}
	return false
}

// helpAsked reports whether args hold -h or --help as an argument of their own.
func helpAsked(args []string) bool {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}

// runEp is the frame of an endpoint command: help, the arguments, the connection, the body, and the report of its error.
func runEp(s epSpec, g cliframe.Global, args []string, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer, body func(rt *epRuntime) error) int {
	if helpAsked(args) {
		fmt.Fprint(stdout, s.usage)
		return 0
	}
	in, err := parseEpInput(s, args, g)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, err, jsonRequested(args))
	}
	in.detail = g.Detail
	rt := &epRuntime{in: &in, stdout: stdout, stderr: stderr}
	if s.offline {
		return cliframe.ReportFold(stdout, stderr, body(rt), in.json)
	}
	cfg, err := loadCtlConfig(env, lookup, true)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, failErr(err), in.json)
	}
	if e := notSetUpErr(cfg, s.writes); e != nil {
		return cliframe.ReportFold(stdout, stderr, e, in.json)
	}
	announceTarget(cfg, env, stderr, g.Detail)
	adm, ctx, closeAdmin, err := ctl.OpenAdmin("mashctl", cfg, env)
	if err != nil {
		note := ""
		if s.writes && !in.flags["--dry-run"] {
			note = "; nothing was changed"
		}
		return cliframe.ReportFold(stdout, stderr, failErrNote(err, note), in.json)
	}
	defer closeAdmin()
	rt.adm, rt.ctx = adm, ctx
	return cliframe.ReportFold(stdout, stderr, body(rt), in.json)
}

// failErr is a failure (exit 1) with the text of err, without the program prefix the older commands put on it.
func failErr(err error) error { return failErrNote(err, "") }

// failErrNote is failErr with note added to the message of a bad server address ("; nothing was changed").
func failErrNote(err error, note string) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*cliframe.Error); ok {
		return err
	}
	// the signing refusals present themselves as error:/hint: (ctlkeys)
	if errors.Is(err, ctlkeys.ErrSigningKeyLost) {
		var ce *cliframe.Error
		if errors.As(err, &ce) && ce != nil {
			return ce
		}
	}
	if f := serverAddrNote(err, note); f != nil {
		return f
	}
	if silent := serverFailErr(err); silent != nil {
		return silent
	}
	msg := err.Error()
	for _, p := range []string{"mash: ", "mashctl: "} {
		msg = strings.TrimPrefix(msg, p)
	}
	return cliframe.Failf("%s", msg)
}

// parseEpAddress reads an endpoint address: owner.group.name, dotted, exactly three parts.
func parseEpAddress(arg string) (sap.Address, error) {
	a, err := sap.ParseAddress(arg)
	if err != nil {
		return sap.Address{}, cliframe.Usagef("not an endpoint address (the value is not shown): write owner.group.name, for example acme.demo.bob")
	}
	return a, nil
}

// checkAddress is the check of a command whose first positional argument is an address.
func checkAddress(in *epInput) error {
	a, err := parseEpAddress(in.pos[0])
	if err != nil {
		return err
	}
	in.addr = a
	return nil
}

// notFound is the failure of an address with no directory record.
func (in *epInput) notFound(a sap.Address) error {
	return pathFail("no endpoint %s", "no endpoint", a.String()).WithHint(in.cmd("mashctl endpoint list"))
}

// noInboxFail is the failure of an endpoint whose record exists but whose inbox stream is gone. The fix is the one doctor
// names.
func noInboxFail(a sap.Address, hint string) error {
	return pathFail("%s has no inbox", "no inbox:", a.String()).WithHint(hint)
}

// inboxFail words an error of a verb that reads or changes the inbox of a: a missing record and a missing inbox read the
// same in every verb, with the dotted address; any other error is failErr's.
func (in *epInput) inboxFail(a sap.Address, err error) error {
	switch {
	case errors.Is(err, admin.ErrNoEndpoint):
		return in.notFound(a)
	case errors.Is(err, admin.ErrNoInbox):
		return noInboxFail(a, in.cmd("mashctl doctor"))
	}
	return failErr(err)
}

// damagedIn is the failure of an address whose directory entry is among bad, the entries that are no record, or nil.
func damagedIn(bad []admin.BadRecord, a sap.Address) error {
	for _, b := range bad {
		if b.Key == a.Flat() {
			return damagedRecord(a)
		}
	}
	return nil
}

func damagedRecord(a sap.Address) error {
	return cliframe.Failf("the directory record of %s is damaged; nothing was changed", a)
}

// loadRecord is the directory record of a, with the warnings of the records that could not be read.
func (rt *epRuntime) loadRecord(a sap.Address) (store.Record, error) {
	recs, bad, err := rt.adm.List(rt.ctx)
	if err != nil {
		return store.Record{}, failErr(err)
	}
	for _, b := range bad {
		b.Warn(rt.stderr, "mashctl")
	}
	r, ok := findRecord(recs, a)
	if !ok {
		if err := damagedIn(bad, a); err != nil {
			return store.Record{}, err
		}
		return store.Record{}, rt.in.notFound(a)
	}
	return r, nil
}

// findRecord is the directory record of the endpoint at addr.
func findRecord(recs []store.Record, addr sap.Address) (store.Record, bool) {
	for _, r := range recs {
		if ra, err := r.Address(); err == nil && ra == addr {
			return r, true
		}
	}
	return store.Record{}, false
}

// stateWord is the state of an endpoint as every command words it.
func stateWord(st admin.EndpointState) string {
	switch {
	case st.Suspended:
		return "suspended"
	case st.Online:
		return "online"
	}
	return "offline"
}

// utcMinute is a stored time as 2026-11-19 09:40, or the stored text when it is not a time.
func utcMinute(s string) string {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Format("2006-01-02 15:04")
	}
	return config.Clean(s)
}

// utcRFC3339 is a stored time as RFC 3339 in UTC, or the stored text when it is not a time.
func utcRFC3339(s string) string {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return s
}

// messages is "1 message" or "3 messages".
func messages(n uint64) string {
	if n == 1 {
		return "1 message"
	}
	return fmt.Sprintf("%d messages", n)
}

// labelPairs is the labels as k=v joined by commas, in key order; "-" when there are none.
func labelPairs(l map[string]string) string {
	if len(l) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		keys[i] = config.Clean(k) + "=" + config.Clean(l[k])
	}
	return strings.Join(keys, ",")
}
