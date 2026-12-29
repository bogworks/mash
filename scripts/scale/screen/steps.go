package screen

import "fmt"

// The words of the "now" column, in the order of a run, for the run command and the demo. n is a number of mailboxes,
// sessions or mails as named; m is a machine's number.

// Starting is while the n mailboxes come up.
func Starting(n int) string { return fmt.Sprintf("starting %d mailboxes", n) }

// MailAmong is while the first mail goes between all n mailboxes.
func MailAmong(n int) string { return fmt.Sprintf("mail among all %d", n) }

// NextWake is before n idle sessions are woken.
func NextWake(n int) string { return fmt.Sprintf("next: waking %d idle sessions", n) }

// Waking is while n idle sessions are woken.
func Waking(n int) string { return fmt.Sprintf("waking %d idle sessions", n) }

// NextCut is before machine m's network is cut.
func NextCut(m int) string { return fmt.Sprintf("next: cutting off machine %d", m) }

// CutOff is while machine m's network is cut; it is shown with For and Of.
func CutOff(m int) string { return fmt.Sprintf("machine %d cut off", m) }

// MachineBack is after machine m's network is restored, until its mailboxes and mail are back.
func MachineBack(m int) string { return fmt.Sprintf("machine %d back, waiting for it", m) }

// NextStop is before the server is stopped.
func NextStop() string { return "next: stopping the server" }

// ServerStopped is while the server is stopped; it is shown with For and Of.
func ServerStopped() string { return "server stopped" }

// ServerBack is after the server is started, until all n mailboxes and the mail are back.
func ServerBack(n int) string { return fmt.Sprintf("server back, waiting for all %d", n) }

// NextOff is before one mailbox is turned off.
func NextOff() string { return "next: a mailbox that is off" }

// MailboxOff is while n mails are sent to the mailbox that is off.
func MailboxOff(n int) string { return fmt.Sprintf("%d mails to a mailbox that is off", n) }

// MailboxBack is while the mailbox is on again and takes its n mails.
func MailboxBack(n int) string { return fmt.Sprintf("mailbox back, taking its %d mails", n) }

// Checking is while the last check of who is online is made.
func Checking() string { return "checking who is online" }
