//go:build linux

package instances

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func liveHypervisorRSSBytes(pid *int) (int64, error) {
	if pid == nil {
		return 0, fmt.Errorf("hypervisor PID is unavailable")
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", *pid))
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0, fmt.Errorf("invalid statm format")
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0, err
	}
	return pages * int64(os.Getpagesize()), nil
}
