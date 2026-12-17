//go:build !darwin

package cli

import (
	"context"
	"errors"
)

func installServeService(context.Context) error {
	return errors.New("ccx serve install is only supported on macOS (launchd)")
}

func uninstallServeService(context.Context) error {
	return errors.New("ccx serve uninstall is only supported on macOS (launchd)")
}
