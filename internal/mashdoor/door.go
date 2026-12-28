// Package mashdoor is how this module's commands reach the core behind a mash.Endpoint (ADR 0308).
// Package mash, at the module root, fills Open and Of in its init; a user of this package must import it.
package mashdoor

import (
	"context"
	"io"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/delivery"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/render"
	"github.com/bogworks/mash/internal/sap"
)

// Endpoint is a handle that Open returned: a *mash.Endpoint.
type Endpoint interface{ Close() error }

// Spec is how to open. Config and Options reach the core unchanged.
//
// A handle opened with a Spec is held and received from through the Core only: its Hold, Receive, Fetch, NextPrompt
// and Confirm return an error, so there is never a second holder of the name.
type Spec struct {
	Config  config.Config
	Options endpoint.ClientOptions // with NoRecords false the command keeps its records
	// TakeName also takes the lease, as Session (endpoint.OpenSessionWith); else endpoint.OpenClientWith.
	TakeName bool
	Session  endpoint.SessionIdent
}

// Core is what the commands take from the core. Every method added here is a name taken through the door.
type Core interface {
	Run(ctx context.Context, deliver endpoint.Deliverer) error
	ReadRef(ctx context.Context, r endpoint.MsgRef) (render.Mail, error)
	ReadInbox(ctx context.Context, q endpoint.InboxQuery) (endpoint.InboxRead, error)
	OwnLease(ctx context.Context) (endpoint.LeaseInfo, bool)
	SendDetailed(ctx context.Context, to, text string, o endpoint.SendOptions) (endpoint.SendResult, error)
	DiscoverRecipient(ctx context.Context, arg string) (string, error)
	Prompt(ctx context.Context, subject, text string, out io.Writer) error
	ClientState() (up bool, reconnects uint64)
	AdoptLaunchInstance(ctx context.Context) error
	Refresh(ctx context.Context) error
	Who() []endpoint.Presence
	AnswersNotVerified() int
	TakeCredentials(ctx context.Context) (reports []string, err error)
	SelfRegistered(ctx context.Context) (bool, error)
	RefusedCounts(ctx context.Context) (endpoint.RefusedCounts, error)
	StatusNotes(ctx context.Context, now time.Time) endpoint.Notes
	Display() string

	// What mash serve adds: it holds the endpoint for a session.
	Address() sap.Address
	Delivery() delivery.Holding
	RecordHookState()
	SetMCPSeen(t time.Time)
	ReportCredentials(report func(msg string))
	KeyReplaced() bool
	Closed() bool
	StartServiceAs(ctx context.Context, agent endpoint.Agent, onPrompt func(endpoint.PromptEvent)) error
	StopService()
	Reply(requestID, text string, done bool) error
	TakeoverPending() bool
	AwaitTakeover(ctx context.Context) error
	LeaseRollupWarning(ctx context.Context) bool
	WhoFresh(ctx context.Context) ([]endpoint.Presence, error)
	Traffic() (delivery.Traffic, bool)
	StoredScanRunning() bool
	StoredScanSkipped() string
	InboxStreamName() string
	InboxBounds(ctx context.Context) (created int64, first, last uint64, err error)
	InboxAfterBounded(ctx context.Context, after uint64, limit int) ([]render.Mail, uint64, error)
}

var (
	// Open connects. Its errors are the core's, not reworded.
	Open func(ctx context.Context, s Spec) (Endpoint, error)
	// Of is the core behind e, on the same connection.
	Of func(e Endpoint) Core
)
