package endpoint

import "context"

// InboxBounds is the inbox stream's creation time (unix nanoseconds, the stream's identity) and its first and last sequence as of now. It is
// what the MCP Events source reads to place a cursor; it reads nothing from the stream and acks nothing.
func (e *Endpoint) InboxBounds(ctx context.Context) (created int64, first, last uint64, err error) {
	s, err := e.inbox(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	info := s.CachedInfo()
	return info.Created.UnixNano(), info.State.FirstSeq, info.State.LastSeq, nil
}

// InboxStreamName is the inbox stream's name.
func (e *Endpoint) InboxStreamName() string { return e.ident.InboxStream() }
