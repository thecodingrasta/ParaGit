//go:build !windows

package fsops

func retryTransientFS(op func() error) error { return op() }
