//go:build openharmony

package main

import (
	"os"
	"path/filepath"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"gitkleen/internal/git"
	loc "gitkleen/locales"
)

// sshSetupState is the welcome page's first-run SSH gate. HarmonyOS's
// sandbox reads only the folders the picker granted, so ~/.ssh needs its
// own grant before any Pull over SSH can work; asking here, once, beats
// failing mid-Pull. The gate holds until a private key actually reads —
// Escape or the backdrop reopen it, as a required step does.
type sshSetupState struct {
	open    bool   // the modal shows
	dir     string // the ~/.ssh the keys are looked for in
	missing bool   // the folder reads but holds no private key
	checked bool   // a key read; the gate is done for this window
}

// init looks for a readable private key once, at the window's opening.
func (s *sshSetupState) init() {
	s.dir = filepath.Join(git.UserHome(), ".ssh")
	if sshKeyReadable(s.dir) {
		s.checked = true
		return
	}
	s.open = true
}

// sshKeyReadable tells whether one private key in dir opens and reads as
// one: the grant covers the folder, and a key is there to use.
func sshKeyReadable(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || filepath.Ext(name) == ".pub" {
			continue
		}
		if privateKeyFile(filepath.Join(dir, name)) {
			return true
		}
	}
	return false
}

// view shows the gate while it holds. Choosing runs the system picker on
// a goroutine (the dialog waits); the folder picked is checked again, and
// only a readable key closes the gate.
func (s *sshSetupState) view(c *ui.Context) {
	if !s.open || s.checked {
		return
	}
	t := c.Theme()
	if ui.Modal(c, &s.open, func() {
		ui.Column(c).Gap(12).Width(dialogWidth(c, 460)).Children(func() {
			ui.Text(c, loc.SshSetupTitle()).Bold().FontSize(15)
			ui.Text(c, loc.SshSetupHint(s.dir)).TextColor(t.TextMuted).Wrap()
			if s.missing {
				ui.Text(c, loc.SshSetupMissing(s.dir)).TextColor(t.Warning).Wrap()
			}
			ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
				if ui.Button(c, loc.SshSetupRecheck()).Clicked() {
					if sshKeyReadable(s.dir) {
						s.checked, s.open = true, false
					} else {
						s.missing = true
					}
				}
				if ui.PrimaryButton(c, loc.SshSetupChoose()).Clicked() {
					go s.choose()
				}
			})
		})
	}).Dismissed() {
		s.open = true // required: Escape and the backdrop do not skip it
	}
}

// choose asks the system picker for the .ssh folder, then checks what it
// granted. The picker's grant persists (mygo's shell keeps it), so this
// whole gate shows only until the first success. The modal already said
// what this is for; the picker opens directly, with no message over it.
func (s *sshSetupState) choose() {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Title: loc.SshSetupChoose(), Directory: true, DefaultPath: s.dir})
	if err != nil || len(paths) == 0 {
		return
	}
	picked := paths[0]
	ready := sshKeyReadable(picked)
	welcomeWin.update(func() {
		if ready {
			s.checked, s.open = true, false
			return
		}
		// The folder picked reads but holds no key, or reads nothing:
		// keep the gate, tell which, aim the next pick at what was picked.
		s.dir = picked
		s.missing = true
		s.open = true
	})
}
