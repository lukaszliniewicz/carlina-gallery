//go:build !linux

package cpuinstall

import "context"

func installPlatform(context.Context) (Result, error) { return Result{}, ErrUnavailable }
func verifyPlatform(context.Context) error            { return ErrUnavailable }
func removePlatform(context.Context) error            { return ErrUnavailable }

func verifyRemovedPlatform(context.Context) error { return ErrUnavailable }
