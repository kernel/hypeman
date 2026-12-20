package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetJWTSecretUsesOnlySigningKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("jwt_secret: new\njwt_verification_secrets: [old]\n"), 0600))
	t.Setenv("CONFIG_PATH", path)
	t.Setenv("JWT_VERIFICATION_SECRETS", `["another"]`)

	t.Setenv("JWT_SECRET", "")
	assert.Equal(t, "new", getJWTSecret())

	t.Setenv("JWT_SECRET", "env-primary")
	assert.Equal(t, "env-primary", getJWTSecret())
}

func TestResolveJWTSecretOAuthOnlyDoesNotFallThrough(t *testing.T) {
	home := t.TempDir()
	defaultDir := filepath.Join(home, ".config", "hypeman")
	require.NoError(t, os.MkdirAll(defaultDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(defaultDir, "config.yaml"), []byte("jwt_secret: fallback-secret\n"), 0600))

	oauthOnly := filepath.Join(t.TempDir(), "oauth-only.yaml")
	require.NoError(t, os.WriteFile(oauthOnly, []byte(`oauth:
  audiences:
    - https://hypeman.example.test
  authorization_servers:
    - issuer: https://auth.example.test
`), 0600))

	t.Setenv("HOME", home)
	t.Setenv("JWT_SECRET", "")
	t.Setenv("CONFIG_PATH", oauthOnly)

	secret, oauthOnlyMode := resolveJWTSecret()
	assert.Empty(t, secret)
	assert.True(t, oauthOnlyMode)
}

func TestResolveJWTSecretRejectsWhitespace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("jwt_secret: \"   \"\n"), 0600))
	t.Setenv("CONFIG_PATH", path)
	t.Setenv("JWT_SECRET", "   ")

	secret, oauthOnlyMode := resolveJWTSecret()
	assert.Empty(t, secret)
	assert.False(t, oauthOnlyMode)
}

func TestCLIErrorsClearlyOnOAuthOnlyConfig(t *testing.T) {
	oauthOnly := filepath.Join(t.TempDir(), "oauth-only.yaml")
	require.NoError(t, os.WriteFile(oauthOnly, []byte(`oauth:
  audiences:
    - https://hypeman.example.test
  authorization_servers:
    - issuer: https://auth.example.test
`), 0600))

	cmd := exec.Command("go", "run", ".")
	cmd.Env = append(os.Environ(), "JWT_SECRET=", "CONFIG_PATH="+oauthOnly)
	out, err := cmd.CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "jwt_secret is not configured")
	assert.Contains(t, string(out), "OAuth access tokens only")
}
