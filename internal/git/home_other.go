//go:build !openharmony

package git

import "os"

// userHome is unexported: the engine's own lookup.
func userHome() string {
	h, _ := os.UserHomeDir()
	return h
}

// UserHome is the home the user's files live in; the system's answer
// everywhere but HarmonyOS, where home_ohos.go looks past the sandbox
// mygo sets HOME to. The app uses it for ~/.ssh and the like.
func UserHome() string { return userHome() }
