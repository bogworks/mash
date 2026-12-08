// Package policycutoff computes which flowing sender to receiver pairs a new policy file would cut off (REQ-008), and
// renders the plan lines that name them.
//
// It is switched off: no program imports it, and the release guard refuses it in a released binary (ADR 0129). It
// computes and prints text only; it stops nothing, has no flag and changes no stream, so apply is unchanged.
package policycutoff

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/listset"
	"github.com/bogworks/mash/internal/policylookback"
	"github.com/bogworks/mash/internal/sap"
)

// Cut is one pair with stored mail from the look-back window that the new file would stop.
type Cut struct {
	From, To sap.Address
	Count    int       // stored messages in the window, as the look-back counted them
	Newest   time.Time // the stored time of the newest of them
	Reason   string    // why the file stops the pair, in one short phrase
}

// Compute returns the pairs of look that the compiled endpoint templates c would deny mail on, sorted by From then To
// (string order of the dotted form).
//
// A pair is cut when From has a template in c and that template does not reach To for mail. A sender with no template
// in c is skipped: the file does not decide for an endpoint it does not compile. Look.Foreign and look.Unreadable are
// not used here; IncompleteWarnings reports the latter.
func Compute(ls listset.ListSet, c *listset.CompiledEndpoints, look policylookback.Result) ([]Cut, error) {
	var cuts []Cut
	for _, p := range look.Pairs {
		from, to := p.From.String(), p.To.String()
		if !slices.ContainsFunc(c.Endpoints, func(e listset.EndpointTemplate) bool { return e.Sender == from }) {
			continue
		}
		reach, err := listset.ReachOfEndpoint(c, from, []string{to})
		if err != nil {
			return nil, fmt.Errorf("policycutoff: reach of %s: %w", from, err)
		}
		if slices.Contains(reach[listset.Mail], to) {
			continue
		}
		cuts = append(cuts, Cut{From: p.From, To: p.To, Count: p.Count, Newest: p.Newest, Reason: reason(ls, p.From, p.To)})
	}
	slices.SortFunc(cuts, func(a, b Cut) int {
		if d := strings.Compare(a.From.String(), b.From.String()); d != 0 {
			return d
		}
		return strings.Compare(a.To.String(), b.To.String())
	})
	return cuts, nil
}

func reason(ls listset.ListSet, from, to sap.Address) string {
	for _, s := range ls.Senders {
		if s.Sender == from.String() && slices.Contains(s.Deny, to.String()) {
			return "a deny exception stops it"
		}
	}
	if from.Group == to.Group {
		return fmt.Sprintf("group %s keeps mail closed", from.Group)
	}
	return fmt.Sprintf("no rule lets %s mail %s", from.Group, to.Group)
}

// Lines renders one aligned line per cut:
//
//	acme.dev.bob -> acme.ops.alice    9 messages; no rule lets dev mail ops
func Lines(cuts []Cut) []string {
	pairs := make([]string, len(cuts))
	width := 0
	for i, c := range cuts {
		pairs[i] = c.From.String() + " -> " + c.To.String()
		width = max(width, len(pairs[i]))
	}
	lines := make([]string, len(cuts))
	for i, c := range cuts {
		n := fmt.Sprintf("%d messages", c.Count)
		if c.Count == 1 {
			n = "1 message"
		}
		lines[i] = fmt.Sprintf("%-*s    %s; %s", width, pairs[i], n, c.Reason)
	}
	return lines
}

// IncompleteWarnings returns one warning per mailbox the look-back could not read, in order, and a last one when a
// mailbox held more stored mail than was read. The error text of an unreadable mailbox is not shown.
func IncompleteWarnings(look policylookback.Result) []string {
	var out []string
	for _, u := range look.Unreadable {
		out = append(out, "warning: look-back incomplete: could not read mailbox "+u.Address.String())
	}
	if look.Capped {
		out = append(out, "warning: look-back incomplete: a mailbox held more stored mail than was read; the pairs shown are a floor")
	}
	return out
}
