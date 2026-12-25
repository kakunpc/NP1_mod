package modem

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// verifyGobiNet measures the loaded version and module SHA256 and requires
// exact equality with both pins before we can attest to those values.
func VerifyFieldModem() error { return verifyGobiNet() }

func StartProfile1CM(ctx context.Context) (*exec.Cmd, error) {
	proof, err := InspectStockCMOwnership(ctx)
	if err == nil && proof.Verified && proof.Status == "available" {
		return nil, nil
	}
	if err != nil || !proof.OwnerVerified || proof.Status != "no-cm" || proof.CMProcesses != 0 ||
		nativeAPNFileHash(stockCMExecutable, stockCMExecutableSHA256) != nil || inspectQMIOwnership() != nil {
		return nil, errors.New("CM_START_BLOCKED")
	}
	cmd := exec.CommandContext(ctx, stockCMExecutable, "-n", "1")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	if _, err := stockCMProcessArguments([]byte(strings.Join(cmd.Args, "\x00"))); err != nil {
		return nil, err
	}
	// Recheck immediately before exec, including deleted executables.
	if present, err := stockCMProcessPresent(ctx); err != nil || present {
		return nil, errors.New("CM_START_BLOCKED")
	}
	// Leave all streams nil. CM diagnostics can include private network data.
	if err := cmd.Start(); err != nil {
		return nil, errors.New("CM_START_FAILED")
	}
	return cmd, nil
}
