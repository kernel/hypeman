package hypervisor

// FirecrackerPIDs returns the Firecracker processes started with socketPath as
// their API socket. Unlike a connection to the socket, this also finds one that
// is not listening yet or whose backlog is full.
func FirecrackerPIDs(socketPath string) ([]int, error) {
	out, err := listProcesses()
	if err != nil {
		return nil, err
	}
	return firecrackerPIDsFromPS(out, socketPath), nil
}
