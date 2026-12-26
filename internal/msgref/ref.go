// Package msgref is the identity of one message of an endpoint's mail, shared by the core and the spool (ADR 0302).
package msgref

// Ref identifies one message: the stream it is in and its sequence there. Two streams of one endpoint number from 1
// each, so the bare sequence is not an identity once an endpoint reads more than one. The endpoint's own (primary)
// stream is Stream == "", and its refs behave exactly as the bare sequence did.
type Ref struct {
	Stream string
	Seq    uint64
}

// Less orders refs: primary stream first, then by stream name, then by sequence.
func (r Ref) Less(o Ref) bool {
	if r.Stream != o.Stream {
		return r.Stream < o.Stream
	}
	return r.Seq < o.Seq
}
