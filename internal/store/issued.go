package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/nats-io/nats.go/jetstream"
)

// IssuedStreamName is the stream that backs the issue record's bucket.
const IssuedStreamName = "KV_" + IssuedBucket

// IssuedHistory is the most revisions the issue record keeps of one key: 64, the most a JetStream KV bucket allows
// (nats.go's KeyValueMaxHistory). A key is re-recorded only by a reissue that keeps it, so 64 is far more than a key
// sees; the cap is still a cap: a 65th revision of one key evicts the oldest, and the record holds the last 64.
const IssuedHistory = 64

// IssuedMinHistory is the smallest per-key history verification accepts. The first version of the record kept 8
// revisions of a key; such a bucket is accepted and `mashctl init` raises it to IssuedHistory (a raise loses
// nothing).
const IssuedMinHistory = 8

// IssuedMarkerKey is the key in the issue record stream's own metadata (the stream config's Metadata map, which no
// data write can change) that says whether the retained history of a key can be trusted to be complete. A bucket made at
// the full history IssuedHistory carries IssuedMarkerFull. When `mashctl init` raises an older bucket to
// IssuedHistory it writes IssuedMarkerRaised(n, seq): n is the per-key history it had, seq the stream's last sequence
// at that moment. A bucket with neither is a legacy or unknown one.
const (
	IssuedMarkerKey  = "mash_issued_history"
	IssuedMarkerFull = "full"
)

// IssuedMarkerRaised is the marker value for a bucket raised from a per-key history of n at stream sequence seq.
func IssuedMarkerRaised(n int, seq uint64) string {
	return "raised:" + strconv.Itoa(n) + ":" + strconv.FormatUint(seq, 10)
}

// IssuedMarker is a parsed marker. Kind is "" (no marker), "full" or "raised"; for "raised", N and Seq are set.
type IssuedMarker struct {
	Kind string
	N    int
	Seq  uint64
}

// ParseIssuedMarker reads the marker out of a stream's metadata. A value that is present but not one of the two forms
// is an error: it is not read as absent.
func ParseIssuedMarker(md map[string]string) (IssuedMarker, error) {
	v, ok := md[IssuedMarkerKey]
	if !ok {
		return IssuedMarker{}, nil
	}
	if v == IssuedMarkerFull {
		return IssuedMarker{Kind: "full"}, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) == 3 && parts[0] == "raised" {
		n, err1 := strconv.Atoi(parts[1])
		seq, err2 := strconv.ParseUint(parts[2], 10, 64)
		if err1 == nil && err2 == nil && n > 0 {
			return IssuedMarker{Kind: "raised", N: n, Seq: seq}, nil
		}
	}
	return IssuedMarker{}, fmt.Errorf("mash: issue record stream: the %s marker is not understood", IssuedMarkerKey)
}

// IssuedMaxBytes caps the issue record's bucket. A record is a few hundred bytes. The stream discards new messages
// when full, never an old record, so a full bucket refuses new issues (fail closed) and nothing is lost.
const IssuedMaxBytes = 8 << 20

// The kinds of an issued user.
const (
	// IssuedEndpoint is a policy endpoint's user, issued by `mashctl endpoint create` or `mashctl endpoint reissue`.
	IssuedEndpoint = "endpoint"
	// IssuedAdmin is the admin user mash or the operator uses to administer the account.
	IssuedAdmin = "admin"
)

// The tags of an entry whose issued_at is the JWT's exact iat and whose older credentials are revoked at one second
// before it.
const (
	// IssuedTagRenew marks a credential of `mashctl endpoint renew`.
	IssuedTagRenew = "renew"
	// IssuedTagResigned marks a credential signed again by scripts/policymigrate. A key issued before a policy that
	// carries it is bound by that policy (REQ-010); the credential itself carries no tag.
	IssuedTagResigned = "resigned"
)

