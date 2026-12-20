package main

import (
	"os"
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

func TestResolveJWTSecretSearchOrder(t *testing.T) {
	dir := t.TempDir()
	writeFile := func(name, content string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(content), 0600))
		return p
	}

	const oauthOnlyYAML = `oauth:
  audiences:
    - https://hypeman.example.test
  authorization_servers:
    - issuer: https://auth.example.test
`

	systemWithSecret := writeFile("system-secret.yaml", "jwt_secret: system-secret\n")
	systemNoSecret := writeFile("system-empty.yaml", "port: 4973\n")
	systemOAuthOnly := writeFile("system-oauth.yaml", oauthOnlyYAML)
	userWithSecret := writeFile("user-secret.yaml", "jwt_secret: user-secret\n")
	explicitWithSecret := writeFile("explicit-secret.yaml", "jwt_secret: explicit-secret\n")
	explicitNoSecret := writeFile("explicit-empty.yaml", "port: 4973\n")
	explicitOAuthOnly := writeFile("explicit-oauth.yaml", oauthOnlyYAML)
	whitespaceFile := writeFile("whitespace.yaml", "jwt_secret: \"   \"\n")
	missingPath := filepath.Join(dir, "does-not-exist.yaml")

	for _, tc := range []struct {
		name           string
		envSecret      string
		configPath     string
		defaultPaths   []string
		wantSecret     string
		wantOAuthFound bool
	}{
		{
			name:         "environment variable wins over files",
			envSecret:    "env-secret",
			configPath:   explicitWithSecret,
			defaultPaths: []string{systemWithSecret, userWithSecret},
			wantSecret:   "env-secret",
		},
		{
			name:         "empty env reads first default system config",
			defaultPaths: []string{systemWithSecret, userWithSecret},
			wantSecret:   "system-secret",
		},
		{
			name:         "first default file without secret falls through to second default",
			defaultPaths: []string{systemNoSecret, userWithSecret},
			wantSecret:   "user-secret",
		},
		{
			name:         "first default file oauth-only still falls through to second default with secret",
			defaultPaths: []string{systemOAuthOnly, userWithSecret},
			wantSecret:   "user-secret",
		},
		{
			name:         "missing CONFIG_PATH falls through to default paths",
			configPath:   missingPath,
			defaultPaths: []string{systemWithSecret},
			wantSecret:   "system-secret",
		},
		{
			name:         "CONFIG_PATH without secret falls through to default paths",
			configPath:   explicitNoSecret,
			defaultPaths: []string{systemWithSecret},
			wantSecret:   "system-secret",
		},
		{
			name:         "CONFIG_PATH oauth-only falls through to default paths with secret",
			configPath:   explicitOAuthOnly,
			defaultPaths: []string{systemWithSecret},
			wantSecret:   "system-secret",
		},
		{
			name:         "whitespace-only JWT_SECRET env is ignored and files are read",
			envSecret:    "   ",
			configPath:   explicitWithSecret,
			defaultPaths: []string{systemWithSecret},
			wantSecret:   "explicit-secret",
		},
		{
			name:           "whitespace-only secret everywhere returns empty",
			envSecret:      "   ",
			configPath:     whitespaceFile,
			defaultPaths:   []string{whitespaceFile},
			wantSecret:     "",
			wantOAuthFound: false,
		},
		{
			name:           "oauth-only with no secret anywhere reports oauth configured",
			configPath:     explicitOAuthOnly,
			defaultPaths:   []string{missingPath, systemNoSecret},
			wantSecret:     "",
			wantOAuthFound: true,
		},
		{
			name:           "oauth-only in default path with no secret anywhere reports oauth configured",
			defaultPaths:   []string{systemOAuthOnly, missingPath},
			wantSecret:     "",
			wantOAuthFound: true,
		},
		{
			name:           "nothing found anywhere returns empty and not oauth",
			configPath:     missingPath,
			defaultPaths:   []string{missingPath, systemNoSecret},
			wantSecret:     "",
			wantOAuthFound: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotSecret, gotOAuth := resolveJWTSecretFrom(tc.envSecret, tc.configPath, tc.defaultPaths)
			assert.Equal(t, tc.wantSecret, gotSecret)
			assert.Equal(t, tc.wantOAuthFound, gotOAuth)
		})
	}
}
