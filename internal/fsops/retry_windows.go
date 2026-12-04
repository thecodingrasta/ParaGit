//go:build windows

package fsops

import (
	"errors"
	"syscall"
	"time"
)

const (
	winErrAccessDenied     syscall.Errno = 5
	winErrSharingViolation syscall.Errno = 32
	winErrLockViolation    syscall.Errno = 33
)

var transientRetryDelays = []time.Duration{
	2 * time.Millisecond,
	5 * time.Millisecond,
	10 * time.Millisecond,
	20 * time.Millisecond,
	40 * time.Millisecond,
}

func isTransientWinFSError(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == winErrSharingViolation || errno == winErrLockViolation || errno == winErrAccessDenied
}

// retryTransientFS retries brief Windows file-lock / AV-scanner sharing conflicts.
func retryTransientFS(op func() error) error {
	err := op()
	for i := 0; i < len(transientRetryDelays) && err != nil && isTransientWinFSError(err); i++ {
		time.Sleep(transientRetryDelays[i])
		err = op()
	}
	return err
}
