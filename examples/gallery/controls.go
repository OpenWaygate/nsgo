package main

import "github.com/nsgo-dev/nsgo/examples/gallery/locales"

// onOff is a setting's state in words.
func onOff(tr locales.Messages, on bool) string {
	if on {
		return tr.CommonOn()
	}
	return tr.CommonOff()
}
