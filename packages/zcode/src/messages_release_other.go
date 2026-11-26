//go:build !linux && !darwin && !windows

package zcode

func messagesOSRelease() string { return "" }
