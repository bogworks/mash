package delivery

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/sap"
)

func gMail(seq uint64, body string) render.Mail {
	return render.Mail{Seq: seq, From: "b", Trust: sap.TrustVerified, At: time.Unix(1000+int64(seq), 0).UTC(), Body: []byte(body), Kind: "task"}
}

// The spool entry of a message is the same bytes it was, and a spooled message comes back as the same Mail.
func TestGoldenEntryAndMailRoundTrip(t *testing.T) {
	m := gMail(7, "hi")
	b, err := json.Marshal(EntryOf(m))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"seq":7,"from":"b","trust":"verified","kind":"task","at":"1970-01-01T00:16:47Z","body":"aGk="}`
	if string(b) != want {
		t.Fatalf("entry %s\nwant  %s", b, want)
	}
	if got := MailOf(EntryOf(m)); !reflect.DeepEqual(got, m) {
		t.Fatalf("round trip %+v", got)
	}
}
