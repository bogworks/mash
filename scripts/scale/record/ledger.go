package record

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"sync"
	"time"
)

// Event is one line of a ledger: a time and exactly one of the other fields.
//
// Time is when the thing happened: for a Sent, when the send's answer came; for an Arrival, when the receiver was
// shown the mail; for a Fault, when it was made. Times are written in UTC.
type Event struct {
	Time    time.Time `json:"time"`
	Planned *Send     `json:"planned,omitempty"`
	Sent    *Attempt  `json:"sent,omitempty"`
	Arrival *Arrival  `json:"arrival,omitempty"`
	Wake    *Wake     `json:"wake,omitempty"`
	Idle    *Idle     `json:"idle,omitempty"`
	Fault   *Fault    `json:"fault,omitempty"`
	Serving *Serving  `json:"serving,omitempty"`
	Who     *Who      `json:"who,omitempty"`
}

// Outcome is how a send ended for its sender.
type Outcome string

// The outcomes.
const (
	Accepted Outcome = "accepted" // the server has the mail
	Refused  Outcome = "refused"  // the sender was told that it was not sent
	Unknown  Outcome = "unknown"  // the sender was told that it may or may not have been sent, or got no answer
)

// Attempt is one send that was tried. A planned send that was never tried has none.
type Attempt struct {
	Mark       string  `json:"mark"`
	From       string  `json:"from"`
	To         string  `json:"to"`
	Outcome    Outcome `json:"outcome"`
	Error      string  `json:"error,omitempty"` // what the sender was told when it was not accepted
	BodySHA256 string  `json:"body_sha256"`
}

// How says by which way a receiver was shown a whole mail.
type How string

// The two ways that count as arrival. A wake, a notice or a digest line is not one and gets no Arrival.
const (
	ByHook How = "hook"
	ByRead How = "read"
)

// Arrival is one mail shown whole to a receiver, recorded before any sorting or de-duplication: a mail shown twice has
// two.
type Arrival struct {
	Receiver   string `json:"receiver"`
	Sender     string `json:"sender"`
	Mark       string `json:"mark"` // "" if the body held none
	BodySHA256 string `json:"body_sha256"`
	Order      int    `json:"order"` // 1, 2, 3... at this receiver
	How        How    `json:"how"`
	Kind       Kind   `json:"kind"` // as the receiver was shown it, whatever it was; "" if it was not marked
}

// Wake is one wake of an idle session.
type Wake struct {
	Endpoint string `json:"endpoint"`
}

// Idle says that a session has run a real mash hook and is now idle with nothing waiting (E2E-002).
type Idle struct {
	Endpoint string `json:"endpoint"`
	HookOn   bool   `json:"hook_on"` // hook delivery was checked to be on
}

// Action is something the run did to what it runs.
type Action string

// The actions.
const (
	NetworkCut     Action = "network-cut"     // needs Machine
	NetworkRestore Action = "network-restore" // needs Machine
	ServerStop     Action = "server-stop"
	ServerStart    Action = "server-start"
	EndpointStart  Action = "endpoint-start" // needs Endpoint
	EndpointStop   Action = "endpoint-stop"  // needs Endpoint
)

