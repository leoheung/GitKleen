//go:build openharmony

package main

import (
	"context"

	"gitkleen/internal/git"
)

// hasTrash tells whether the system's Shell can move a file to a trash.
// HarmonyOS has no trash API for an app, so an untracked file's discard
// asks to delete it for good, as it does over SSH, instead of promising a
// trash nothing can reach.
const hasTrash = false

// removeUntracked deletes an untracked file for good through the host's
// fileIo: a persisted READ|WRITE grant cannot unlink in a folder the app
// has no write permission on, so the host asks for a temporary DELETE_MODE
// grant first.
func removeUntracked(_ context.Context, repo *git.Repo, path string) error {
	return trash(repo.Path(path))
}
