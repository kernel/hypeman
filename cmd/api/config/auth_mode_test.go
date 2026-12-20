package config

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/kernel/hypeman/lib/accesstoken"
	"github.com/kernel/hypeman/lib/jwtauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const validOAuthYAML = `oauth:
  audiences:
    - https://hypeman.example.test
  authorization_servers:
    - issuer: https://auth.example.test
`

func clearAuthEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"JWT_SECRET",
		"JWT_VERIFICATION_SECRETS",
		"JWT_CALLER_DETAILS",
		"OAUTH",
		"OAUTH__AUDIENCES",
		"OAUTH__AUTHORIZATION_SERVERS",
	} {
		t.Setenv(key, "")
	}
}

func TestAuthStartupMatrix(t *testing.T) {
	t.Run("secret only", func(t *testing.T) {
		clearAuthEnv(t)
		cfg, err := loadYAML(t, "jwt_secret: unique-random-primary\n")
		require.NoError(t, err)
		require.NoError(t, cfg.Validate())
		mode, err := cfg.AuthMode()
		require.NoError(t, err)
		assert.Equal(t, jwtauth.AuthModeSecretOnly, mode)
	})

	t.Run("secret and oauth", func(t *testing.T) {
		clearAuthEnv(t)
		cfg, err := loadYAML(t, "jwt_secret: unique-random-primary\n"+validOAuthYAML)
		require.NoError(t, err)
		require.NoError(t, cfg.Validate())
		mode, err := cfg.AuthMode()
		require.NoError(t, err)
		assert.Equal(t, jwtauth.AuthModeOAuthAndSecret, mode)
	})

	for _, tc := range []struct {
		name string
		yaml string
	}{
		{"oauth only with omitted secret", validOAuthYAML},
		{"oauth only with empty secret", "jwt_secret: \"\"\n" + validOAuthYAML},
		{"oauth only with null secret", "jwt_secret: null\n" + validOAuthYAML},
		{"oauth only with empty verification list", "jwt_verification_secrets: []\n" + validOAuthYAML},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearAuthEnv(t)
			cfg, err := loadYAML(t, tc.yaml)
			require.NoError(t, err)
			require.NoError(t, cfg.Validate())
			require.NoError(t, cfg.ValidateAuth())
			mode, err := cfg.AuthMode()
			require.NoError(t, err)
			assert.Equal(t, jwtauth.AuthModeOAuthOnly, mode)
			assert.Empty(t, cfg.JwtSecret)
			assert.Empty(t, cfg.JwtVerificationSecrets)
		})
	}

	t.Run("nothing configured is fatal", func(t *testing.T) {
		clearAuthEnv(t)
		cfg, err := loadYAML(t, "{}\n")
		require.NoError(t, err)
		err = cfg.ValidateAuth()
		require.ErrorContains(t, err, "JWT_SECRET must be a unique random value")
	})

	t.Run("verification keys without primary and no oauth is fatal", func(t *testing.T) {
		clearAuthEnv(t)
		cfg, err := loadYAML(t, "jwt_verification_secrets:\n  - unique-random-old\n")
		require.NoError(t, err)
		require.ErrorContains(t, cfg.Validate(), "jwt_verification_secrets requires jwt_secret")
		require.ErrorContains(t, cfg.ValidateAuth(), "jwt_verification_secrets requires jwt_secret")
	})

	t.Run("verification keys without primary with valid oauth is fatal", func(t *testing.T) {
		clearAuthEnv(t)
		cfg, err := loadYAML(t, "jwt_verification_secrets:\n  - unique-random-old\n"+validOAuthYAML)
		require.NoError(t, err)
		require.ErrorContains(t, cfg.Validate(), "jwt_verification_secrets requires jwt_secret")
		require.ErrorContains(t, cfg.ValidateAuth(), "jwt_verification_secrets requires jwt_secret")
	})

	for _, secret := range []string{"dev-secret-change-me", "change-me", "secret", " ", "   "} {
		t.Run("weak secret "+secret+" without oauth is fatal", func(t *testing.T) {
			clearAuthEnv(t)
			_, err := loadYAML(t, "jwt_secret: \""+secret+"\"\n")
			require.ErrorContains(t, err, "published placeholder")

			cfg := defaultConfig()
			cfg.JwtSecret = secret
			require.ErrorContains(t, cfg.Validate(), "published placeholder")
			require.ErrorContains(t, cfg.ValidateAuth(), "published placeholder")
		})

		t.Run("weak secret "+secret+" with valid oauth is fatal", func(t *testing.T) {
			clearAuthEnv(t)
			_, err := loadYAML(t, "jwt_secret: \""+secret+"\"\n"+validOAuthYAML)
			require.ErrorContains(t, err, "published placeholder")
		})
	}

	// Partial or invalid OAuth without a secret fails with an OAuth error first.
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{"audiences without authorization_servers", "oauth:\n  audiences: [https://hypeman.example.test]\n"},
		{"authorization_servers without audiences", "oauth:\n  authorization_servers:\n    - issuer: https://auth.example.test\n"},
		{"non-https issuer", "oauth:\n  audiences: [https://hypeman.example.test]\n  authorization_servers:\n    - issuer: http://auth.example.test\n"},
		{"duplicate issuer", "oauth:\n  audiences: [https://hypeman.example.test]\n  authorization_servers:\n    - issuer: https://auth.example.test\n    - issuer: https://auth.example.test\n"},
		{"explicit_url without url", "oauth:\n  audiences: [https://hypeman.example.test]\n  authorization_servers:\n    - issuer: https://auth.example.test\n      jwks:\n        type: explicit_url\n"},
		{"inline without keys", "oauth:\n  audiences: [https://hypeman.example.test]\n  authorization_servers:\n    - issuer: https://auth.example.test\n      jwks:\n        type: inline\n"},
	} {
		t.Run("invalid oauth without secret: "+tc.name, func(t *testing.T) {
			clearAuthEnv(t)
			cfg, err := loadYAML(t, tc.yaml)
			require.NoError(t, err)
			require.ErrorIs(t, cfg.Validate(), accesstoken.ErrInvalidConfig)
			require.ErrorIs(t, cfg.ValidateAuth(), accesstoken.ErrInvalidConfig)
		})
	}
}

func TestAuthEnvironmentOverrides(t *testing.T) {
	t.Run("JWT_SECRET enables secret_only over empty yaml", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("JWT_SECRET", "env-random-primary")
		cfg, err := loadYAML(t, "{}\n")
		require.NoError(t, err)
		require.NoError(t, cfg.Validate())
		mode, err := cfg.AuthMode()
		require.NoError(t, err)
		assert.Equal(t, jwtauth.AuthModeSecretOnly, mode)
		assert.Equal(t, "env-random-primary", cfg.JwtSecret)
	})

	t.Run("JWT_SECRET promotes oauth_only yaml to oauth_and_secret", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("JWT_SECRET", "env-random-primary")
		cfg, err := loadYAML(t, validOAuthYAML)
		require.NoError(t, err)
		require.NoError(t, cfg.Validate())
		mode, err := cfg.AuthMode()
		require.NoError(t, err)
		assert.Equal(t, jwtauth.AuthModeOAuthAndSecret, mode)
	})

	t.Run("weak JWT_SECRET env is fatal even with valid oauth", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("JWT_SECRET", "dev-secret-change-me")
		_, err := loadYAML(t, validOAuthYAML)
		require.ErrorContains(t, err, "published placeholder")
	})

	t.Run("whitespace JWT_SECRET env is fatal even with valid oauth", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("JWT_SECRET", "   ")
		_, err := loadYAML(t, validOAuthYAML)
		require.ErrorContains(t, err, "published placeholder")
	})

	t.Run("single-space JWT_SECRET env over valid yaml secret is fatal", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("JWT_SECRET", " ")
		_, err := loadYAML(t, "jwt_secret: yaml-primary\n")
		require.ErrorContains(t, err, "published placeholder")
	})

	t.Run("single-space jwt_verification_secrets entry in yaml or env is fatal", func(t *testing.T) {
		clearAuthEnv(t)
		cfg, err := loadYAML(t, "jwt_secret: yaml-primary\njwt_verification_secrets:\n  - \" \"\n")
		require.NoError(t, err)
		require.ErrorContains(t, cfg.Validate(), "entry 0")

		t.Setenv("JWT_VERIFICATION_SECRETS", `[" "]`)
		cfg, err = loadYAML(t, "jwt_secret: yaml-primary\n")
		require.NoError(t, err)
		require.ErrorContains(t, cfg.Validate(), "entry 0")
	})

	t.Run("empty JWT_SECRET env preserves yaml secret", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("JWT_SECRET", "")
		cfg, err := loadYAML(t, "jwt_secret: yaml-primary\n"+validOAuthYAML)
		require.NoError(t, err)
		mode, err := cfg.AuthMode()
		require.NoError(t, err)
		assert.Equal(t, jwtauth.AuthModeOAuthAndSecret, mode)
		assert.Equal(t, "yaml-primary", cfg.JwtSecret)
	})

	t.Run("JWT_VERIFICATION_SECRETS env without primary fails even with valid oauth", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("JWT_VERIFICATION_SECRETS", `["env-old-key"]`)
		cfg, err := loadYAML(t, validOAuthYAML)
		require.NoError(t, err)
		require.ErrorContains(t, cfg.Validate(), "jwt_verification_secrets requires jwt_secret")
		require.ErrorContains(t, cfg.ValidateAuth(), "jwt_verification_secrets requires jwt_secret")
	})

	t.Run("JWT_VERIFICATION_SECRETS=[] clears yaml verification keys for oauth_only", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("JWT_VERIFICATION_SECRETS", `[]`)
		cfg, err := loadYAML(t, "jwt_verification_secrets:\n  - yaml-old-key\n"+validOAuthYAML)
		require.NoError(t, err)
		require.NoError(t, cfg.Validate())
		mode, err := cfg.AuthMode()
		require.NoError(t, err)
		assert.Equal(t, jwtauth.AuthModeOAuthOnly, mode)
		assert.Empty(t, cfg.JwtVerificationSecrets)
	})

	t.Run("OAUTH__AUDIENCES completes yaml authorization_servers for oauth_only", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("OAUTH__AUDIENCES", "https://override.example.test")
		cfg, err := loadYAML(t, "oauth:\n  authorization_servers:\n    - issuer: https://auth.example.test\n")
		require.NoError(t, err)
		require.NoError(t, cfg.Validate())
		mode, err := cfg.AuthMode()
		require.NoError(t, err)
		assert.Equal(t, jwtauth.AuthModeOAuthOnly, mode)
		assert.Equal(t, []string{"https://override.example.test"}, cfg.OAuth.Audiences)
	})

	t.Run("OAUTH__AUDIENCES without authorization_servers is fatal", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("OAUTH__AUDIENCES", "https://override.example.test")
		cfg, err := loadYAML(t, "{}\n")
		require.NoError(t, err)
		require.ErrorIs(t, cfg.Validate(), accesstoken.ErrInvalidConfig)
		require.ErrorIs(t, cfg.ValidateAuth(), accesstoken.ErrInvalidConfig)
	})

	t.Run("invalid OAUTH__AUTHORIZATION_SERVERS env fails load", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("OAUTH__AUTHORIZATION_SERVERS", "[]")
		_, err := loadYAML(t, validOAuthYAML)
		require.Error(t, err)
	})

	t.Run("unknown OAUTH__ key env fails load", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("OAUTH__UNKNOWN_KEY", "x")
		_, err := loadYAML(t, validOAuthYAML)
		require.ErrorContains(t, err, "invalid oauth config")
	})

	t.Run("invalid OAUTH env fails load", func(t *testing.T) {
		clearAuthEnv(t)
		t.Setenv("OAUTH", "{}")
		_, err := loadYAML(t, validOAuthYAML)
		require.Error(t, err)
	})
}

func TestFreshInstallExampleTemplatesWorkStandalone(t *testing.T) {
	// scripts/install.sh looks for an uncommented ^jwt_secret: line and replaces
	// it with a generated random secret. Verify both templates keep that contract
	// and load in secret_only mode after substitution.
	re := regexp.MustCompile(`(?m)^jwt_secret:.*$`)
	for _, filename := range []string{"config.example.yaml", "config.example.darwin.yaml"} {
		t.Run(filename, func(t *testing.T) {
			clearAuthEnv(t)
			raw, err := os.ReadFile(filepath.Join("..", "..", "..", filename))
			require.NoError(t, err)
			require.True(t, re.Match(raw), "%s must contain an uncommented ^jwt_secret: line for install.sh", filename)

			rendered := re.ReplaceAllString(string(raw), `jwt_secret: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`)
			cfg, err := loadYAML(t, rendered)
			require.NoError(t, err)
			require.NoError(t, cfg.Validate())
			mode, err := cfg.AuthMode()
			require.NoError(t, err)
			assert.Equal(t, jwtauth.AuthModeSecretOnly, mode)
		})
	}
}
