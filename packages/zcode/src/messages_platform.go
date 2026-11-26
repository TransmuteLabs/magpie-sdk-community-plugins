package zcode

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

func printableHeader(value string) string {
	value = strings.TrimSpace(value)
	for index := 0; index < len(value); index++ {
		if value[index] < ' ' || value[index] > '~' {
			return ""
		}
	}
	return value
}

func messagesLanguage() string {
	for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		value := os.Getenv(key)
		if end := strings.IndexAny(value, ".@"); end >= 0 {
			value = value[:end]
		}
		value = strings.ReplaceAll(value, "_", "-")
		if value == "C" || value == "POSIX" {
			break
		}
		if value = printableHeader(value); value != "" {
			return value
		}
	}
	return "en-US"
}

var messagesTimezone = sync.OnceValue(func() string {
	if zone := time.Local.String(); zone != "Local" && printableHeader(zone) != "" {
		return zone
	}
	if os.Getenv("TZ") == "" {
		if path, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
			if _, zone, found := strings.Cut(filepath.ToSlash(path), "/zoneinfo/"); found && printableHeader(zone) != "" {
				return zone
			}
		}
	}
	return "unknown"
})

func osCategory() string {
	switch runtime.GOOS {
	case "darwin":
		return "macos"
	case "windows":
		return "windows"
	default:
		return "linux"
	}
}
