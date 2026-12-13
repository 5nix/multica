package main

import "os"

// Some sandbox versions set PWD after clearing the environment.
func init() {
	if os.Getenv("PWD") == "/" {
		os.Unsetenv("PWD")
	}
}
