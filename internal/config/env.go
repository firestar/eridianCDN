package config

import (
	"os"
	"runtime"
)

// EnvPrefix is the prefix of every environment variable the executable
// reads (ERIDIAN_CONFIG, ERIDIAN_ENROLL_TOKEN, ...).
const EnvPrefix = "ERIDIAN_"

// EnvName returns the canonical variable name for suffix.
func EnvName(suffix string) string { return EnvPrefix + suffix }

// Env returns the value of ERIDIAN_<suffix>. getenv is os.Getenv when nil.
func Env(getenv func(string) string, suffix string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	return getenv(EnvPrefix + suffix)
}

// EnvConfig is the suffix of the variable that overrides the default
// configuration path (ERIDIAN_CONFIG).
const EnvConfig = "CONFIG"

// ConfigPath returns the platform's canonical configuration file.
func ConfigPath() string {
	if runtime.GOOS == "windows" {
		return `C:\ProgramData\Eridian\eridian.json`
	}
	return "/etc/eridian/eridian.json"
}

// DefaultConfigPath returns ERIDIAN_CONFIG when set, else ConfigPath.
func DefaultConfigPath(getenv func(string) string) string {
	if p := Env(getenv, EnvConfig); p != "" {
		return p
	}
	return ConfigPath()
}
