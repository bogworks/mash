package record

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2000, 1, 2, 3, 4, 5, 6, time.UTC)

func open(t *testing.T, path string) *Writer {
	t.Helper()
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func wake(at time.Time) Event { return Event{Time: at, Wake: &Wake{Endpoint: "alice.g1.n001"}} }

func TestEveryEventReadsBack(t *testing.T) {
	t.Parallel()
	sum := BodySHA256("x")
	in := []Event{
		{Planned: &Send{Mark: Mark(1), From: "a", To: "b", Phase: E2E001, Kind: Task, Seq: 1}},
		{Sent: &Attempt{Mark: Mark(1), From: "a", To: "b", Outcome: Accepted, BodySHA256: sum}},
		{Sent: &Attempt{Mark: Mark(2), From: "a", To: "b", Outcome: Refused, Error: "no server <\xff>", BodySHA256: sum}},
		{Sent: &Attempt{Mark: Mark(2), From: "a", To: "b", Outcome: Unknown, Error: "timed out", BodySHA256: sum}},
		{Arrival: &Arrival{Receiver: "b", Sender: "a", Mark: Mark(1), BodySHA256: sum, Order: 1, How: ByHook, Kind: Task}},
		{Arrival: &Arrival{Receiver: "b", Sender: "a", BodySHA256: sum, Order: 2, How: ByRead}},
		{Wake: &Wake{Endpoint: "b"}},
		{Idle: &Idle{Endpoint: "b", HookOn: true}},
		{Fault: &Fault{Action: NetworkCut, Machine: 3}},
		{Fault: &Fault{Action: ServerStop}},
		{Fault: &Fault{Action: EndpointStart, Endpoint: "b"}},
		{Serving: &Serving{Processes: map[string]string{"b": "12 100"}}},
		{Who: &Who{Moment: AllUp, Listed: map[string]State{"b": Online}, Expected: map[string]State{"b": Online}}},
		{Who: &Who{Moment: Poll, Expected: map[string]State{"b": Offline}}},
	}
	path := filepath.Join(t.TempDir(), "l")
	w := open(t, path)
	for i, e := range in {
		e.Time = t0.Add(time.Duration(i) * time.Second).In(time.FixedZone("x", 3600))
		if err := w.Append(e); err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Append(wake(t0)); err == nil {
		t.Error("appended after Close")
	}
	out, err := Read(path)
	if err != nil || len(out) != len(in) {
		t.Fatalf("%d events, %v", len(out), err)
	}
	if out[0].Planned == nil || *out[0].Planned != *in[0].Planned || !out[0].Time.Equal(t0) {
		t.Errorf("first: %+v", out[0])
	}
	if a := out[4].Arrival; a == nil || *a != *in[4].Arrival {
		t.Errorf("arrival: %+v", a)
	}
}

func TestAppendRefuses(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "l")
	w := open(t, path)
	for i, e := range []Event{
		{},
		{Wake: &Wake{Endpoint: "a"}, Idle: &Idle{Endpoint: "a"}},
		{Wake: &Wake{}},
		{Planned: &Send{Mark: "m", From: "a", To: "b", Phase: "E2E-007", Kind: Task, Seq: 1}},
		{Sent: &Attempt{Mark: "m", From: "a", To: "b", Outcome: Accepted, BodySHA256: "short"}},
		{Sent: &Attempt{Mark: "m", From: "a", To: "b", BodySHA256: BodySHA256("x")}},
		{Sent: &Attempt{Mark: "m", From: "a", To: "b", Outcome: "maybe", BodySHA256: BodySHA256("x")}},
		{Fault: &Fault{Action: NetworkCut}},
		{Fault: &Fault{Action: "reboot"}},
		{Who: &Who{Moment: AllUp}},
	} {
		if w.Append(e) == nil {
			t.Errorf("%d written", i)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if out, err := Read(path); err != nil || len(out) != 0 {
		t.Errorf("%v %v", out, err)
	}
}

func TestConcurrentAppendAndMerge(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "a"), filepath.Join(dir, "b")}
	var wg sync.WaitGroup
	for f, p := range paths {
		w := open(t, p)
		var inner sync.WaitGroup
		for g := range 8 {
			inner.Go(func() {
				for i := range 50 {
					if err := w.Append(wake(t0.Add(time.Duration(i*16+g*2+f) * time.Millisecond))); err != nil {
						t.Error(err)
					}
				}
			})
		}
		wg.Go(func() {
			inner.Wait()
			if err := w.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	out, err := Read(paths...)
	if err != nil || len(out) != 800 {
		t.Fatalf("%d events, %v", len(out), err)
	}
	for i, e := range out {
		if !e.Time.Equal(t0.Add(time.Duration(i) * time.Millisecond)) {
			t.Fatalf("event %d out of order: %v", i, e.Time)
		}
	}
}

func TestReadRefuses(t *testing.T) {
	t.Parallel()
	good := `{"time":"2000-01-02T03:04:05Z","wake":{"endpoint":"a"}}`
	for name, second := range map[string]string{
		"torn":           good,
		"half":           good[:20] + "\n",
		"empty":          "\n",
		"unknown event":  `{"time":"2000-01-02T03:04:05Z","sleep":{"endpoint":"a"}}` + "\n",
		"unknown field":  `{"time":"2000-01-02T03:04:05Z","wake":{"endpoint":"a","why":"x"}}` + "\n",
		"repeated field": `{"time":"2000-01-02T03:04:05Z","wake":{"endpoint":"b","endpoint":"a"}}` + "\n",
		"wrong case":     `{"time":"2000-01-02T03:04:05Z","wake":{"Endpoint":"a"}}` + "\n",
		"two objects":    good + good + "\n",
		"no time":        `{"wake":{"endpoint":"a"}}` + "\n",
		"nothing":        `{"time":"2000-01-02T03:04:05Z"}` + "\n",
		"null":           "null\n",
	} {
		path := filepath.Join(t.TempDir(), "l")
		if err := os.WriteFile(path, []byte(good+"\n"+second), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := Read(path)
		if err == nil || out != nil || !strings.Contains(err.Error(), path+":2: ") {
			t.Errorf("%s: %v, %v", name, out, err)
		}
	}
	if _, err := Read(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing file was read")
	}
}
