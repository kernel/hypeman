package main

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
)

// configureHosts adds the entries every guest needs to /etc/hosts: localhost on
// both loopback addresses and the guest hostname. Images usually ship without
// /etc/hosts because container runtimes write it at start. It runs after
// switchRoot so absolute image symlinks resolve inside the guest root.
func configureHosts(hostname string) error {
	if hostname == "" {
		var err error
		hostname, err = os.Hostname()
		if err != nil {
			return fmt.Errorf("get hostname: %w", err)
		}
	}
	existing, err := os.ReadFile("/etc/hosts")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read /etc/hosts: %w", err)
	}
	merged := mergeHosts(string(existing), hostname)
	if merged == string(existing) {
		return nil
	}
	if err := os.MkdirAll("/etc", 0755); err != nil {
		return err
	}
	f, err := os.OpenFile("/etc/hosts", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("open /etc/hosts: %w", err)
	}
	_, err = f.WriteString(merged[len(existing):])
	if err := errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("append to /etc/hosts: %w", err)
	}
	return nil
}

// mergeHosts keeps every existing entry and appends the missing ones.
func mergeHosts(existing, hostname string) string {
	ipv4Loopback := netip.AddrFrom4([4]byte{127, 0, 0, 1})
	var hasIPv4Localhost, hasHostname bool
	ipv6Names := make(map[string]bool)
	for line := range strings.SplitSeq(existing, "\n") {
		entry, _, _ := strings.Cut(line, "#")
		fields := strings.Fields(entry)
		if len(fields) < 2 {
			continue
		}
		ip, err := netip.ParseAddr(fields[0])
		if err != nil {
			continue
		}
		for _, name := range fields[1:] {
			name = strings.ToLower(name)
			hasHostname = hasHostname || name == strings.ToLower(hostname)
			hasIPv4Localhost = hasIPv4Localhost || (ip == ipv4Loopback && name == "localhost")
			if ip == netip.IPv6Loopback() {
				ipv6Names[name] = true
			}
		}
	}

	var out strings.Builder
	out.WriteString(existing)
	add := func(line string) {
		if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
			out.WriteByte('\n')
		}
		out.WriteString(line + "\n")
	}
	if !hasIPv4Localhost {
		add("127.0.0.1 localhost")
	}
	var missingIPv6 []string
	for _, name := range []string{"localhost", "ip6-localhost", "ip6-loopback"} {
		if !ipv6Names[name] {
			missingIPv6 = append(missingIPv6, name)
		}
	}
	if len(missingIPv6) > 0 {
		add("::1 " + strings.Join(missingIPv6, " "))
	}
	if hostname != "" && hostname != "(none)" && !hasHostname {
		add("127.0.1.1 " + hostname)
	}
	return out.String()
}
