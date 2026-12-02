//go:build !windows

package main

import (
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
)

// Non-Windows stubs so the service can be run and tested on Linux/macOS.

func tailscaleBinary() string   { return "tailscale" }
func hideWindow(cmd *exec.Cmd)  {}
func sysInfo() sysStats         { return sysStats{} }
func consoleUser() string       { return os.Getenv("USER") }
func isService() bool           { return false }
func runService(cfgPath string) { log.Fatal("service mode is Windows only") }
func uninstallService() error   { return errors.New("Windows only") }
func serviceRunning(string) (bool, error) {
	return false, errors.New("Windows only")
}
func installService(string, *Config) error { return errors.New("Windows only") }

var powerHook func(action string, delay int) error

func power(action string, delay int) error {
	if powerHook != nil {
		return powerHook(action, delay)
	}
	return errors.New("power actions are Windows only")
}

func defaultRoots() []Root {
	home, _ := os.UserHomeDir()
	return []Root{{Name: "Home", Path: home}, {Name: "Desktop", Path: filepath.Join(home, "Desktop")}}
}
