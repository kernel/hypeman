package hypervisor

import (
	"strconv"
	"strings"
)

// firecrackerPIDsFromPS returns the PIDs in `ps -o pid=,command=` output that
// were started with socketPath as their API socket, the last argument.
func firecrackerPIDsFromPS(out []byte, socketPath string) []int {
	var pids []int
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasSuffix(line, " --api-sock "+socketPath) {
			continue
		}
		if pid, err := strconv.Atoi(strings.Fields(line)[0]); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}
