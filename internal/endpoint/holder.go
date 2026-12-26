package endpoint

import "github.com/bogworks/mash/internal/proc"

// holderGone reports whether the process a lease names no longer exists (G270, proc.Gone); a variable so tests can stub it.
var holderGone = proc.Gone

// procStart is proc.Start: the start time a lease records.
var procStart = proc.Start

// PIDGone is proc.PIDGone.
func PIDGone(pid int) bool { return proc.PIDGone(pid) }
