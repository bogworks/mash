package admin

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bogworks/mash/internal/sap"
)

// ErrInboxTakesNoMail is what PublishMail returns when no stream takes the mail subject of the endpoint: its inbox is
// parked (suspended) or does not exist.
var ErrInboxTakesNoMail = errors.New("the endpoint's inbox takes no mail")

// PublishMail stores one mail message in the inbox of addr: it publishes body, with header, on the endpoint's mail
// subject and returns the stream sequence the inbox acknowledged. It is a plain publish over the admin connection, so
// the message carries no Agent-Sender header: a receiver labels it absent. The caller sets every header it wants.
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
	return ack.Sequence, nil
}

// mailScanSlack is how far before the time a caller names a stored message may be dated and still be read: the server
// stamps the message, the caller's clock named the time.
const mailScanSlack = time.Minute

// HasMail reports whether the inbox of addr holds a message on its mail subject with header hdr set and Nats-Msg-Id
// msgID, stored since since. See MailByID.
func (a *Admin) HasMail(ctx context.Context, addr sap.Address, hdr, msgID string, since time.Time) (bool, error) {
	_, found, err := a.MailByID(ctx, addr, hdr, msgID, since)
	return found, err
}

// MailByID returns the body of the newest message in the inbox of addr on its mail subject with header hdr set and
// Nats-Msg-Id msgID, stored since since. It reads the stream from the newest message back and stops at the first one
// stored before since (less a minute), so it reads only the mail of that window. It writes nothing. A missing inbox
// stream holds no mail.
func (a *Admin) MailByID(ctx context.Context, addr sap.Address, hdr, msgID string, since time.Time) (body []byte, found bool, err error) {
	if err := addr.Validate(); err != nil {
		return nil, false, fmt.Errorf("mash: read mail: %w", err)
	}
	s, err := a.js.Stream(ctx, addr.InboxStream())
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("mash: inbox stream of %s: %w", addr, err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("mash: inbox stream of %s: %w", addr, err)
	}
	st := info.State
	for seq := st.LastSeq; st.Msgs > 0 && seq >= st.FirstSeq && seq > 0; seq-- {
		m, err := s.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue // gone: expired or deleted
		}
		if err != nil {
			return nil, false, fmt.Errorf("mash: inbox stream of %s message %d: %w", addr, seq, err)
		}
		if m.Time.Before(since.Add(-mailScanSlack)) {
			return nil, false, nil
		}
		if m.Subject == addr.MailSubject() && m.Header.Get(hdr) != "" && m.Header.Get(jetstream.MsgIDHeader) == msgID {
			return m.Data, true, nil
		}
	}
	return nil, false, nil
}
