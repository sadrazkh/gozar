//go:build !linux

package main

// asService is for servers set up by install.sh, which are Linux.
func asService(string, string) error { return nil }
