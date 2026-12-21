package vmconfig

import "strings"

// SetHostsEntry returns /etc/hosts content with name mapped to ip. It replaces the
// lines that map only name, as this function writes them, and keeps every other line.
func SetHostsEntry(hosts, name, ip string) string {
	var out strings.Builder
	for line := range strings.SplitSeq(hosts, "\n") {
		entry, _, _ := strings.Cut(line, "#")
		if fields := strings.Fields(entry); len(fields) == 2 && fields[1] == name {
			continue
		}
		if line == "" {
			continue
		}
		out.WriteString(line + "\n")
	}
	out.WriteString(ip + " " + name + "\n")
	return out.String()
}
