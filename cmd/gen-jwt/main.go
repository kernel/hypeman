package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/scopes"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

// getJWTSecret retrieves the JWT secret with the following precedence:
// 1. JWT_SECRET environment variable
// 2. jwt_secret from CONFIG_PATH config file (if set)
// 3. jwt_secret from default config.yaml paths (same as hypeman-api)
func getJWTSecret() string {
	secret, _ := resolveJWTSecret()
	return secret
}

// resolveJWTSecret returns the configured signing secret and whether any loaded
// config file configures OAuth authorization servers.
func resolveJWTSecret() (string, bool) {
	return resolveJWTSecretFrom(os.Getenv("JWT_SECRET"), os.Getenv("CONFIG_PATH"), config.GetDefaultConfigPaths())
}

func resolveJWTSecretFrom(envSecret, configPath string, defaultPaths []string) (string, bool) {
	// 1. Check environment variable first (highest precedence)
	if strings.TrimSpace(envSecret) != "" {
		return envSecret, false
	}

	oauthConfigured := false

	// 2. Try CONFIG_PATH first (same as hypeman-api), then default paths
	if configPath != "" {
		k := koanf.New(".")
		if err := k.Load(file.Provider(configPath), yaml.Parser()); err == nil {
			if s := k.String("jwt_secret"); strings.TrimSpace(s) != "" {
				return s, false
			}
			if len(k.Slices("oauth.authorization_servers")) > 0 {
				oauthConfigured = true
			}
		}
	}

	// 3. Try default config file paths
	for _, path := range defaultPaths {
		k := koanf.New(".")
		if err := k.Load(file.Provider(path), yaml.Parser()); err == nil {
			if s := k.String("jwt_secret"); strings.TrimSpace(s) != "" {
				return s, false
			}
			if len(k.Slices("oauth.authorization_servers")) > 0 {
				oauthConfigured = true
			}
		}
	}

	return "", oauthConfigured
}

func main() {
	userID := flag.String("user-id", "test-user", "User ID to include in the JWT token")
	duration := flag.Duration("duration", 24*time.Hour, "Token validity duration (e.g., 24h, 720h, 8760h)")
	scopesFlag := flag.String("scopes", "", "Comma-separated list of permission scopes (e.g., instance:read,instance:write). Empty grants regular scopes only.")
	listScopes := flag.Bool("list-scopes", false, "List all available scopes and exit")
	flag.Parse()

	if *listScopes {
		fmt.Println("Available scopes:")
		for _, s := range scopes.AllScopes() {
			fmt.Printf("  %s\n", s)
		}
		fmt.Println("  * (wildcard — grants regular scopes only)")
		os.Exit(0)
	}

	jwtSecret, oauthOnly := resolveJWTSecret()
	if jwtSecret == "" {
		if oauthOnly {
			fmt.Fprintf(os.Stderr, "Error: jwt_secret is not configured (this host uses OAuth access tokens only; hypeman-token only mints secret-signed tokens).\n")
			fmt.Fprintf(os.Stderr, "Obtain an access token from your configured authorization server instead.\n")
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "Error: JWT_SECRET not found.\n")
		fmt.Fprintf(os.Stderr, "Set JWT_SECRET environment variable, set CONFIG_PATH, or ensure jwt_secret is configured in:\n")
		for _, path := range config.GetDefaultConfigPaths() {
			fmt.Fprintf(os.Stderr, "  - %s\n", path)
		}
		fmt.Fprintf(os.Stderr, "Note: hosts running in OAuth-only mode without jwt_secret do not use hypeman-token.\n")
		os.Exit(1)
	}

	claims := jwt.MapClaims{
		"sub": *userID,
		"iat": time.Now().Unix(),
		"exp": time.Now().Add(*duration).Unix(),
	}

	// Add scoped permissions if specified
	if *scopesFlag != "" {
		parsed, err := scopes.ParseScopes(*scopesFlag)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			fmt.Fprintf(os.Stderr, "Run with -list-scopes to see available scopes.\n")
			os.Exit(1)
		}
		claims["permissions"] = scopes.ScopeStrings(parsed)
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenString, err := token.SignedString([]byte(jwtSecret))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error generating token: %v\n", err)
		os.Exit(1)
	}

	fmt.Println(tokenString)
}
