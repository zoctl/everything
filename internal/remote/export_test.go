package remote

import "time"

// SetRetryWait sets how long Execute waits after a broken call and
// returns what it was.
func SetRetryWait(d time.Duration) time.Duration {
	old := retryWait
	retryWait = d
	return old
}

// BatchDigests is the most digests one call names.
const BatchDigests = batchDigests
