//go:build !windows

package main

import "errors"

func runSetup(cfgPath string, ci bool) error {
	return errors.New("setup runs on the Windows PC")
}
