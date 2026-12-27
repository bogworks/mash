package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/bogworks/mash/internal/endpoint"
)

// noticeNames is how many claimed names the notice gives before "and N others".
const noticeNames = 3

// refusedNotice is what the hook tells the session about mail refused as not verified (ADR 0319). A name is only what
// the message claims: it is shown only in the form of an address (endpoint.ClaimedSender), and never as proven. Nothing
// else of the message is in it.
func refusedNotice(r endpoint.NewRefusals) string {
	head := fmt.Sprintf("mash: %d messages were refused and are not shown: the sender could not be verified.", r.Count)
	if r.Count == 1 {
		head = "mash: 1 message was refused and is not shown: the sender could not be verified."
	}
	lines := []string{head}
	ask := "If you expected mail, ask its sender to send it again."
	if len(r.Names) > 0 {
		ask = "If you expected mail from them, ask them to send it again."
		shown := r.Names[:min(len(r.Names), noticeNames)]
		parts := make([]string, len(shown))
		// some messages claim no address, or the senders file no longer holds them all: the list says it is partial
		named := 0
		for _, n := range r.Names {
			named += n.N
		}
		partial := !r.Complete || named < r.Count
		for i, n := range shown {
			parts[i] = n.Name
			// one message needs no number, and numbers that miss some messages would mislead
			if r.Count > 1 && r.Complete {
				parts[i] += " (" + strconv.Itoa(n.N) + ")"
			}
		}
		switch others := len(r.Names) - len(shown); {
		case partial:
		case others == 1:
			parts = append(parts, "1 other")
		case others > 1:
			parts = append(parts, strconv.Itoa(others)+" others")
		}
		list := strings.Join(parts, ", ")
		if last := len(parts) - 1; partial {
			list += ", among others"
		} else if last > 0 {
			list = strings.Join(parts[:last], ", ") + " and " + parts[last]
		}
		lead := "They say they are from "
		if r.Count == 1 {
			lead = "It says it is from "
		}
		lines = append(lines, lead+list+"; nothing proves it.")
	}
	return strings.Join(append(lines, ask), "\n")
}
