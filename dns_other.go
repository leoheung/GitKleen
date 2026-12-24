//go:build !openharmony

package main

// preferGoDNS does nothing off HarmonyOS: the system resolver works.
func preferGoDNS() {}
