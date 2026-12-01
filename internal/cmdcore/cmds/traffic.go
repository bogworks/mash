package cmds

import "fmt"

// TrafficState is the "traffic" object of status --detail --json under session: what this session's connection to the
// server carried in the last hour. WindowS is the seconds actually covered (less than an hour until the session has run
// one). Bytes are message bytes, headers and content, without the protocol's own framing; the wire carries more.
type TrafficState struct {
	LastHour             TrafficCount `json:"last_hour"`
	WindowS              int64        `json:"window_s"`
	BytesAreMessagesOnly bool         `json:"bytes_are_messages_only"`
}

// TrafficCount is messages and message bytes (headers and content), in and out.
type TrafficCount struct {
	InMsgs   uint64 `json:"in_msgs"`
	OutMsgs  uint64 `json:"out_msgs"`
	InBytes  uint64 `json:"in_bytes"`
	OutBytes uint64 `json:"out_bytes"`
}

// hourReached is the window from which the line says "the last hour": samples are a minute apart, so a session that has
// run an hour reads 59 to 60 minutes.
const hourReached = 59 * 60

// Line is the traffic row of status --detail: "traffic:        3.1K messages, 940 KB in the last hour".
func (t TrafficState) Line() string {
	msgs := t.LastHour.InMsgs + t.LastHour.OutMsgs
	n := "messages"
	if msgs == 1 {
		n = "message"
	}
	return "traffic:        " + countText(msgs) + " " + n + ", " + bytesText(t.LastHour.InBytes+t.LastHour.OutBytes) + " " + windowText(t.WindowS)
}

func windowText(s int64) string {
	switch {
	case s >= hourReached:
		return "in the last hour"
	case s < 60:
		return "in the last minute"
	}
	return fmt.Sprintf("in the last %d min", (s+30)/60)
}

// countText is a message count: a plain integer under 1000, then 3.1K and 1.2M with one decimal.
func countText(n uint64) string {
	switch {
	case n < 1000:
		return fmt.Sprint(n)
	case n < 999_950:
		return fmt.Sprintf("%.1fK", float64(n)/1e3)
	case n < 999_950_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	}
	return fmt.Sprintf("%.1fG", float64(n)/1e9)
}

// bytesText is a count of message bytes (headers and content), in decimal units: KB under 1 MB, MB under 1 GB, then GB.
func bytesText(n uint64) string {
	switch {
	case n < 1000:
		return "under 1 KB"
	case n < 999_500:
		return fmt.Sprintf("%.0f KB", float64(n)/1e3)
	case n < 999_950_000:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	}
	return fmt.Sprintf("%.1f GB", float64(n)/1e9)
}

// trafficLine is the traffic row after the session's other rows ("" when the session has no figures).
func trafficLine(t *TrafficState) string {
	if t == nil {
		return ""
	}
	return "\n" + t.Line()
}
