package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nats-io/nats.go"

	"github.com/bogworks/mash/internal/admin"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/ctl"
	"github.com/bogworks/mash/internal/natsauth"
)

var statusSpec = epSpec{name: "status", verb: "status", min: 0, max: 0}

// statusRow is the state of one server: the line of `mashctl status` and one object of its JSON.
type statusRow struct {
	Server    string  `json:"server"`
	OK        bool    `json:"ready"`
	Endpoints *int    `json:"endpoint_count"`
	Online    *int    `json:"online_count"`
	Reason    *string `json:"reason"`

	unset bool // the reason is a missing setting: nothing was tried, so doctor cannot help
	// kept is the reason to show when the address may hold a password: mash's own text or a local file's, set where
	// the reason is made. Empty when the reason is the NATS client's, which may quote the address.
	kept string
}

// printStatusRows is status's text output: one line per server, folded by foldHead.
func printStatusRows(w io.Writer, rows []statusRow) {
	for _, r := range rows {
		if r.OK {
			fmt.Fprintln(w, foldHead(r.Server, fmt.Sprintf("ok, %s, %d online", count(*r.Endpoints, "endpoint"), *r.Online)))
		} else if r.unset {
			fmt.Fprintln(w, foldHead(r.Server, *r.Reason))
		} else {
			fmt.Fprintln(w, foldHead(r.Server, "not ok: "+*r.Reason))
		}
	}
}

// statusDeadline bounds the connection and the questions to one server.
const statusDeadline = 3 * time.Second

// serverFailErr is the failure for a server that did not answer, that refused the admin credentials, or whose creds
// file cannot be read, the same for every verb: `error: <the sentence>` and `hint: mashctl doctor`. It returns nil
// for any other error.
func serverFailErr(err error) *cliframe.Error { return serverFailNote(err, "") }

// serverFailNote is serverFailErr with note added to the message ("; nothing was changed"). A line that would pass
// 80 columns is folded at a space, with the address whole on a line of its own.
func serverFailNote(err error, note string) *cliframe.Error {
	var silent *natsauth.ServerSilentError
	var refused *natsauth.ServerRefusedError
	var unreadable *ctl.UnreadableCredsError
	var e *cliframe.Error
	switch {
	case errors.As(err, &silent):
		e = cliframe.Failf("%s", silent.Error()+note)
		if utf8.RuneCountInString("error: "+e.Msg) > 80 {
			i := strings.Index(e.Msg, silent.URL)
			e = e.WithText(strings.TrimSpace(e.Msg[:i]) + "\n  " + silent.URL + "\n  " + strings.TrimSpace(e.Msg[i+len(silent.URL):]))
		}
	case errors.As(err, &refused):
		e = cliframe.Failf("%s", refused.Error()+note)
	case errors.As(err, &unreadable):
		e = cliframe.Failf("%s", unreadable.Error()+note)
	default:
		return nil
	}
	return e.WithHint("mashctl doctor")
}

// serverSilent is the reason of a status row: the row starts with the address, so the reason leaves it out.
const serverSilent = "the server did not answer"

// serverStatus asks one server: the directory records it holds and how many of their endpoints hold a live lease. A
// server it cannot ask is a row that is not ok, with the reason; it is never an error of the command.
func serverStatus(cfg config.Config, server string, env func(string) string) statusRow {
	row := statusRow{Server: maskURL(server)}
	notOK := func(why string) statusRow {
		why = config.Clean(strings.TrimPrefix(strings.TrimPrefix(strings.SplitN(why, "\n", 2)[0], "mashctl: "), "mash: "))
		row.Reason = &why
		return row
	}
	own := func(why string) statusRow { // a reason that holds no part of the address
		row = notOK(why)
		row.kept = *row.Reason
		return row
	}
	const noAdminCreds = "admin credentials are not set: set MASH_ADMIN_CREDS, or \"admin_creds\" in config.json"
	cfg.URL = server
	cfg.AdminTimeout = statusDeadline // one silent server must not hold the others' rows
	// OpenAdminWith checks the owner first; a missing credential is reported either way.
	if cfg.AdminCreds == "" {
		row.unset = true
		return own(noAdminCreds)
	}
	adm, ctx, closeAdmin, err := ctl.OpenAdminWith("mashctl", cfg, env, nats.NoReconnect(), nats.IgnoreDiscoveredServers(), nats.Timeout(statusDeadline))
	if err != nil {
		var noCreds *ctl.NoAdminCredsError
		if errors.As(err, &noCreds) {
			row.unset = true
			return own(noAdminCreds)
		}
		var refused *natsauth.ServerRefusedError
		switch msg := err.Error(); {
		case isUnreachable(err), strings.Contains(msg, "no servers available"):
			return own(serverSilent)
		case errors.As(err, &refused):
			return own(refused.Error())
		default:
			var ne *natsauth.CertNameError
			if errors.As(err, &ne) { // the sentence alone, escaped and not cut: its advice is at the end
				why := config.Escape(ne.Error())
				row.Reason = &why
				return row
			}
			var ce *ctl.ConnectError
			if !errors.As(err, &ce) {
				if serverAddrErr(err) != nil { // it names the entry, which may be a piece of a password
					return notOK(msg)
				}
				return own(msg)
			}
			if ce.Local != nil {
				row.kept = config.Clean(ce.Local.Error())
			}
			return notOK(msg)
		}
	}
	defer closeAdmin()
	recs, bad, err := adm.List(ctx)
	if err != nil {
		return own(admin.RewordUnavailable(err.Error())) // mash's own words, after the sign-in
	}
	if why := admin.NoneUsable(len(recs), bad, adm.Conn().ConnectedServerVersion()); why != "" {
		return notOK(why)
	}
	online := 0
	for _, r := range recs {
		st, err := adm.EndpointState(ctx, recordAddress(r), false)
		if err != nil {
			return own(admin.RewordUnavailable(err.Error())) // mash's own words, after the sign-in
		}
		if st.Online {
			online++
		}
	}
	n := len(recs)
	row.OK, row.Endpoints, row.Online = true, &n, &online
	return row
}

