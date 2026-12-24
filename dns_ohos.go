//go:build openharmony

package main

import (
	"log"
	"net"
	"os"
	"strings"
)

// preferGoDNS switches name lookups to the Go resolver. ohos-go prefers
// the cgo one on HarmonyOS, and musl's getaddrinfo answers "no such host"
// inside the app sandbox; the Go resolver reads /etc/resolv.conf (which
// the sandbox does allow) and asks the nameservers itself, which works.
// GODEBUG is re-read on Setenv, and net reads it on its first lookup, so
// setting it here, before any dial, is soon enough.
func preferGoDNS() {
	v := os.Getenv("GODEBUG")
	if strings.Contains(v, "netdns=") {
		return // one was set deliberately; keep it
	}
	if v != "" {
		v += ","
	}
	_ = os.Setenv("GODEBUG", v+"netdns=go")
	log.Printf("gitkleen: ohos: DNS via the Go resolver (netdns=go)")
	// One lookup now, so a failure is in hilog at startup, not only when
	// the first Pull runs; the answer also warms nothing, it is just told.
	if ips, err := net.LookupHost("github.com"); err != nil {
		log.Printf("gitkleen: ohos: DNS probe failed: %v", err)
	} else {
		log.Printf("gitkleen: ohos: DNS probe github.com -> %v", ips)
	}
}
