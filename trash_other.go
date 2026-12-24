//go:build !openharmony

package main

// hasTrash: the desktops' Shell moves files to the trash (the recycle
// bin on Windows), where the user can find them again.
const hasTrash = true
