//go:build !windows

package main

func installedQueues() ([]string, error) { return []string{}, nil }
