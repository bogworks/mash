package delivery

import (
	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/kind"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/spool"
)

// Deliverer writes one channel event to the Claude session. A nil error
// means it was written; only then is the mail acked.
type Deliverer func(text string, meta map[string]string) error

// StateLocation is where an endpoint's state (spool, relay counters) lives under the state directory: its owner and its
// flat key, so two endpoints that share an instance token never share a directory. An invalid address is an error.
func StateLocation(cfg config.Config) (owner, name string, err error) {
	id, err := cfg.Identity()
	if err != nil {
		return "", "", err
	}
	return id.Owner, id.Flat(), nil
}

// SpoolDir is the spool directory of the endpoint cfg configures (see StateLocation).
func SpoolDir(cfg config.Config) (string, error) {
	o, n, err := StateLocation(cfg)
	if err != nil {
		return "", err
	}
	return SpoolDirOf(cfg.StateDir, o, n), nil
}

// SpoolDirOf is the spool directory of endpoint name of owner under stateDir.
func SpoolDirOf(stateDir, owner, name string) string {
	return spool.Dir(stateDir, owner, name)
}

// EntryOf is a message as the spool keeps it.
func EntryOf(m render.Mail) spool.Entry {
	return spool.Entry{Seq: m.Seq, Stream: m.Stream, From: m.From, Trust: string(m.Trust), Instance: m.Instance, Owner: m.Owner, At: m.At, Body: m.Body,
		Urgent: m.Urgent, Kind: string(m.Kind.Norm()), ReplyTo: m.ReplyTo, Via: m.Via}
}

// MailOf is a spooled message as render shows it.
func MailOf(e spool.Entry) render.Mail {
	return render.Mail{Seq: e.Seq, Stream: e.Stream, From: e.From, Trust: sap.Trust(e.Trust), Instance: e.Instance, Owner: e.Owner, At: e.At, Body: e.Body,
		Urgent: e.Urgent, Kind: kind.Of(e.Kind), ReplyTo: e.ReplyTo, Via: e.Via, Redelivered: e.Redelivered}
}
