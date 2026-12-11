package share

import "time"

// SetSenderWait shortens how long a sender waits by its own clock, for a
// test, and returns a function that puts it back.
func SetSenderWait(d time.Duration) (restore func()) {
	before := senderWait
	senderWait = d
	return func() { senderWait = before }
}
