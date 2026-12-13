//go:build !windows

package app

import "errors"

func setSystemClipboard(text string) error {
	return errors.New("clipboard is only supported on Windows")
}

func openSystemTarget(target string) error {
	return errors.New("open target is only supported on Windows")
}

func LaunchGUI(dir string, cloud Cloud, args ...string) (int, error) {
	return 0, errors.New("LaunchGUI is only supported on Windows")
}

func LaunchDaemon(rootDir, addr string) (int, error) {
	return 0, errors.New("LaunchDaemon is only supported on Windows")
}
