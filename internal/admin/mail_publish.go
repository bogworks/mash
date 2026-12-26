package admin

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/storedmsg"
)

// ErrInboxTakesNoMail is what PublishMail returns when no stream takes the mail subject of the endpoint: its inbox is
// parked (suspended) or does not exist.
var ErrInboxTakesNoMail = errors.New("the endpoint's inbox takes no mail")

// ErrDuplicateMail is what PublishMail returns when the inbox already holds a message with the same Nats-Msg-Id: the
// server acknowledges the publish as a duplicate and does not store it.
var ErrDuplicateMail = errors.New("a message with this id is already stored, so this one was not")

// PublishMail stores one mail message in the inbox of addr: it publishes body, with header, on the endpoint's mail
// subject and returns the stream sequence the inbox acknowledged. It is a plain publish over the admin connection, so
// the message carries no Agent-Sender header: a receiver labels it absent. The caller sets every header it wants. A
// publish the server drops as a duplicate is ErrDuplicateMail.
func (a *Admin) PublishMail(ctx context.Context, addr sap.Address, header nats.Header, body []byte) (uint64, error) {
	if err := addr.Validate(); err != nil {
		return 0, fmt.Errorf("mash: publish mail: %w", err)
	}
	msg := nats.NewMsg(addr.MailSubject())
	msg.Data = body
	for k, v := range header {
		msg.Header[k] = append([]string(nil), v...)
	}
	ack, err := a.js.PublishMsg(ctx, msg)
	if errors.Is(err, jetstream.ErrNoStreamResponse) || errors.Is(err, nats.ErrNoResponders) {
		return 0, ErrInboxTakesNoMail
	}
	if err != nil {
		return 0, fmt.Errorf("mash: publish mail to %s: %w", addr, err)
	}
	if ack.Duplicate {
		return 0, ErrDuplicateMail
	}
	return ack.Sequence, nil
}

// mailScanSlack is how far before the time a caller names a stored message may be dated and still be read: the server
// stamps the message, the caller's clock named the time. It is the clock skew a receiver of a credential allows
// (internal/credswap).
const mailScanSlack = 5 * time.Minute

// HasMail reports whether the inbox of addr holds a message on its mail subject with header hdr set and Nats-Msg-Id
// msgID, stored since since, whose body match accepts (nil accepts any). Anyone who may publish to the inbox can use an
// id first, so a message match refuses is skipped and the scan goes on. It reads the stream from the newest message
// back and stops at the first one the server stored before since (less 5 minutes), so it reads only the mail of that
// window. A message that is no mail (storedmsg.IsMail) or whose headers cannot be shown is passed over. It writes nothing. A missing inbox stream holds no mail.
func (a *Admin) HasMail(ctx context.Context, addr sap.Address, hdr, msgID string, since time.Time, match func(body []byte) bool) (bool, error) {
	if err := addr.Validate(); err != nil {
		return false, fmt.Errorf("mash: has mail: %w", err)
	}
	s, err := a.js.Stream(ctx, addr.InboxStream())
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("mash: inbox stream of %s: %w", addr, err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		return false, fmt.Errorf("mash: inbox stream of %s: %w", addr, err)
	}
	st := info.State
	for seq := st.LastSeq; st.Msgs > 0 && seq >= st.FirstSeq && seq > 0; seq-- {
		m, err := storedmsg.GetFrom(ctx, a.nc, info.Config, seq, "")
		if errors.Is(err, jetstream.ErrMsgNotFound) || errors.Is(err, storedmsg.ErrHidden) {
			continue // gone: expired or deleted; or not one that mash sent
		}
		if err != nil {
			return false, fmt.Errorf("mash: inbox stream of %s message %d: %w", addr, seq, err)
		}
		if m.Time.Before(since.Add(-mailScanSlack)) {
			return false, nil
		}
		if storedmsg.IsMail(addr.MailSubject(), m.Subject, m.Header) && m.Header.Get(hdr) != "" && m.Header.Get(jetstream.MsgIDHeader) == msgID && (match == nil || match(m.Data)) {
			return true, nil
		}
	}
	return false, nil
}
