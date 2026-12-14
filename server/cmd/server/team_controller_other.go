//go:build !darwin && !linux

package main

func controllerDirectory(string) bool { return false }
