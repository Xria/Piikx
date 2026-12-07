//go:build !windows

package nativeagora

import "os/exec"

func configureProcess(*exec.Cmd)              {}
func attachProcess(*exec.Cmd) (func(), error) { return func() {}, nil }
