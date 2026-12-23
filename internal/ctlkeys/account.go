package ctlkeys

import "time"

// Every write of the account record reads it, changes it and pushes it, so two writers at once lose one change. The
// writers of one key directory therefore all hold its lock from their first read to their last push, through
// WriteAccount or an AccountHold. Lock order: the policy ledger lock, then this one; nothing that holds this one takes
// the ledger lock. It does nothing for another host with a copy of the keys (#199).

// AccountHold is the key directory lock of a write that spans calls. It is not safe for concurrent use.
type AccountHold struct {
	lock    func(time.Duration) (func(), error)
	release func()
}

// ApplyHold is the hold of a policy apply, which takes it under the ledger lock and keeps it after that lock is
// released, until its probes are revoked. A command refused meanwhile is told that an apply is running.
func (a *Authority) ApplyHold() *AccountHold { return &AccountHold{lock: a.LockApply} }

// Take takes the lock, waiting up to wait for another holder; it does nothing when the hold has it.
func (h *AccountHold) Take(wait time.Duration) error {
	if h.release != nil {
		return nil
	}
	release, err := h.lock(wait)
	if err != nil {
		return err
	}
	h.release = release
	return nil
}

// Release frees the lock. It does nothing when the hold does not have it.
func (h *AccountHold) Release() {
	if h.release != nil {
		h.release()
		h.release = nil
	}
}

// WriteAccount runs write, which reads, changes and pushes the account record, under the key directory lock. It waits
// up to wait for another holder; when it gives up (ErrLocked), write is not run.
func (a *Authority) WriteAccount(wait time.Duration, write func() error) error {
	h := &AccountHold{lock: a.Lock}
	if err := h.Take(wait); err != nil {
		return err
	}
	defer h.Release()
	return write()
}
