package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

const endpointListUsage = `Usage: mashctl endpoint list [prefix] [--wide] [--json]
  prefix   only endpoints under this owner (acme) or owner.group (acme.demo)
  --wide   show the address in place of NAME, and add CREATED, WAITING and
           LABELS
  --json   print the endpoints as JSON
Example:
  mashctl endpoint list acme.demo
`

var endpointListSpec = epSpec{
	name: "list", usage: endpointListUsage, flags: []string{"--wide"}, min: 0, max: 1, need: "prefix",
	check: func(in *epInput) error {
		if len(in.pos) == 0 {
			return nil
		}
		parts := strings.Split(in.pos[0], ".")
		if len(parts) > 2 {
			return badPrefix().WithHint("mashctl endpoint list --help")
		}
		for i, p := range parts {
			var err error
			if i == 0 {
				_, err = sap.NewAddress(p, "g", "n")
			} else {
				_, err = sap.NewAddress(parts[0], p, "n")
			}
			if err != nil {
				return badPrefix().WithHint("mashctl endpoint list --help")
			}
		}
		in.prefix = parts
		return nil
	},
}

// listRow is one endpoint of the list.
type listRow struct {
	addr              sap.Address
	state             string
	online, suspended bool
	damaged           bool
	created           string
	waiting           uint64
	labels            map[string]string
}

// listEntryJSON is one endpoint of the JSON list.
type listEntryJSON struct {
	Address   string `json:"address"`
	Owner     string `json:"owner"`
	Group     string `json:"group"`
	Name      string `json:"name"`
	Online    bool   `json:"online"`
	Suspended bool   `json:"suspended"`
	Damaged   bool   `json:"damaged,omitempty"` // the directory record is damaged
}

// recordAddress is the address of a directory record; a record that does not name a valid one is shown by its parts.
func recordAddress(r store.Record) sap.Address {
	if a, err := r.Address(); err == nil {
		return a
	}
	return sap.Address{Owner: r.Owner, Group: r.Group, Instance: r.Instance}
}

// runEndpointList is `mashctl endpoint list`.
func runEndpointList(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	return runEp(endpointListSpec, g, args, env, lookup, stdout, stderr, func(rt *epRuntime) error {
		recs, bad, err := rt.adm.List(rt.ctx)
		if err != nil {
			return failErr(err)
		}
		for _, b := range bad {
			b.Warn(stderr, "mashctl")
		}
		wide := rt.in.flags["--wide"]
		var rows []listRow
		add := func(a sap.Address, r store.Record, damaged bool) error {
			if p := rt.in.prefix; len(p) > 0 && (a.Owner != p[0] || (len(p) > 1 && a.Group != p[1])) {
				return nil
			}
			st, err := rt.adm.EndpointState(rt.ctx, a, wide)
			if err != nil {
				return failErr(err)
			}
			row := listRow{addr: a, state: stateWord(st), online: st.Online, suspended: st.Suspended, damaged: damaged, created: r.Created, waiting: st.Waiting, labels: r.Labels}
			if damaged {
				row.state = "damaged"
			}
			rows = append(rows, row)
			return nil
		}
		for _, r := range recs {
			if err := add(recordAddress(r), r, false); err != nil {
				return err
			}
		}
		for _, b := range bad {
			if a, err := sap.AddressFromFlat(b.Key); err == nil { // an entry under another key is no endpoint's
				if err := add(a, store.Record{}, true); err != nil {
					return err
				}
			}
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].addr.String() < rows[j].addr.String() })
		if rt.in.json {
			items := make([]listEntryJSON, 0, len(rows))
			for _, r := range rows {
				items = append(items, listEntryJSON{Address: r.addr.String(), Owner: r.addr.Owner, Group: r.addr.Group, Name: r.addr.Instance, Online: r.online, Suspended: r.suspended, Damaged: r.damaged})
			}
			writeJSON(stdout, struct {
				Endpoints []listEntryJSON `json:"endpoints"`
			}{items})
			return nil
		}
		if len(rows) == 0 {
			fmt.Fprintln(stdout, "No endpoints.")
			return nil
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		// Every row prints every cell, so a line stands alone; --wide shows the address in place of NAME.
		head := "OWNER\tGROUP\tNAME\tADDRESS\tSTATE"
		if wide {
			head = "OWNER\tGROUP\tADDRESS\tSTATE\tCREATED\tWAITING\tLABELS"
		}
		fmt.Fprintln(tw, head)
		for _, r := range rows {
			owner, group, addr := config.Clean(r.addr.Owner), config.Clean(r.addr.Group), config.Clean(r.addr.String())
			line := fmt.Sprintf("%s\t%s\t%s\t%s\t%s", owner, group, config.Clean(r.addr.Instance), addr, r.state)
			if wide {
				line = fmt.Sprintf("%s\t%s\t%s\t%s", owner, group, addr, r.state)
			}
			if wide {
				created := "-"
				if r.created != "" {
					created = utcMinute(r.created)
				}
				line += fmt.Sprintf("\t%s\t%d\t%s", created, r.waiting, labelPairs(r.labels))
			}
			fmt.Fprintln(tw, line)
		}
		return failErr(tw.Flush())
	})
}

// badPrefix is the error of a value that is not an owner or owner.group prefix. Its text breaks before the examples,
// so that a fold never splits "write acme or acme.demo"; the JSON message is the one line.
func badPrefix() *cliframe.Error {
	return cliframe.Usagef("not an owner or owner.group prefix (the value is not shown): write acme or acme.demo").
		WithText("not an owner or owner.group prefix (the value is not shown):\n  write acme or acme.demo")
}
