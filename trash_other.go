//go:build !openharmony

package main

import (
	"context"

	"gitkleen/internal/git"
)

// hasTrash: the desktops' Shell moves files to the trash (the recycle
// bin on Windows), where the user can find them again.
const hasTrash = true

// removeUntracked deletes an untracked file on the repo's host (local disk
// or SSH).
func removeUntracked(ctx context.Context, repo *git.Repo, path string) error {
	return repo.Remove(ctx, path)
}