// count is "1 endpoint" or "3 endpoints".
func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	if strings.HasSuffix(noun, "x") {
		return fmt.Sprintf("%d %ses", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// hiddenServer names server i of n when natsauth.MalformedUserinfo(url), so that no address can be shown: by its
// place in the list, or as the whole value masked when there is only one.
func hiddenServer(url string, i, n int) string {
	if n > 1 {
		return fmt.Sprintf("server %d of %d", i+1, n)
	}
	return maskURL(url)
}

// statusRows asks every server at the same time and returns the rows in the order of servers.
func statusRows(cfg config.Config, servers []string, ask func(config.Config, string) statusRow) []statusRow {
	rows := make([]statusRow, len(servers))
	var wg sync.WaitGroup
	for i, s := range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows[i] = ask(cfg, s)
		}()
	}
	wg.Wait()
	return rows
}

// runStatus is `mashctl status`: one line per configured server. It reports and does not fail: the lines go to
// stdout whatever it finds, and it exits 1 when a server is not ok.
func runStatus(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	in, err := parseEpInput(statusSpec, args)
	jsonOut := in.json || g.JSON
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, err, jsonRequested(args))
	}
	cfg, err := loadCtlConfig(env, lookup, true)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, failErr(err), jsonOut)
	}
	if cfg.URL == "" { // not set up, or set up part way with no server: the words of every other verb
		return cliframe.ReportFold(stdout, stderr, notSetUpErr(cfg, false), jsonOut)
	}
	var servers []string
	for _, s := range strings.Split(cfg.URL, ",") {
		if s = strings.TrimSpace(s); s != "" {
			servers = append(servers, s)
		}
	}
	if len(servers) == 0 {
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("no server is configured").WithHint(setupFix), jsonOut)
	}
	// A plain URL without the override is a refusal, not a state of the server. The whole list, never one entry: a
	// piece of a password with a comma in it would be named as a host.
	if _, _, err := natsauth.RequireTLS(cfg.URL, cfg.SkipEncryption); err != nil {
		if f := serverAddrErr(err); f != nil {
			return cliframe.ReportFold(stdout, stderr, f, jsonOut)
		}
		return cliframe.ReportFold(stdout, stderr, cliframe.Failf("%s", strings.TrimPrefix(err.Error(), "mash: ")), jsonOut)
	}
	rows := statusRows(cfg, servers, func(c config.Config, s string) statusRow { return serverStatus(c, s, env) })
	if natsauth.MalformedUserinfo(cfg.URL) { // a server or a reason may be a piece of a password
		for i := range rows {
			rows[i].Server = hiddenServer(cfg.URL, i, len(rows))
			if rows[i].Reason != nil {
				why := rows[i].kept
				if why == "" {
					why = natsauth.HiddenReason
				}
				rows[i].Reason = &why
			}
		}
	}
	bad, hint := false, false
	for _, r := range rows {
		bad = bad || !r.OK
		hint = hint || (!r.OK && !r.unset)
	}
	switch {
	case jsonOut && len(rows) == 1:
		writeJSON(stdout, rows[0])
	case jsonOut:
		writeJSON(stdout, struct {
			Servers []statusRow `json:"servers"`
		}{rows})
	default:
		printStatusRows(stdout, rows)
	}
	if bad {
		if !jsonOut && hint {
			fmt.Fprintln(stderr, "hint: mashctl doctor")
		}
		return 1
	}
	return 0
}
