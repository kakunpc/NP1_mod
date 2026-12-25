package main

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/np1-control-center/ncc/internal/modem"
	"os"
	"time"
)

func runNativeAPNRouteRecovery(trial bool) error {
	var since time.Time
	if trial {
		lock, err := os.Lstat("/run/np1-native-apn-same-profile/lock")
		if err != nil || !lock.IsDir() || lock.Mode().Perm() != 0700 {
			return errors.New("APN_TRIAL_LOCK_INVALID")
		}
		since = lock.ModTime()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status, e := modem.RecoverNativeAPNManagementRouteSince(ctx, since)
	if e != nil {
		return e
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		Status string `json:"status"`
		Source string `json:"source"`
	}{status, "private-apn-management-baseline"})
}
