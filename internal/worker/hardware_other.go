//go:build !windows && !linux && !darwin

package worker

func hardwareUUID() string { return "" }
