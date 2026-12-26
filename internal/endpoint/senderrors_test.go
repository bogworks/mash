package endpoint

import (
	"errors"
	"testing"
)

// The commands print these texts.
func TestSendErrorTexts(t *testing.T) {
	cause := errors.New("nats: connection closed")
	for _, c := range []struct {
		err  error
		want string
	}{
		{&TooLargeError{Size: 9, Limit: 8, ServerMax: true}, "mash: message is 9 bytes with headers; this server " +
			"accepts at most 8 (its max_payload). Send a smaller message or put the content in a file and send the path."},
		{&TooLargeError{Size: 9, Limit: 8}, "mash: message is 9 bytes with headers; the limit is 8"},
		{&PublishError{To: "a.b.c", Err: cause}, "mash: send to a.b.c: nats: connection closed"},
		{&RelayOriginError{Seq: 3}, "mash: message #3 names no sender that can be declared as the origin of a relay"},
		{&RelayOriginError{Seq: 3, Cause: cause}, "mash: no message #3 in your inbox to relay"},
	} {
		if got := c.err.Error(); got != c.want {
			t.Errorf("got %q\nwant %q", got, c.want)
		}
	}
}
