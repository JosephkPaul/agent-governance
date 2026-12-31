//go:build !windows

package main

func ownsWindow() bool { return false }
