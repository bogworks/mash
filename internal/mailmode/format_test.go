package mailmode

import (
	"strings"
	"testing"
	"time"
)

// every trust label mash words.
var trustLabels = []string{"verified", "claimed", "absent", "forged", "malformed", "unknown-signer", "stale", "refused"}

func TestHeaderLinesFitWidth(t *testing.T) {
	long := "averyveryverylongowner.averylonggroupname.averylonginstancename"
	at := time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC)
	var hs []Header
	for i, tr := range trustLabels {
		hs = append(hs, Header{Number: 1000000 + i, From: long, Trust: tr, Kind: "question", Urgent: true, New: true,
			At: at, Preview: "this preview is much longer than any line has room for, so it is cut"})
	}
	hs = append(hs, Header{Number: 7, From: "日本語日本語日本語日本語日本語日本語.dev.alice", Trust: "unknown-signer", Kind: "blocker",
		At: at, Preview: "日本語のメッセージはとても長いです。日本語のメッセージはとても長いです。"})
	for i, l := range HeaderLines(hs, 1000001) {
		if w := width(l); w > Width {
			t.Errorf("line %d is %d columns: %q", i, w, l)
		}
		if i < len(trustLabels) && !strings.Contains(l, trustLabels[i]) {
			t.Errorf("line %d lost its trust label %q: %q", i, trustLabels[i], l)
		}
		if i < len(trustLabels) && !strings.Contains(l, "question!") {
			t.Errorf("line %d lost the urgent mark: %q", i, l)
		}
	}
}

func TestSenderCutInTheMiddle(t *testing.T) {
	got := cutMiddle("acme.dev.bob.is.very.long", senderCols)
	if width(got) != senderCols || !strings.Contains(got, "…") || !strings.HasPrefix(got, "acme.dev") || !strings.HasSuffix(got, "y.long") {
		t.Errorf("cutMiddle = %q (%d columns)", got, width(got))
	}
	if got := cutMiddle("acme.dev.bob", senderCols); got != "acme.dev.bob" {
		t.Errorf("a short sender was cut: %q", got)
	}
	if got := cutMiddle("123456789012345678", senderCols); got != "123456789012345678" {
		t.Errorf("18 columns exactly was cut: %q", got)
	}
}

func TestHeaderLineShape(t *testing.T) {
	h := Header{Number: 38, From: "acme.dev.bob", Trust: "verified", Kind: "task", Urgent: true, New: true,
		At: time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC), Preview: "build is green"}
	want := ">N  38 acme.dev.bob       verified       task!     12-09 11:00 build is green"
	if got := HeaderLine(h, true, 3); got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	h.New, h.Urgent = false, false
	if got := HeaderLine(h, false, 3); !strings.HasPrefix(got, "    38 acme.dev.bob") || strings.Contains(got, "!") {
		t.Errorf("got %q", got)
	}
}

func TestFormatMessage(t *testing.T) {
	m := Message{Header: Header{Number: 38, From: "acme.dev.bob", Trust: "verified", Kind: "task", Urgent: true,
		At: time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC)}, ReplyTo: 12,
		Body: "The build is green.\n\n\tindented " + strings.Repeat("x", 200)}
	got := FormatMessage(m)
	want := []string{"Message 38", "From:     acme.dev.bob", "Sent:     2026-12-09 11:00 UTC", "Kind:     task, urgent",
		"Trust:    verified", "Reply-to: 12", "> The build is green.", "> "}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("line %d = %q, want %q", i, got[i], w)
		}
	}
	for i, l := range got {
		if width(l) > Width {
			t.Errorf("line %d is %d columns", i, width(l))
		}
		if i >= 6 && !strings.HasPrefix(l, "> ") {
			t.Errorf("line %d is not quoted: %q", i, l)
		}
	}
}