// The purposes of an issued user: why mash issued the credential. The set is closed; an unknown purpose is refused on
// write.
const (
	// PurposeIssue is an ordinary issue: the endpoint command, a reissue that keeps the key, the admin user at init.
	PurposeIssue = "issue"
	// PurposeRotation is the new key of a reissue that rotates the user key.
	PurposeRotation = "rotation"
	// PurposeProbe is a probe credential of the policy gate. No mash path writes it yet.
	PurposeProbe = "probe"
)

// ValidPurpose reports whether p is one of the closed set of purposes.
func ValidPurpose(p string) bool {
	switch p {
	case PurposeIssue, PurposeRotation, PurposeProbe:
		return true
	}
	return false
}

// Issued is one entry of the issue record: a user JWT mash issued. It holds public information only, never a seed or
// a JWT. The bucket key is the user's public key.
type Issued struct {
	PublicKey string `json:"public_key"`
	// Address is the endpoint's flat key (Address.Flat; for an admin user, the name in its JWT). Owner is the
	// endpoint's owner token ("" when the user has none).
	Address string   `json:"address"`
	Owner   string   `json:"owner,omitempty"`
	Kind    string   `json:"kind"`
	Tags    []string `json:"tags"`
	// Generation is the generation of the policy in force when the key was issued; 0 when no policy was in force. It
	// records when the key was issued, not that the credential is bound by that generation's template (REQ-010, PR 2).
	Generation int `json:"generation"`
	// IssuedAt is RFC 3339, UTC.
	IssuedAt string `json:"issued_at"`
	// Purpose is why the credential was issued (PurposeIssue, PurposeRotation, PurposeProbe). A record from before the
	// field has none, which is read as PurposeIssue (see EffectivePurpose).
	Purpose string `json:"purpose,omitempty"`
	// RevokedAt is RFC 3339, UTC: when mash revoked the key. Omitted while unset; once set it is never cleared.
	RevokedAt string `json:"revoked_at,omitempty"`
	// MaxIssuedAt is RFC 3339, UTC: the greatest issued_at of this key over this entry and every entry written before
	// it. Every write carries it (the admin package sets it under the revision check), so the newest retained entry
	// holds the key's newest issue time even after the bucket dropped the older revisions. An entry written by an
	// older mashctl has none; a key whose chain could not be started honestly (its record was written only by an
	// older mashctl and already held IssuedHistory entries) has none either (ADR 0262).
	MaxIssuedAt string `json:"max_issued_at,omitempty"`
	// Issuer is the public key that signed the JWT. Only `mashctl endpoint renew` sets it: a rerun proves the
	// credential it sent by a connection whose JWT names this signer (ADR 0262). MarkRevoked keeps it.
	Issuer string `json:"issuer,omitempty"`
}

// EffectivePurpose is Purpose, or PurposeIssue for a record written before the field existed. An unknown value is
// returned as it is.
func (i Issued) EffectivePurpose() string {
	if i.Purpose == "" {
		return PurposeIssue
	}
	return i.Purpose
}

// IssuedConfig is the issue record's bucket: user public key -> Issued, written only by the minting authority (the
// admin connection of mashctl). It has no TTL and a history of IssuedHistory.
func IssuedConfig() jetstream.KeyValueConfig {
	return jetstream.KeyValueConfig{Bucket: IssuedBucket, Description: "mash issue record: every user JWT mash issued",
		History: IssuedHistory, Storage: jetstream.FileStorage, MaxBytes: IssuedMaxBytes}
}

// ErrIssuedBucket is returned when the issue record's stream is not configured as mash makes it.
var ErrIssuedBucket = errors.New("issue record bucket is not hardened")

