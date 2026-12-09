//go:build !windows

package main

// setProcessPriority is a no-op outside Windows; the container and CI builds
// still compile the same command.
func setProcessPriority(pid int, priority string) {}
