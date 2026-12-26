package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/bogworks/mash/internal/cellwidth"
	"github.com/bogworks/mash/internal/cliframe"
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/sap"
)

const endpointDeleteUsage = `Usage: mashctl endpoint delete <address> [--yes] [--dry-run] [--json]
  address    the endpoint, as owner.group.name
  --yes      do not ask
  --dry-run  print what would change, and change nothing
  --json     print the result as JSON
  Deletes the endpoint, its inbox and its credentials. The address can never be
  used again.
  Without --yes it asks you to type the address, and needs a terminal for that.
Example:
  mashctl endpoint delete acme.demo.bob
`

// stdinIsTerminal says whether standard input is a terminal; a test replaces it.
var stdinIsTerminal = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// confirmStdin is where the typed confirmation is read from; a test replaces it.
var confirmStdin = func() io.Reader { return os.Stdin }

var endpointDeleteSpec = epSpec{
	name: "delete", usage: endpointDeleteUsage, flags: []string{"--yes", "--dry-run"}, min: 1, max: 1,
	need:  "the endpoint address (owner.group.name)",
	check: checkAddress,
}

// writeJSON prints v as JSON and a newline: indented at a terminal, one compact line otherwise.
func writeJSON(w io.Writer, v any) {
	_ = cliframe.WriteJSON(w, v)
}

// inboxWords is how a message count is said: "the 3 messages in its inbox", "its empty inbox".
func inboxWords(n uint64) string {
	switch n {
	case 0:
		return "its empty inbox"
	case 1:
		return "the 1 message in its inbox"
	}
	return fmt.Sprintf("the %d messages in its inbox", n)
}

// dryRunInbox is what the dry run says about the inbox: "and its empty inbox", or, when the inbox stream is already
// gone, "(its inbox is already missing)".
func dryRunInbox(res retireResult) string {
	if !res.hadInbox {
		return "(its inbox is already missing)"
	}
	return "and " + inboxWords(res.messages)
}

// deleteJSON is the JSON of a delete.
type deleteJSON struct {
	Address         string `json:"address"`
	Deleted         bool   `json:"deleted"`
	MessagesDeleted uint64 `json:"messages_deleted"`
	DryRun          bool   `json:"dry_run"` // false unless --dry-run
	CancelledAgain  int    `json:"cancelled_again,omitempty"`
	// RevocationsPutBack is the lost revocations of other keys that the write under a policy put back.
	RevocationsPutBack int `json:"revocations_put_back,omitempty"`
}

// deleteDetailJSON is the JSON of a delete with --detail: the proof arrays are here and only here, as in the text.
type deleteDetailJSON struct {
	deleteJSON
	ProvedByApplied []string `json:"proved_by_applied_record,omitempty"`
	ProvedByStored  []string `json:"proved_by_stored_record,omitempty"`
}

// confirmDelete asks the person to type the address. It runs after the endpoint is found and its messages counted, and
// before anything changes. The question goes to prompt (stderr with --json, so stdout stays one object).
func confirmDelete(prompt io.Writer, addr sap.Address, messages uint64) error {
	if !stdinIsTerminal() {
		return cliframe.Failf("mashctl endpoint delete needs a terminal to type the address").WithHint("mashctl endpoint delete --help")
	}
	fmt.Fprintf(prompt, "This deletes %s and %s.\nMail that arrives before it is gone is lost too. It cannot be undone.\nType the address to confirm: ", addr, inboxWords(messages))
	line, err := bufio.NewReader(confirmStdin()).ReadString('\n')
	if err != nil && line == "" {
		fmt.Fprintln(prompt)
		return cliframe.Failf("that was not the address; nothing was deleted")
	}
	if strings.TrimRight(line, "\r\n") != addr.String() {
		return cliframe.Failf("that was not the address; nothing was deleted")
	}
	return nil
}

