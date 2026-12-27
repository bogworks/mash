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
	if len(r.Names) > 0 {
		shown := r.Names[:min(len(r.Names), noticeNames)]
		parts := make([]string, len(shown))
		for i, n := range shown {
			parts[i] = n.Name
			// one message needs no number, and numbers that miss some messages would mislead
			if r.Count > 1 && r.Complete {
				parts[i] += " (" + strconv.Itoa(n.N) + ")"
			}
		}
		switch others := len(r.Names) - len(shown); {
		case others == 1:
			parts = append(parts, "1 other")
		case others > 1:
			parts = append(parts, strconv.Itoa(others)+" others")
		}
		list := parts[0]
		if last := len(parts) - 1; last > 0 {
			list = strings.Join(parts[:last], ", ") + " and " + parts[last]
		}
		lead := "They say they are from "
		if r.Count == 1 {
			lead = "It says it is from "
		}
		lines = append(lines, lead+list+"; nothing proves it.")
	}
	return strings.Join(append(lines, "If you expected mail from them, ask them to send it again."), "\n")
}
