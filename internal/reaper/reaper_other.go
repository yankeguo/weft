//go:build !linux

package reaper

// RunIfPID1 is a no-op on non-Linux hosts; Linux container PID 1 zombie reaping
// is implemented in reaper_linux.go.
func RunIfPID1() (int, bool) {
	return 0, false
}
