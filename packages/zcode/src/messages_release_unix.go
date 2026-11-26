//go:build linux || darwin

package zcode

import (
	"sync"

	"golang.org/x/sys/unix"
)

var messagesOSRelease = sync.OnceValue(func() string {
	var name unix.Utsname
	if err := unix.Uname(&name); err != nil {
		return ""
	}
	return printableHeader(unix.ByteSliceToString(name.Release[:]))
})
