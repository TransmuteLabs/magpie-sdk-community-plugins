package zcode

import (
	"fmt"
	"sync"

	"golang.org/x/sys/windows"
)

var messagesOSRelease = sync.OnceValue(func() string {
	version := windows.RtlGetVersion()
	return fmt.Sprintf("%d.%d.%d", version.MajorVersion, version.MinorVersion, version.BuildNumber)
})
