package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gitkleen/internal/git"
	"gitkleen/internal/sysproxy"
	loc "gitkleen/locales"
)

// settings are the choices kept between launches, shared by the windows,
// in a JSON file.
type settings struct {
	Editor     string           `json:"editor"`          // the command opening files, "" for the system's app
	Language   string           `json:"language"`        // the language chosen, "" for the system's
	Theme      mygo.ThemeSource `json:"theme,omitempty"` // the appearance chosen, "" for the system's
	Unified    bool             `json:"unified"`
	SidebarW   float32          `json:"sidebarW"`
	FilesW     float32          `json:"filesW"`
	BranchesW  float32          `json:"branchesW"`            // the branches' column's width
	DrawerW    float32          `json:"drawerW"`              // the diff drawer's width, 0 for half the window
	ChangesPct float32          `json:"changesPct"`           // of the changes' room, the changes', above the staged
	Proxy      string           `json:"proxy,omitempty"`      // the downloads', "" for the system's
	Remotes    []string         `json:"remotes,omitempty"`    // repositories on other computers opened lately, host:dir
	SSHKeys    []string         `json:"sshKeys,omitempty"`    // private keys tried for git's remote operations
	SSHDefault string           `json:"sshDefault,omitempty"` // the key tried first, one of sshKeys
	path       string
}

var prefs = &settings{SidebarW: 300, BranchesW: 200, FilesW: 260, ChangesPct: 70}

func loadSettings() {
	dir, err := os.UserConfigDir()
	if err != nil {
		return
	}
	prefs.path = filepath.Join(dir, "GitKleen", "settings.json")
	if data, err := os.ReadFile(prefs.path); err == nil {
		_ = json.Unmarshal(data, prefs)
	}
	if prefs.BranchesW <= 0 {
		prefs.BranchesW = 200 // an old version saved 0 before it was set
	}
	_ = sysproxy.Set(prefs.Proxy)
	applyTheme(prefs.Theme) // the app starts in it
}

// applyTheme makes the app light, dark or the system's; tests replace it,
// as it waits for the app's main thread.
var applyTheme = mygo.Theme.SetSource

// hideScrollbars keeps the scroll bars of scrolling lists out of sight:
// they show over a list's rows at its right as it scrolls.
func hideScrollbars(c *ui.Context) {
	t := *c.Theme() // the frame's theme, which follows the system
	t.Scrollbar = ui.Color{}
	c.SetTheme(&t)
}

func (s *settings) save() {
	if s.path == "" {
		return // tests
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.path), 0o755)
	_ = os.WriteFile(s.path, data, 0o644)
}

// diffLayout is how diffs lay their sides out, as set.
func diffLayout() editor.DiffLayout {
	if prefs.Unified {
		return editor.DiffUnified
	}
	return editor.DiffSplit
}

// editorChoices are the editors to choose, the first the system's default
// and the last any other, in the language shown.
func editorChoices() []string {
	return []string{loc.EditorSystem(), "code", "cursor", "zed", "subl", "idea", loc.EditorOther()}
}

// settingsDialog is the settings, open or not, in a repository's window
// or the welcome window.
type settingsDialog struct {
	open     bool
	proxyErr string // why the proxy written isn't one
}

func (a *app) settingsView(c *ui.Context) { a.settings.view(c, true, a.reloadDiff) }

