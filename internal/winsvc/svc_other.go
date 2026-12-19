//go:build !windows

package winsvc

import (
	"context"
	"errors"
)

// Supported reports whether service management exists on this platform.
const Supported = false

var errUnsupported = errors.New("windows service management is only available on Windows")

// IsService is always false off Windows.
func IsService() bool { return false }

// RunService is unsupported off Windows.
func RunService(func(ctx context.Context) error) error { return errUnsupported }

// InstallOptions configure service registration.
type InstallOptions struct {
	Exe        string
	ConfigPath string
	Account    string
	Password   string
}

func Install(InstallOptions) error       { return errUnsupported }
func Uninstall() error                   { return errUnsupported }
func Start() error                       { return errUnsupported }
func Stop() error                        { return errUnsupported }
func Status() (string, error)            { return "", errUnsupported }
func ProtectDir(string, ...string) error { return errUnsupported }
