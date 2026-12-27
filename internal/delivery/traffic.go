package delivery

// Traffic is the traffic of the last hour, and the seconds it covers (less than an hour until the session has run one).
// Bytes are message bytes, headers and content, without the protocol's own framing (the wire carries more).
type Traffic struct {
	InMsgs   uint64 `json:"in_msgs"`
	OutMsgs  uint64 `json:"out_msgs"`
	InBytes  uint64 `json:"in_bytes"`
	OutBytes uint64 `json:"out_bytes"`
	WindowS  int64  `json:"window_s"`
}
