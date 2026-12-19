//go:build !linux && !darwin

package larkcli

import (
	"errors"
	"os/exec"
)

func newProcessGroup(*exec.Cmd) error {
	return errors.New("飞书通知通道仅支持 Linux 和 macOS")
}

func terminateGroup(*exec.Cmd) error {
	return errors.New("飞书通知通道仅支持 Linux 和 macOS")
}

func killGroup(*exec.Cmd) error {
	return errors.New("飞书通知通道仅支持 Linux 和 macOS")
}