// view shows the settings while they are open, the shortcuts too in a
// repository's window, and saves them as they close, then calls closed.
func (d *settingsDialog) view(c *ui.Context, withShortcuts bool, closed func()) {
	if !d.open {
		return
	}
	t := c.Theme()
	if ui.Modal(c, &d.open, func() {
		// The title and Done stay in view, the settings between scrolling
		// in a window too short for them all.
		_, h := c.Size()
		ui.Column(c).Gap(12).Width(dialogWidth(c, 440)).Children(func() {
			ui.Text(c, loc.Settings()).Bold().FontSize(15)
			ui.Scroll(c).MaxHeight(h - t.Space(40)).Gap(12).Children(func() {
				// Hidden on HarmonyOS: no external editors to launch
				// there. Kept commented to restore easily.
				//
				// ui.Text(c, loc.ExternalEditor()).Bold().TextColor(t.TextMuted)
				// choices := editorChoices()
				// choice := prefs.Editor
				// switch choice {
				// case "":
				// 	choice = choices[0]
				// case "code", "cursor", "zed", "subl", "idea":
				// default:
				// 	choice = choices[len(choices)-1]
				// }
				// if ui.Select(c, &choice, choices).Label(loc.ExternalEditor()).Changed() {
				// 	switch choice {
				// 	case choices[0]:
				// 		prefs.Editor = ""
				// 	case choices[len(choices)-1]:
				// 		prefs.Editor = " " // typed below
				// 	default:
				// 		prefs.Editor = choice
				// 	}
				// }
				// if choice == choices[len(choices)-1] {
				// 	ui.TextInput(c, &prefs.Editor).Placeholder(loc.EditorCommandPlaceholder()).Label(loc.EditorCommand())
				// }
				// ui.Text(c, loc.EditorLineHint()).FontSize(11).TextColor(t.TextMuted)
				ui.Text(c, loc.Language()).Bold().TextColor(t.TextMuted)
				languageSelect(c)
				ui.Text(c, loc.Appearance()).Bold().TextColor(t.TextMuted)
				themeSelect(c)
				ui.Text(c, loc.SshKeys()).Bold().TextColor(t.TextMuted)
				ui.Text(c, loc.SshKeysHint()).FontSize(11).TextColor(t.TextMuted).Wrap()
				for _, k := range prefs.SSHKeys {
					key := k
					ui.Row(c.Key(key)).Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Radio(c, &prefs.SSHDefault, key, filepath.Base(key))
						ui.Text(c, key).FontSize(11).TextColor(t.TextMuted).Grow(1).Basis(0)
						if prefs.SSHDefault == key {
							ui.Badge(c, loc.SshDefault())
						}
						ui.Button(c, loc.SshKeyRemove()).OnClick(func() { removeSSHKey(key) })
					})
				}
				ui.Row(c).Gap(8).Children(func() {
					if ui.Button(c, loc.SshLoadHome()).Clicked() {
						loadHomeKeys()
					}
					if ui.Button(c, loc.SshAddKey()).Clicked() {
						addSSHKeyFile()
					}
				})
				ui.Text(c, loc.NetworkSection()).Bold().TextColor(t.TextMuted)
				if ui.TextInput(c, &prefs.Proxy).Placeholder(loc.ProxyPlaceholder()).Label(loc.Proxy()).Changed() {
					d.proxyErr = ""
					if err := sysproxy.Set(prefs.Proxy); err != nil {
						d.proxyErr = loc.ProxyInvalid()
					}
				}
				if d.proxyErr != "" {
					ui.Text(c, d.proxyErr).FontSize(11).TextColor(t.Danger)
				} else {
					ui.Text(c, loc.ProxyHint()).FontSize(11).TextColor(t.TextMuted).Wrap()
				}
				// Hidden on HarmonyOS: the keyboard shortcuts listed are
				// the desktop's. Kept commented to restore easily.
				//
				// if withShortcuts {
				// 	ui.Text(c, loc.Shortcuts()).Bold().TextColor(t.TextMuted)
				// 	ui.Column(c).Gap(6).Children(func() {
				// 		for _, k := range shortcuts() {
				// 			ui.Row(c.Key(k.keys)).Gap(12).Children(func() {
				// 				ui.Text(c, k.keys).Font("monospace").FontSize(12).Width(96)
				// 				ui.Text(c, k.does).FontSize(12).TextColor(t.TextMuted).Grow(1).Basis(0)
				// 			})
				// 		}
				// 	})
				// }
			})
			ui.Row(c).Justify(ui.End).Children(func() {
				if ui.PrimaryButton(c, loc.Done()).Clicked() {
					d.open = false
				}
			})
		})
	}).Dismissed() || !d.open {
		prefs.save()
		if closed != nil {
			closed()
		}
	}
}

// keyBinding is a shortcut the window answers to, and what it does.
type keyBinding struct{ keys, does string }

