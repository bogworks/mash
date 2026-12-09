package listset

import (
	"fmt"
	"strconv"
	"strings"
)

// The wording and the room arithmetic of REQ-019 (the account limit is measured, checked and shown). Library only:
// nothing calls it yet. Every headline is one line (REQ-012), and none of it changes a template: mash never shortens an
// entry to fit, it says what is full and what to do.

// KiB prints n bytes as KiB: "16 KiB", "1,024 KiB", "1,024.4 KiB". A whole number of KiB prints with no decimals;
// anything else prints one decimal, rounded half up to the nearest tenth, with the thousands separated by commas. A
// size above zero never prints as "0.0": it prints "0.1 KiB". A size below zero prints as zero.
func KiB(n int) string {
	if n <= 0 {
		return "0 KiB"
	}
	if n%1024 == 0 {
		return groupThousands(strconv.Itoa(n/1024)) + " KiB"
	}
	tenths := (int64(n)*10 + 512) / 1024
	if tenths == 0 {
		tenths = 1
	}
	return fmt.Sprintf("%s.%d KiB", groupThousands(strconv.FormatInt(tenths/10, 10)), tenths%10)
}

// groupThousands puts a comma between each group of three digits of a non-negative integer.
func groupThousands(digits string) string {
	var b strings.Builder
	for i, c := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// Room is how many more endpoints fit at the current average size: Ceiling less Endpoints, never below zero.
func (es EndpointSize) Room() int {
	return max(es.Ceiling-es.Endpoints, 0)
}

// moreEndpoints is "room for about N more endpoints", with "endpoint" singular for one.
func moreEndpoints(room int) string {
	if room == 1 {
		return "room for about 1 more endpoint"
	}
	return fmt.Sprintf("room for about %d more endpoints", room)
}

// SizeLine is the one-line size report of plan and show: "size: 16 KiB of 1,024 KiB; room for about 458 more
// endpoints". When Room is zero it ends "no room for another endpoint".
func (es EndpointSize) SizeLine() string {
	line := fmt.Sprintf("size: %s of %s; ", KiB(es.AccountBytes), KiB(es.Limit))
	if room := es.Room(); room > 0 {
		return line + moreEndpoints(room)
	}
	return line + "no room for another endpoint"
}

// percentFull is AccountBytes as a whole percent of Limit, rounded down. It is never above 99 unless the account has
// reached the limit: an account one byte under the limit is 99% full, not 100%.
func (es EndpointSize) percentFull() int {
	if es.Limit <= 0 {
		return 0
	}
	if es.AccountBytes >= es.Limit {
		return int(int64(es.AccountBytes) * 100 / int64(es.Limit))
	}
	return min(int(int64(es.AccountBytes)*100/int64(es.Limit)), 99)
}

// FullWarning is the warning plan, apply and endpoint create print when the room left is under 10% of the ceiling
// (Room*10 < Ceiling, in integers; exactly 10% is not a warning). It reports false, and no text, otherwise, and when
// the ceiling is zero (nothing to compare with). owner is the owner the account belongs to.
func (es EndpointSize) FullWarning(owner string) (string, bool) {
	if es.Ceiling <= 0 || es.Room()*10 >= es.Ceiling {
		return "", false
	}
	return fmt.Sprintf("warning: the account that holds %s is %d%% full: %s", owner, es.percentFull(), moreEndpoints(es.Room())), true
}

// StopMessage is the refusal when the final signed account JWT is over the limit, in two lines so that each is under
// 80 columns: "not applied: SUBJECT: the account that holds OWNER is full", then "  it needs N KiB of LIMIT KiB;
// nothing was changed". subject is what the command names
// first (an endpoint address for create) and is printed as given; needed and limit are in bytes.
func StopMessage(owner string, needed, limit int, subject string) string {
	return fmt.Sprintf("not applied: %s: the account that holds %s is full\n  it needs %s of %s; nothing was changed",
		subject, owner, KiB(needed), KiB(limit))
}

// StopHint is the typeable next step after StopMessage, for the verb that was refused: "create" for endpoint create;
// "apply" (and "plan", which refuses what apply would) for a policy file. Any other verb has no hint and gets "". The
// hint for a policy file is two lines, the command on its own indented line, so that no line passes 80 columns.
func StopHint(verb string) string {
	switch verb {
	case "create":
		return "hint: delete one you no longer use: mashctl endpoint delete NAME"
	case "apply", "plan":
		return "hint: remove exceptions, or delete endpoints you no longer use:\n  mashctl endpoint delete NAME"
	}
	return ""
}
