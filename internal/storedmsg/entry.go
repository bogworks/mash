package storedmsg

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"
)

// SignatureHeader is the header of a stored entry that holds the administrator's signature, in base64. It is a header
// and not a part of the value: a server's answer that was stored as an entry has the server's headers twice, or none.
const SignatureHeader = "Mash-Entry-Signature"

// entryPurpose is the first line of the signed bytes. It keeps the signature apart from every other use of the key, and
// names the version of this format.
const entryPurpose = "MASH-SIGNED-ENTRY-V1"

// The headers a KV client writes beside the value: the revision a write replaces, and those of a delete marker.
const (
	hdrExpected = jetstream.ExpectedLastSubjSeqHeader
	hdrRollup   = jetstream.MsgRollup
	hdrOp       = "KV-Operation"
)

// Why an answer is not a usable entry. Each of them is an ErrNotEntry.
var (
	// ErrUnsigned: a plain entry in every way, without a signature.
	ErrUnsigned = fmt.Errorf("it is not signed by the administrator: %w", ErrNotEntry)
	// ErrBadSignature: signed, but not by this account's key, or for another entry or value.
	ErrBadSignature = fmt.Errorf("its signature is not the administrator's for this entry: %w", ErrNotEntry)
	// ErrUnknownForm: the answer shows other headers than a server's answer with an entry does, or hides some.
	ErrUnknownForm = fmt.Errorf("the server's answer does not have the form of an entry: %w", ErrNotEntry)
)

// Entry is one entry of a KV bucket as it was read. Key and Revision are the server's; with an error, a value
// that is not known to be the server's is left out.
type Entry struct {
	Key      string
	Revision uint64
	Value    []byte
	Deleted  bool // a delete marker: Value is empty
}

func signedBytes(bucket, key string, value []byte) []byte {
	return append([]byte(entryPurpose+"\n"+bucket+"\n"+key+"\n"), value...)
}

// PutEntry writes value as the entry key of bucket, signed with the account's identity key. rev is the revision it
// replaces, 0 for a key that was never written. Every write of an entry that ReadEntry or a StoredReader reads goes through here.
func PutEntry(ctx context.Context, js jetstream.JetStream, account nkeys.KeyPair, bucket, key string, value []byte, rev uint64) (uint64, error) {
	sig, err := account.Sign(signedBytes(bucket, key, value))
	if err != nil {
		return 0, fmt.Errorf("mash: sign %s: %w", key, err)
	}
	m := nats.NewMsg("$KV." + bucket + "." + key)
	m.Header.Set(SignatureHeader, base64.StdEncoding.EncodeToString(sig))
	m.Data = value
	ack, err := js.PublishMsg(ctx, m, jetstream.WithExpectLastSequencePerSubject(rev))
	if err != nil {
		return 0, err
	}
	return ack.Sequence, nil
}

// ReadEntry is the one reader of entries the administrator signs. m is a server's answer to a direct get of the entry key
// of bucket, or of the bucket's newest entry when key is "". account is the account's public key; it comes from the
// caller's own files, never from the server.
//
// The answer is the entry only if it shows exactly the server's four headers, the revision the write replaced and the
// signature, each once; its header block has no byte more than these take; it is of this bucket and key; and the
// signature is good for bucket, key and value. Anything else is an ErrNotEntry. An entry that is not there is
// jetstream.ErrKeyNotFound. Any other error is the server's own: the entry was not read.
//
// The form is checked because anybody who may ask the server for a message can have the answer stored under a key of the
// bucket. An old signed entry would come back that way. Then the server's headers are there twice, unless some of them
// are hidden, and a hidden one leaves the block larger than what it shows.
func ReadEntry(m *nats.Msg, bucket, key, account string) (Entry, error) {
	if len(m.Header["Status"]) > 0 && len(m.Header[hdrSequence]) == 0 {
		return Entry{}, serverStatus(m)
	}
	if headerSize(m) != shownSize(m) {
		return Entry{}, ErrUnknownForm // something is hidden, and it may be the server's own headers: the shown ones are nobody's
	}
	e := Entry{}
	if v := m.Header[hdrSequence]; len(v) > 0 { // the server's own value is the last one
		e.Revision, _ = strconv.ParseUint(v[len(v)-1], 10, 64)
	}
	subject := lastValue(m.Header, hdrSubject)
	prefix := "$KV." + bucket + "."
	if strings.HasPrefix(subject, prefix) {
		e.Key = strings.TrimPrefix(subject, prefix)
	}
	for _, h := range added {
		if len(m.Header[h]) > 1 {
			return e, ErrNotEntry
		}
	}
	for _, h := range added {
		if len(m.Header[h]) == 0 {
			return e, ErrUnknownForm
		}
	}
	if e.Revision == 0 {
		return e, ErrUnknownForm
	}
	if e.Key == "" || key != "" && e.Key != key || m.Header[hdrStream][0] != "KV_"+bucket {
		return e, ErrNotEntry
	}
	stored := nats.Header{}
	for h, v := range m.Header {
		if !slices.Contains(added, h) {
			stored[h] = v
		}
	}
	var err error
	if e.Deleted, err = checkStored(stored, bucket, e.Key, m.Data, account); err != nil || e.Deleted {
		return e, err
	}
	e.Value = m.Data
	return e, nil
}