// shortcuts are the keys the window answers to, as the settings list them,
// in the language shown.
func shortcuts() []keyBinding {
	return []keyBinding{
		{shortcut("K"), loc.ShortcutCommands()},
		{shortcut("P"), loc.GoToFile()},
		{shortcut("F"), loc.SearchHistory()},
		{shortcut("↩"), loc.Commit()},
		{shortcut("S"), loc.ShortcutSave()},
		{"F7", loc.NextChange()},
		{shiftKey("F7"), loc.PreviousChange()},
		{shortcut("R"), loc.Refresh()},
		{shortcut("O"), loc.MenuOpenRepo()},
		{shiftShortcut("O"), loc.SshMenu()},
		{shortcut(","), loc.SettingsMenu()},
		{loc.ShortcutSpace(), loc.ShortcutStage()},
		{loc.ShortcutDelete(), loc.ShortcutDiscard()},
		{shortcut(loc.ShortcutClick()), loc.ShortcutCompare()},
	}
}

// themeSelect picks the app's appearance: the system's, light or dark,
// for every window at once.
func themeSelect(c *ui.Context) {
	sources := []mygo.ThemeSource{mygo.ThemeSystem, mygo.ThemeLight, mygo.ThemeDark}
	labels := []string{loc.AppearanceAuto(), loc.AppearanceLight(), loc.AppearanceDark()}
	choice := labels[max(slices.Index(sources, prefs.Theme), 0)]
	if ui.Select(c.Key("theme"), &choice, labels).Label(loc.Appearance()).Changed() {
		prefs.Theme = sources[slices.Index(labels, choice)]
		if prefs.Theme == mygo.ThemeSystem {
			prefs.Theme = ""
		}
		prefs.save()
		applyTheme(prefs.Theme)
	}
}

// languageSelect picks the language the app shows: the system's, or one
// of those it is written in, each named in itself.
func languageSelect(c *ui.Context) {
	tags := mygo.App.Languages()
	labels := []string{loc.LanguageSystem()}
	for _, tag := range tags {
		labels = append(labels, i18n.Autonym(tag))
	}
	choice := labels[0]
	if i := slices.Index(tags, prefs.Language); i >= 0 {
		choice = labels[i+1]
	}
	if ui.Select(c.Key("language"), &choice, labels).Label(loc.Language()).Changed() {
		tag := ""
		if i := slices.Index(labels, choice); i > 0 {
			tag = tags[i-1]
		}
		prefs.Language = tag
		prefs.save()
		mygo.App.SetLocale(tag)
	}
}

// loadHomeKeys adds the private keys of ~/.ssh not set yet, by name.
func loadHomeKeys() {
	home := git.UserHome()
	if home == "" {
		return
	}
	var found []string
	entries, err := os.ReadDir(filepath.Join(home, ".ssh"))
	if err == nil {
		for _, e := range entries {
			name := e.Name()
			if !e.Type().IsRegular() || strings.HasSuffix(name, ".pub") ||
				strings.HasPrefix(name, "known_hosts") || strings.HasPrefix(name, "authorized_keys") || name == "config" {
				continue
			}
			if p := filepath.Join(home, ".ssh", name); privateKeyFile(p) {
				found = append(found, p)
			}
		}
	}
	slices.Sort(found)
	addSSHKeys(found)
}

// privateKeyFile says whether p holds a private key, as its head shows.
func privateKeyFile(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 64)
	n, _ := f.Read(head)
	return strings.Contains(string(head[:n]), "PRIVATE KEY")
}

// addSSHKeyFile adds a private key chosen, as one to try.
func addSSHKeyFile() {
	home := git.UserHome()
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Title:       loc.SshKeyDialog(),
		DefaultPath: filepath.Join(home, ".ssh"),
	})
	if err == nil {
		addSSHKeys(paths)
	}
}

// addSSHKeys adds keys not set yet; the first is the default when none is.
func addSSHKeys(paths []string) {
	for _, p := range paths {
		if !slices.Contains(prefs.SSHKeys, p) {
			prefs.SSHKeys = append(prefs.SSHKeys, p)
		}
	}
	if prefs.SSHDefault == "" && len(prefs.SSHKeys) > 0 {
		prefs.SSHDefault = prefs.SSHKeys[0]
	}
	prefs.save()
}

// removeSSHKey drops a key; the first is the default when it was.
func removeSSHKey(key string) {
	prefs.SSHKeys = slices.DeleteFunc(prefs.SSHKeys, func(k string) bool { return k == key })
	if prefs.SSHDefault == key {
		prefs.SSHDefault = ""
		if len(prefs.SSHKeys) > 0 {
			prefs.SSHDefault = prefs.SSHKeys[0]
		}
	}
	prefs.save()
}