// CreateIssuedBucket creates the issue record's bucket with its stream refusing rollup, delete and purge from the first
// moment, the way CreateLeaseBucket does for the lease bucket (the KV default allows rollup, and KeyValueConfig cannot
// say otherwise). If the stream already exists the existing bucket is verified, never altered. It is verified after
// creation and an error is returned unless it is as mash makes it (fail closed).
func CreateIssuedBucket(ctx context.Context, js jetstream.JetStream) (jetstream.KeyValue, error) {
	cfg := IssuedConfig()
	if _, err := js.AccountInfo(ctx); err != nil {
		return nil, err
	}
	scfg := jetstream.StreamConfig{
		Name:              IssuedStreamName,
		Description:       cfg.Description,
		Subjects:          []string{"$KV." + IssuedBucket + ".>"},
		MaxMsgsPerSubject: IssuedHistory,
		MaxBytes:          cfg.MaxBytes,
		MaxMsgSize:        -1,
		Storage:           jetstream.FileStorage,
		Replicas:          1,
		AllowRollup:       false,
		DenyDelete:        true,
		DenyPurge:         true,
		Duplicates:        leaseDuplicateWindow,
		MaxMsgs:           -1,
		MaxConsumers:      -1,
		AllowDirect:       true,
		Discard:           jetstream.DiscardNew,
		Metadata:          map[string]string{IssuedMarkerKey: IssuedMarkerFull},
	}
	if _, err := js.CreateStream(ctx, scfg); err != nil && !errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
		return nil, err
	}
	kv, err := js.KeyValue(ctx, IssuedBucket)
	if err != nil {
		return nil, err
	}
	if err := VerifyIssuedBucket(ctx, js); err != nil {
		return nil, err
	}
	return kv, nil
}

// VerifyIssuedBucket reads the issue record's stream and returns an error wrapping ErrIssuedBucket unless it refuses
// rollup, delete and purge, keeps no TTL, discards new messages when full and keeps at least IssuedMinHistory
// revisions of a key. It never changes the bucket.
func VerifyIssuedBucket(ctx context.Context, js jetstream.JetStream) error {
	s, err := js.Stream(ctx, IssuedStreamName)
	if err != nil {
		return fmt.Errorf("mash: issue record stream: %w", err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		return fmt.Errorf("mash: issue record stream: %w", err)
	}
	c := info.Config
	var bad string
	switch {
	case c.AllowRollup:
		bad = "allows rollup"
	case !c.DenyDelete:
		bad = "allows deleting messages"
	case !c.DenyPurge:
		bad = "allows purging"
	case c.MaxAge != 0:
		bad = "expires messages"
	case c.Storage != jetstream.FileStorage:
		bad = "is not on file storage"
	case c.Discard != jetstream.DiscardNew:
		bad = "discards old records when full"
	case c.MaxMsgsPerSubject < IssuedMinHistory:
		bad = fmt.Sprintf("keeps fewer than %d revisions of a key", IssuedMinHistory)
	}
	if bad != "" {
		return fmt.Errorf("mash: %s %s: %w; recreate it as `mashctl init` makes it, copying its records", IssuedBucket, bad, ErrIssuedBucket)
	}
	return nil
}

// ErrKeyRevoked and ErrKeyBoundElsewhere are what a checked write of the issue record refuses with: the key's record has
// revoked_at set, or is bound to an address other than the one being written.
var (
	ErrKeyRevoked        = errors.New("mash: issue record: the public key has been revoked")
	ErrKeyBoundElsewhere = errors.New("mash: issue record: the public key is bound to another address")
	// ErrKeyHistoryFull: nothing signed is left of the key, and as many unsigned entries as the record keeps of one key. They
	// may have pushed out a signed one that says the key was revoked or is another address's.
	ErrKeyHistoryFull = errors.New("mash: issue record: unsigned entries fill the history of the public key")
	// ErrKeyPurposeChanged is what a checked write refuses with when it would move an active key between the sender
	// class (issue, rotation) and the probe class.
	ErrKeyPurposeChanged = errors.New("mash: issue record: the revision changes the purpose class of the key")
)

// PurposeClassChanged reports whether a revision from purpose from to purpose to moves a key between the sender class
// (issue, rotation) and the probe class. An empty purpose reads as PurposeIssue.
func PurposeClassChanged(from, to string) bool {
	probe := func(p string) bool { return p == PurposeProbe }
	return probe(from) != probe(to)
}
