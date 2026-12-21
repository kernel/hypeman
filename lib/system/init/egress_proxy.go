package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/kernel/hypeman/lib/vmconfig"
)

// setupEgressProxy maps the proxy's host name in /etc/hosts when the host gives one,
// and installs the egress proxy CA certificate into the guest trust store. Returns
// nil if egress proxy is not configured or if setup succeeded.
func setupEgressProxy(log *Logger, cfg *vmconfig.Config) error {
	if cfg == nil || cfg.EgressProxy == nil || !cfg.EgressProxy.Enabled {
		return nil
	}
	if err := addEgressProxyHost(cfg.EgressProxy); err != nil {
		return err
	}
	if cfg.EgressProxy.CACertPEM == "" {
		return nil
	}

	caPath := "/usr/local/share/ca-certificates/hypeman-egress-proxy.crt"
	if err := os.MkdirAll(filepath.Dir(caPath), 0755); err != nil {
		return fmt.Errorf("create CA directory: %w", err)
	}
	if err := os.WriteFile(caPath, []byte(cfg.EgressProxy.CACertPEM), 0644); err != nil {
		return fmt.Errorf("write proxy CA certificate: %w", err)
	}

	updateCACertificatesPath, err := lookupUpdateCACertificatesPath()
	if err != nil {
		log.Info("hypeman-init:egress-proxy", "installed egress proxy CA certificate, but update-ca-certificates was not found; guest trust store refresh skipped")
		return nil
	}

	cmd := exec.Command(updateCACertificatesPath)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("update-ca-certificates: %w", err)
	}
	log.Info("hypeman-init:egress-proxy", "installed egress proxy CA certificate and refreshed the guest trust store")
	return nil
}

func lookupUpdateCACertificatesPath() (string, error) {
	return exec.LookPath("update-ca-certificates")
}

// addEgressProxyHost maps the proxy URL's host name to HostIP in /etc/hosts.
func addEgressProxyHost(proxy *vmconfig.EgressProxyConfig) error {
	if proxy.HostIP == "" {
		return nil
	}
	u, err := url.Parse(proxy.ProxyURL)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("parse proxy URL %q: %v", proxy.ProxyURL, err)
	}
	existing, err := os.ReadFile("/etc/hosts")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read /etc/hosts: %w", err)
	}
	if err := os.WriteFile("/etc/hosts", []byte(vmconfig.SetHostsEntry(string(existing), u.Hostname(), proxy.HostIP)), 0644); err != nil {
		return fmt.Errorf("write /etc/hosts: %w", err)
	}
	return nil
}