// Fault is one action of the run. The endpoint actions are what tell when an endpoint was off and came on (E2E-005).
type Fault struct {
	Action   Action `json:"action"`
	Machine  int    `json:"machine,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
}

// Serving is the mash serve processes seen at one moment: address to an identity that a restarted or replaced process
// would not share, such as process id and start time (E2E-004).
type Serving struct {
	Processes map[string]string `json:"processes"`
}

// State is what mash who says of an endpoint.
type State string

// The states.
const (
	Online  State = "online"
	Offline State = "offline"
)

// Moment says why mash who was asked.
type Moment string

// The four fixed moments of E2E-006, and Poll for any other asking (the time limits of E2E-003 and E2E-004).
const (
	AllUp      Moment = "all-up"
	MachineCut Moment = "machine-cut"
	ServerBack Moment = "server-back"
	End        Moment = "end"
	Poll       Moment = "poll"
)

// Who is one answer of mash who, and what the run expected from its own knowledge (the processes it started and the
// faults it made). Expected is never filled from mash who.
type Who struct {
	Moment   Moment           `json:"moment"`
	Listed   map[string]State `json:"listed"`
	Expected map[string]State `json:"expected"`
}

var errNoTime = errors.New("event has no time")

func isSHA256(s string) bool { return isHex(s, 64) }

func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (e Event) validate() error {
	if e.Time.IsZero() {
		return errNoTime
	}
	set, ok, what := 0, true, ""
	check := func(name string, good bool) {
		set++
		what, ok = name, ok && good
	}
	if s := e.Planned; s != nil {
		check("planned", s.Mark != "" && s.From != "" && s.To != "" && slices.Contains(Phases(), s.Phase) &&
			(s.Kind == Task || s.Kind == FYI) && s.Seq >= 1)
	}
	if a := e.Sent; a != nil {
		check("sent", a.Mark != "" && a.From != "" && a.To != "" && isSHA256(a.BodySHA256) &&
			slices.Contains([]Outcome{Accepted, Refused, Unknown}, a.Outcome))
	}
	if a := e.Arrival; a != nil {
		check("arrival", a.Receiver != "" && a.Sender != "" && isSHA256(a.BodySHA256) && a.Order >= 1 &&
			(a.How == ByHook || a.How == ByRead))
	}
	if w := e.Wake; w != nil {
		check("wake", w.Endpoint != "")
	}
	if i := e.Idle; i != nil {
		check("idle", i.Endpoint != "")
	}
	if f := e.Fault; f != nil {
		good := false
		switch f.Action {
		case NetworkCut, NetworkRestore:
			good = f.Machine >= 1 && f.Endpoint == ""
		case ServerStop, ServerStart:
			good = f.Machine == 0 && f.Endpoint == ""
		case EndpointStart, EndpointStop:
			good = f.Machine == 0 && f.Endpoint != ""
		}
		check("fault", good)
	}
	if s := e.Serving; s != nil {
		check("serving", len(s.Processes) > 0)
	}
	if w := e.Who; w != nil {
		good := slices.Contains([]Moment{AllUp, MachineCut, ServerBack, End, Poll}, w.Moment) && len(w.Expected) > 0
		for _, s := range w.Expected {
			good = good && (s == Online || s == Offline)
		}
		check("who", good)
	}
	if set != 1 {
		return fmt.Errorf("event holds %d things, want exactly one", set)
	}
	if !ok {
		return fmt.Errorf("%s event has a missing or wrong value", what)
	}
	return nil
}

// decodeStrict decodes one JSON value into v, which must have no field that v lacks.
func decodeStrict(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

// encodeEvent gives the one form of an event's line, without the newline.
func encodeEvent(e Event) ([]byte, error) {
	e.Time = e.Time.UTC()
	b, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	// Once more through the decoder: text that is not valid UTF-8 changes on the first pass.
	var again Event
	if err := decodeStrict(b, &again); err != nil {
		return nil, err
	}
	return json.Marshal(again)
}

// Writer appends events to one ledger file. It is safe for use by several goroutines. Each process writes a file of its
// own.
type Writer struct {
	mu  sync.Mutex
	f   *os.File
	err error // the first failed write: nothing is written after it
}

// OpenWriter opens a ledger for appending, making it if needed.
func OpenWriter(path string) (*Writer, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	return &Writer{f: f}, nil
}

// Append writes one event as one line, in one write. An event without a time gets the time of the call. An event that
// Read would refuse is not written.
func (w *Writer) Append(e Event) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	if err := e.validate(); err != nil {
		return err
	}
	line, err := encodeEvent(e)
	if err != nil {
		return err
	}
	if _, err := w.f.Write(append(line, '\n')); err != nil {
		w.err = err
	}
	return w.err
}

// Close closes the file. It returns the first failed write, if there was one.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return w.err
	}
	err := w.f.Close()
	w.f = nil
	first := w.err
	if w.err == nil {
		w.err = fs.ErrClosed
	}
	return errors.Join(first, err)
}

// Read reads ledger files and merges them by time; events of one time keep the order of the paths and lines. It skips
// nothing: a line that is torn (no newline at its end), empty, not an event, or not exactly as Writer writes it (an
// unknown or repeated field, say) is an error that names the file and the line, and no events are returned.
//
// The times come from the writers' clocks. Between machines they agree only as well as those clocks do.
func Read(paths ...string) ([]Event, error) {
	var all []Event
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		all, err = readLines(all, p, f)
		if err = errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
	}
	slices.SortStableFunc(all, func(a, b Event) int { return a.Time.Compare(b.Time) })
	return all, nil
}

func readLines(all []Event, name string, r io.Reader) ([]Event, error) {
	br := bufio.NewReader(r)
	for n := 1; ; n++ {
		line, err := br.ReadBytes('\n')
		if err == io.EOF && len(line) == 0 {
			return all, nil
		}
		if err == io.EOF {
			return nil, fmt.Errorf("%s:%d: torn line: no newline at its end", name, n)
		}
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", name, n, err)
		}
		e, err := parseLine(line[:len(line)-1])
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", name, n, err)
		}
		all = append(all, e)
	}
}

func parseLine(line []byte) (Event, error) {
	var e Event
	if err := decodeStrict(line, &e); err != nil {
		return e, err
	}
	if err := e.validate(); err != nil {
		return e, err
	}
	want, err := encodeEvent(e)
	if err != nil {
		return e, err
	}
	if !bytes.Equal(line, want) {
		return e, errors.New("line is not as the writer writes it (repeated or misspelled field, or text after the object)")
	}
	return e, nil
}
