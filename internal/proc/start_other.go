//go:build !linux && !darwin

package proc

import "errors"

// Start is unknown on this OS, so a holder is never judged a reused pid.
func Start(pid int) (string, error) {
	return "", errors.New("process start time unknown on this OS")
}

// zombie is unknown on this OS: no process is judged a zombie.
func zombie(pid int) bool { return false }