// runEndpointDelete is `mashctl endpoint delete`.
func runEndpointDelete(args []string, g cliframe.Global, env func(string) string, lookup config.Lookup, stdout, stderr io.Writer) int {
	if helpAsked(args) {
		fmt.Fprint(stdout, endpointDeleteUsage)
		return 0
	}
	in, err := parseEpInput(endpointDeleteSpec, args, g)
	if err != nil {
		return cliframe.ReportFold(stdout, stderr, err, jsonRequested(args))
	}
	words := []string{"mashctl endpoint delete", in.addr.String()}
	if in.flags["--dry-run"] { // or running it would do what the person only asked to see
		words = append(words, "--dry-run")
	}
	opts := retireOpts{list: in.cmd("mashctl endpoint list"), detail: g.Detail, dryRun: in.flags["--dry-run"], yes: in.flags["--yes"], again: strings.Join(runAgain(g, in.json, words...), " "),
		create: strings.Join(runAgain(g, in.json, "mashctl endpoint create", in.addr.String()), " ")}
	prompt := stdout
	if in.json {
		prompt = stderr
	}
	opts.confirm = func(messages uint64) error { return confirmDelete(prompt, in.addr, messages) }
	res, err := retireAddress(in.addr, opts, env, lookup, stderr)
	if err != nil {
		return epReport(stdout, stderr, err, in.json)
	}
	name := in.addr.String()
	if res.planned {
		if in.json {
			writeJSON(stdout, deleteJSON{Address: name, Deleted: true, MessagesDeleted: res.messages, DryRun: true, CancelledAgain: res.cancelledAgain})
			return 0
		}
		if res.cancelledAgain > 0 {
			fmt.Fprintln(stdout, res.againLine("Would cancel", name, "accepts"))
		}
		if res.cancelOnly {
			return 0
		}
		fmt.Fprintln(stdout, headNameBody("Would delete endpoint", name, dryRunInbox(res)))
		return 0
	}
	if res.again != "" {
		return epReport(stdout, stderr, cliframe.Failf("%s is deleted, but %s", name, notAllChecked(in.addr)).WithWrap().WithHint(res.again), in.json)
	}
	several := fmt.Sprintf("%d keys of it were cancelled.", res.keys)
	if in.json {
		if res.keys > 1 {
			fmt.Fprintln(stderr, several)
		}
		d := deleteJSON{Address: name, Deleted: true, MessagesDeleted: res.messages, CancelledAgain: res.cancelledAgain,
			RevocationsPutBack: res.putBack}
		if g.Detail {
			writeJSON(stdout, deleteDetailJSON{deleteJSON: d, ProvedByApplied: res.proof.Applied, ProvedByStored: res.proof.Stored})
		} else {
			writeJSON(stdout, d)
		}
		return 0
	}
	if res.cancelledAgain > 0 {
		fmt.Fprintln(stdout, res.againLine("Cancelled", name, "accepted"))
	}
	if res.policy != nil {
		fmt.Fprintln(stdout, policyDeletedLine(name, res.policy))
	} else if !res.cancelOnly {
		fmt.Fprintln(stdout, headName("Deleted endpoint", name))
	}
	if res.keys > 1 {
		fmt.Fprintln(stdout, several)
	}
	if res.putBack > 0 {
		fmt.Fprintln(stdout, putBackLine(res.putBack))
	}
	if g.Detail {
		if len(res.proof.Applied) > 0 {
			fmt.Fprint(stdout, proofLine("proved by applied record", res.proof.Applied))
		}
		if len(res.proof.Stored) > 0 {
			fmt.Fprint(stdout, proofLine("proved by stored record", res.proof.Stored))
		}
	}
	if res.renamedTo != "" {
		fmt.Fprint(stdout, keptMarkerLine(res.renamedTo))
	}
	return 0
}

// policyDeletedLine is the success line of a delete under a policy: the write's server count when a write happened,
// else (the removal ran but the key was already gone) only that the credential no longer works. It folds at 80 columns.
func policyDeletedLine(name string, pd *policyDeleted) string {
	if !pd.wrote {
		return cliframe.Fold(fmt.Sprintf("deleted %s; its credential no longer works", name))
	}
	return cliframe.Fold(fmt.Sprintf("deleted %s on %d of %d servers; its credential no longer works", name, pd.servers, pd.servers))
}

// putBackLine says that a write under a policy put back n revocations of other keys that the account had lost.
func putBackLine(n int) string {
	return fmt.Sprintf("Put back %d lost %s.", n, plural(n, "revocation of another key", "revocations of other keys"))
}

// againLine says which keys of name were, or would be, cancelled again: the earlier keys of an endpoint that still had
// its record, all the keys of a deleted one.
func (res retireResult) againLine(verb, name, accept string) string {
	n := res.cancelledAgain
	what := plural(n, "the key", "the keys")
	if res.hadRecord {
		what = plural(n, "an earlier key", "earlier keys")
	}
	return cliframe.Fold(fmt.Sprintf("%s %s of %s again: a server still %s %s", verb, what, name, accept, plural(n, "it", "them")))
}

// keptMarkerLine says where the deleted-marker was kept. On one line when it
// fits in 80 columns, else the path goes on its own indented line.
func keptMarkerLine(path string) string {
	one := fmt.Sprintf("Kept %s (no key), so mash can say this endpoint was deleted; you can remove it.", path)
	if cellwidth.String(one) <= 80 {
		return one + "\n"
	}
	return "Kept this file (no key), so mash can say this endpoint was deleted:\n  " + path + "\n"
}

// proofLine is "label: a, b\n" for the server names, with each name cleaned of control characters; when it is longer than 80
// columns it is folded under the label in 2-space lines, wrapping only between names.
func proofLine(label string, names []string) string {
	clean := make([]string, len(names))
	for i, n := range names {
		clean[i] = config.Clean(n)
	}
	one := label + ": " + strings.Join(clean, ", ")
	if cellwidth.String(one) <= 80 {
		return one + "\n"
	}
	var b strings.Builder
	b.WriteString(label + ":\n")
	line := "  "
	for i, n := range clean {
		if i < len(clean)-1 {
			n += ","
		}
		if line != "  " && cellwidth.String(line+" "+n) > 80 {
			b.WriteString(line + "\n")
			line = "  " + n
			continue
		}
		if line != "  " {
			line += " "
		}
		line += n
	}
	b.WriteString(line + "\n")
	return b.String()
}
