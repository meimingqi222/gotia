//go:build !unix && !windows

package main

import "os/exec"

// detach does nothing on platforms without Unix setsid or Windows process groups.
func detach(cmd *exec.Cmd) {}
