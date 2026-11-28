//go:build windows

package win

import (
	"errors"

	"golang.org/x/sys/windows/registry"
)

// runKey lists the programs Windows starts after the user signs in. It is per user (HKCU), so
// writing it needs no admin rights and does not affect other accounts on the computer.
const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

// AutoRun returns the command registered under name in the user's Run key.
func AutoRun(name string) (string, bool) {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return "", false
	}
	defer k.Close()
	v, _, err := k.GetStringValue(name)
	if err != nil {
		return "", false
	}
	return v, true
}

// SetAutoRun registers command under name in the user's Run key; an empty command removes it.
func SetAutoRun(name, command string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if command == "" {
		if err := k.DeleteValue(name); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
		return nil
	}
	return k.SetStringValue(name, command)
}
