package endpoint

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/kind"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/store"
)

// What this endpoint asked (ADR 0294). A result wakes an idle session when it answers a blocker, question or task this
// endpoint sent. The signed reply link names a message of the answering endpoint's inbox, but that is its sender's
// claim, so the asker keeps its own note: an empty file asked/<recipient>@<number> in its state folder, written once
// the stream has acknowledged the send. Every way to send goes through SendDetailed and so writes one, and notes
// outlive a restart. Without a note (sent from another state folder, or never acknowledged) a result waits for the next
// turn, as any result did before.

const (
	askedDir = "asked"
	// askedPruneEvery is how often serve removes notes older than the inbox keeps mail.
	askedPruneEvery = 24 * time.Hour
)

// askedFolder is where the notes are; "" without a state folder.
func (e *Endpoint) askedFolder() string {
	if e.cfg.StateDir == "" {
		return ""
	}
	dir, err := SpoolDir(e.cfg)
	if err != nil {
		return ""
	}
	return filepath.Join(dir, askedDir)
}

// askedName is the note's file name for message seq of the inbox of the endpoint with flat key; false when key is no
// address, so a name is only ever built from a parsed one.
func askedName(key string, seq uint64) (string, bool) {
	a, err := sap.AddressFromFlat(key)
	if err != nil || seq == 0 {
		return "", false
	}
	return a.Flat() + "@" + strconv.FormatUint(seq, 10), true
}

// isAskedName reports whether name is one askedName builds.
func isAskedName(name string) bool {
	key, num, ok := strings.Cut(name, "@")
	if !ok {
		return false
	}
	seq, err := strconv.ParseUint(num, 10, 64)
	if err != nil {
		return false
	}
	want, ok := askedName(key, seq)
	return ok && want == name
}

// noteAsked records that this endpoint sent message seq of to's inbox with kind k, when k asks for something. The
// message is already sent: a failure is logged and changes nothing for the caller.
func (e *Endpoint) noteAsked(to string, seq uint64, k kind.Kind) {
	dir := e.askedFolder()
	if dir == "" || !k.Wakes() {
		return
	}
	name, ok := askedName(to, seq)
	if !ok {
		return
	}
	err := os.MkdirAll(dir, 0o700)
	if err == nil {
		var f *os.File
		if f, err = os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			err = f.Close()
		}
	}
	if err == nil { // a recipient made again numbers from 1, so the note may be an old one: it counts from this send
		now := time.Now()
		err = os.Chtimes(filepath.Join(dir, name), now, now)
	}
	if err != nil {
		e.log.Printf("message #%d to %s was sent, but not noted as asked (%v): a result that answers it will not wake this session", seq, sap.Display(to), err)
	}
}

// answersAsk reports whether m is a result that answers a blocker, question or task this endpoint sent to m's sender.
func (e *Endpoint) answersAsk(m render.Mail) bool {
	if m.Kind.Norm() != kind.Result || m.Trust != sap.TrustVerified || m.ReplyTo == 0 {
		return false
	}
	dir := e.askedFolder()
	name, ok := askedName(m.From, m.ReplyTo)
	if dir == "" || !ok {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

// wakes reports whether m wakes an idle session: its kind does, or it answers what this endpoint asked. The note may be
// written just after the answer arrives, so ask again when the wake is decided.
func (e *Endpoint) wakes(m render.Mail) bool { return m.Kind.Wakes() || e.answersAsk(m) }

// askedReadDir lists the notes; replaceable in tests.
var askedReadDir = os.ReadDir

// startPruneAsked runs pruneAsked once per askedPruneEvery, one run at a time, and does not wait for it: the lease
// refresh that calls it must not be held up by a slow disk.
func (e *Endpoint) startPruneAsked(now time.Time) {
	if now.Sub(e.askedPruned) < askedPruneEvery || !e.askedPruning.CompareAndSwap(false, true) {
		return
	}
	e.askedPruned = now
	go func() {
		defer e.askedPruning.Store(false)
		e.pruneAsked(now)
	}()
}

// pruneAsked removes the notes older than the inbox keeps mail. It touches no other file.
func (e *Endpoint) pruneAsked(now time.Time) {
	dir := e.askedFolder()
	if dir == "" {
		return
	}
	keep := store.InboxMaxAge
	if info := e.bindInfo.Load(); info != nil && info.Config.MaxAge > 0 {
		keep = info.Config.MaxAge
	}
	des, err := askedReadDir(dir)
	if err != nil {
		return // nothing asked yet, or unreadable: tried again next time
	}
	for _, d := range des {
		if !isAskedName(d.Name()) {
			continue
		}
		if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() && now.Sub(fi.ModTime()) > keep {
			_ = os.Remove(filepath.Join(dir, d.Name()))
		}
	}
}
