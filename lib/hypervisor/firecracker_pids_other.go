//go:build !darwin

package hypervisor

// FirecrackerPIDs is only needed on macOS. Linux finds a listener in /proc.
func FirecrackerPIDs(string) ([]int, error) { return nil, nil }