// checkStored says what the entry key of bucket is, which was stored with the headers h and the value value: a delete
// marker, or an entry the account signed. Any other is an ErrNotEntry.
func checkStored(h nats.Header, bucket, key string, value []byte, account string) (deleted bool, err error) {
	marker := len(h[hdrOp]) > 0
	for k, v := range h {
		ok := len(v) == 1
		switch k {
		case hdrExpected:
			ok = ok && digits(v[0])
		case SignatureHeader:
			ok = ok && !marker
		case hdrOp:
			ok = ok && (v[0] == "DEL" || v[0] == "PURGE") && len(value) == 0
		case hdrRollup:
			ok = ok && marker && v[0] == jetstream.MsgRollupSubject
		default:
			ok = false
		}
		if !ok {
			return false, ErrUnknownForm
		}
	}
	if marker {
		return true, nil
	}
	sig := h[SignatureHeader]
	if len(sig) == 0 {
		return false, ErrUnsigned
	}
	if len(h[hdrExpected]) == 0 {
		return false, ErrUnknownForm // mash signs no entry without it
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(sig[0])
	if err != nil {
		return false, ErrBadSignature
	}
	if !nkeys.IsValidPublicAccountKey(account) {
		return false, errors.New("mash: no account key to check the entry with")
	}
	pub, err := nkeys.FromPublicKey(account)
	if err != nil {
		return false, err
	}
	if pub.Verify(signedBytes(bucket, key, value), raw) != nil {
		return false, ErrBadSignature
	}
	return false, nil
}

// serverStatus is the error of an answer that shows a status and no message. The server's own shows nothing else, except
// the subject that nobody answers. A stored message can show a status too, but then it hides the server's headers.
func serverStatus(m *nats.Msg) error {
	for h, v := range m.Header {
		if len(v) != 1 || h != "Status" && h != "Description" && h != hdrSubject {
			return ErrUnknownForm
		}
	}
	if len(m.Data) > 0 || headerSize(m) != shownSize(m) {
		return ErrUnknownForm
	}
	switch st := m.Header["Status"][0]; st {
	case "404":
		return jetstream.ErrKeyNotFound
	case "503":
		return nats.ErrNoResponders
	default:
		return fmt.Errorf("mash: direct get: status %s %s", st, m.Header.Get("Description"))
	}
}

// headerSize is the size of m's header block as it was received.
func headerSize(m *nats.Msg) int { return m.Size() - len(m.Subject) - len(m.Reply) - len(m.Data) }

// shownSize is the size a server's header block has that holds the headers m shows and nothing else.
func shownSize(m *nats.Msg) int {
	n := len("NATS/1.0\r\n") + len("\r\n")
	for h, vs := range m.Header {
		for _, v := range vs {
			if h == "Status" || h == "Description" { // in the first line, after a space
				n += 1 + len(v)
				continue
			}
			n += len(h) + len(": ") + len(v) + len("\r\n")
		}
	}
	return n
}

func digits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// SignCommand is what the administrator runs once to sign the entries that a mashctl before 0.6.6 wrote. The upgrade guide
// gives it too, and a way without Go.
const SignCommand = "go run github.com/bogworks/mash/scripts/signrecords@v0.6.6"

// NoneUsable is the one line that says why a directory has entries and none of them can be used: errs is why each entry
// is not, and server the version the server gives. It is "" when errs is empty, which the caller gives when some entry is
// usable: then each bad entry is named by itself.
func NoneUsable(errs []error, server string) string {
	if len(errs) == 0 {
		return ""
	}
	unsigned, form := false, true
	for _, err := range errs {
		unsigned = unsigned || errors.Is(err, ErrUnsigned)
		form = form && errors.Is(err, ErrUnknownForm)
	}
	switch {
	case unsigned:
		return "the endpoint records are not signed yet (server " + server + "); after the upgrade the administrator runs this once: `" + SignCommand + "`"
	case form:
		return "no endpoint record can be read: this version of mash does not know the form of the server's answers (server " + server + ")"
	default:
		return "no endpoint record is usable: none has a good signature (server " + server + ")"
	}
}
