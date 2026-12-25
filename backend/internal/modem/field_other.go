//go:build !linux

package modem

import (
	"context"
	"errors"
	"os/exec"
)

func VerifyFieldModem() error                            { return errors.New("FIELD_MODEM_UNSUPPORTED") }
func StartProfile1CM(context.Context) (*exec.Cmd, error) { return nil, VerifyFieldModem() }
func OtherCMRunning(context.Context, int) (bool, error)  { return false, VerifyFieldModem() }
