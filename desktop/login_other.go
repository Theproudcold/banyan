//go:build !windows && !darwin && !linux

package main

func loginSetter(string) func(bool) error { return nil }
