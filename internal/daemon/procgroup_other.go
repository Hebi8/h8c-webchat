//go:build !unix

package daemon

import "os/exec"

func configureProcessGroup(_ *exec.Cmd) {}
