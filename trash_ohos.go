//go:build openharmony

package main

// hasTrash tells whether the system's Shell can move a file to a trash.
// HarmonyOS has no trash API for an app: Shell.TrashItem answers "not
// supported", so an untracked file's discard asks to delete it for good,
// as it does over SSH, instead of promising a trash nothing can reach.
const hasTrash = false
