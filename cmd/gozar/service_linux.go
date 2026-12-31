package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
)

// asService makes a command typed by root work on the installed server: with
// the settings of the service, and as its user, so that no file in the data
// directory ends up belonging to root. Without an installed service, or with
// GOZAR_DATA set, it changes nothing.
func asService(data, envFile string) error {
	if os.Getenv("GOZAR_DATA") != "" {
		return nil
	}
	if _, err := os.Stat(data); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	text, err := os.ReadFile(envFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrPermission) {
		return err
	}
	for k, v := range serviceEnv(string(text)) {
		if os.Getenv(k) == "" {
			os.Setenv(k, v)
		}
	}
	if os.Getenv("GOZAR_DATA") == "" {
		os.Setenv("GOZAR_DATA", data)
	}
	info, err := os.Stat(os.Getenv("GOZAR_DATA"))
	if err != nil {
		return err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) == os.Getuid() {
		return nil
	}
	if os.Getuid() != 0 {
		return errors.New("run this with sudo")
	}
	for _, step := range []func() error{
		func() error { return syscall.Setgroups(nil) },
		func() error { return syscall.Setgid(int(owner.Gid)) },
		func() error { return syscall.Setuid(int(owner.Uid)) },
	} {
		if err := step(); err != nil {
			return fmt.Errorf("switching to the user of the service: %w", err)
		}
	}
	return nil
}

// serviceEnv reads our variables from a file for systemd's EnvironmentFile.
func serviceEnv(text string) map[string]string {
	out := map[string]string{}
	for line := range strings.Lines(text) {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && strings.HasPrefix(k, "GOZAR_") {
			out[k] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return out
}
