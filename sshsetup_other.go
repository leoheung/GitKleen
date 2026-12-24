//go:build !openharmony

package main

import "github.com/egoist/mygo/ui"

// sshSetupState is nothing off HarmonyOS: the desktop reads ~/.ssh on its
// own, and the engine asks for a passphrase when a key needs one.
type sshSetupState struct{}

func (s *sshSetupState) init()              {}
func (s *sshSetupState) view(c *ui.Context) {}
