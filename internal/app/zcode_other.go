//go:build !windows

package app

// ZCode desktop configuration is managed by the Windows application.
func zcodeGuard() (func(), bool, error) { return nil, true, nil }
func zcodeRunning() bool                { return true }
