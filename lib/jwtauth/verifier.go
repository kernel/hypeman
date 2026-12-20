// Package jwtauth verifies API tokens: HMAC tokens signed with the server's
// own secret, during signing-key rotation too, and access tokens issued by a
// configured authorization server.
package jwtauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	"github.com/kernel/hypeman/lib/accesstoken"
	"github.com/kernel/hypeman/lib/registrytoken"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// AuthMode identifies which API token verification mechanisms are active.
type AuthMode string

const (
	AuthModeSecretOnly     AuthMode = "secret_only"
	AuthModeOAuthAndSecret AuthMode = "oauth_and_secret"
	AuthModeOAuthOnly      AuthMode = "oauth_only"
)

// VerifierConfig configures NewVerifierWithConfig.
type VerifierConfig struct {
	SigningSecret       string
	VerificationSecrets []string
	AccessTokens        *accesstoken.Verifier
}

// Verifier accepts the signing key and additional verification-only keys,
// authorization-server access tokens, or both. It is immutable and safe for
// concurrent use.
type Verifier struct {
	keys          [][]byte
	validations   metric.Int64Counter
	accessTokens  *accesstoken.Verifier
	callers       *Callers
	grants        *registrytoken.GrantStore
	grantRequests metric.Int64Counter
}

// Mode reports which token verification mechanisms are active on this verifier.
func (v *Verifier) Mode() AuthMode {
	hasKeys := len(v.keys) > 0
	hasOAuth := v.accessTokens.Enabled()
	switch {
	case hasKeys && hasOAuth:
		return AuthModeOAuthAndSecret
	case hasOAuth:
		return AuthModeOAuthOnly
	default:
		return AuthModeSecretOnly
	}
}

// HMACKeyCount returns the number of HMAC keys loaded (primary plus verification-only).
func (v *Verifier) HMACKeyCount() int {
	return len(v.keys)
}

// RegisterModeMetric registers the hypeman_auth_mode observable gauge reporting
// this verifier's effective authentication mode.
func (v *Verifier) RegisterModeMetric(meter metric.Meter) error {
	mode := v.Mode()
	gauge, err := meter.Int64ObservableGauge(
		"hypeman_auth_mode",
		metric.WithDescription("Effective API authentication mode of this server (1 for the active mode)"),
	)
	if err != nil {
		return err
	}
	_, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(gauge, 1, metric.WithAttributes(attribute.String("mode", string(mode))))
		return nil
	}, gauge)
	return err
}

// WithAccessTokens returns a Verifier that also accepts the access tokens
// that verifier does.
func (v *Verifier) WithAccessTokens(verifier *accesstoken.Verifier) *Verifier {
	out := *v
	out.accessTokens = verifier
	return &out
}

// weakSecrets are placeholders published in the example configs; tokens signed
// with one are forgeable by anyone who has read the repository.
var weakSecrets = map[string]struct{}{
	"dev-secret-change-me": {},
	"change-me":            {},
	"changeme":             {},
	"your-secret-here":     {},
	"jwt-secret":           {},
	"secret":               {},
	"password":             {},
}

// IsWeakSecret reports whether secret is empty, whitespace-only, or a published placeholder.
func IsWeakSecret(secret string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(secret))
	_, weak := weakSecrets[trimmed]
	return trimmed == "" || weak
}

func NewVerifier(signingSecret string, verificationSecrets []string, meter metric.Meter) (*Verifier, error) {
	return NewVerifierWithConfig(VerifierConfig{
		SigningSecret:       signingSecret,
		VerificationSecrets: verificationSecrets,
	}, meter)
}

// NewVerifierWithConfig creates a Verifier for secret-only, oauth-and-secret,
// or oauth-only mode. SigningSecret may be empty only when AccessTokens is
// enabled and VerificationSecrets is empty.
func NewVerifierWithConfig(cfg VerifierConfig, meter metric.Meter) (*Verifier, error) {
	oauthEnabled := cfg.AccessTokens != nil && cfg.AccessTokens.Enabled()

	var keys [][]byte
	if cfg.SigningSecret == "" {
		for i, secret := range cfg.VerificationSecrets {
			if IsWeakSecret(secret) {
				return nil, fmt.Errorf("jwt_verification_secrets entry %d must not be empty or a value published in the examples; a published value cannot be a verification key", i)
			}
		}
		if len(cfg.VerificationSecrets) > 0 {
			return nil, errors.New("jwt_verification_secrets requires jwt_secret to be set")
		}
		if !oauthEnabled {
			return nil, errors.New("JWT_SECRET must be a unique random value; the configured secret is empty or published in the examples")
		}
	} else {
		if IsWeakSecret(cfg.SigningSecret) {
			return nil, errors.New("JWT_SECRET must be a unique random value; the configured secret is empty or published in the examples")
		}
		keys = make([][]byte, 0, 1+len(cfg.VerificationSecrets))
		keys = append(keys, []byte(cfg.SigningSecret))
		for i, secret := range cfg.VerificationSecrets {
			// Every fallback key is tried for every token, so a value published in the
			// examples would let anyone who read the repository mint accepted tokens.
			if IsWeakSecret(secret) {
				return nil, fmt.Errorf("jwt_verification_secrets entry %d must not be empty or a value published in the examples; a published value cannot be a verification key", i)
			}
			keys = append(keys, []byte(secret))
		}
	}

	validations, err := meter.Int64Counter("hypeman_jwt_validations_total",
		metric.WithDescription("Successful JWT signature and claims validations by key role; not authorization decisions"))
	if err != nil {
		return nil, err
	}
	grantRequests, err := meter.Int64Counter("hypeman_registry_grant_requests_total",
		metric.WithDescription("Registry and token endpoint requests authenticated with a local build grant"))
	if err != nil {
		return nil, err
	}
	var accessTokens *accesstoken.Verifier
	if oauthEnabled {
		accessTokens = cfg.AccessTokens
	}
	return &Verifier{
		keys:          keys,
		validations:   validations,
		accessTokens:  accessTokens,
		grantRequests: grantRequests,
	}, nil
}

// WithRegistryGrants enables grant lookup for registry handlers only.
func (v *Verifier) WithRegistryGrants(grants *registrytoken.GrantStore) *Verifier {
	out := *v
	out.grants = grants
	return &out
}

func (v *Verifier) RegistryGrant(token string) (registrytoken.Grant, bool) {
	return v.grants.Lookup(token)
}

func (v *Verifier) RecordRegistryGrant(ctx context.Context) {
	v.grantRequests.Add(ctx, 1)
}

// ParseWithClaims preserves JWT claim validation and only tries another key on
// a signature mismatch. Callers still enforce revocation and authorization.
func (v *Verifier) ParseWithClaims(ctx context.Context, tokenString string, claims jwt.Claims) (*jwt.Token, error) {
	if registrytoken.IsGrant(tokenString) {
		return nil, errors.New("not a JWT")
	}
	// A token that declares itself an access token is never checked against
	// the HMAC keys, and no other token is checked against an authorization
	// server's keys.
	if v.IsAccessToken(tokenString) {
		return v.parseAccessToken(ctx, tokenString, claims)
	}
	if len(v.keys) == 0 {
		return nil, errors.New("JWT secret not configured")
	}
	var err error
	for i, key := range v.keys {
		var token *jwt.Token
		token, err = jwt.ParseWithClaims(tokenString, claims, func(token *jwt.Token) (interface{}, error) {
			if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
			}
			return key, nil
		})
		if err == nil {
			role := "primary"
			if i > 0 {
				role = "fallback"
			}
			v.validations.Add(ctx, 1, metric.WithAttributes(attribute.String("key_role", role)))
			return token, nil
		}
		if !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
			return nil, err
		}
	}
	return nil, err
}

// IsAccessToken reports whether ParseWithClaims checks tokenString against an
// authorization server's keys rather than the HMAC keys.
func (v *Verifier) IsAccessToken(tokenString string) bool {
	return v.accessTokens.Enabled() && accesstoken.Typed(tokenString)
}

// parseAccessToken verifies an authorization server's access token and hands
// its claims to the caller in the shape of an HMAC token's: the scope becomes
// the permissions list. The list is always present, so such a token is never
// read as a token without one, which has full access.
func (v *Verifier) parseAccessToken(ctx context.Context, tokenString string, claims jwt.Claims) (*jwt.Token, error) {
	verified, err := v.accessTokens.Verify(ctx, tokenString)
	if err != nil {
		return nil, err
	}
	fields := map[string]any{
		"iss":         verified.Issuer,
		"sub":         verified.Subject,
		"aud":         verified.Audience,
		"iat":         verified.IssuedAt.Unix(),
		"exp":         verified.ExpiresAt.Unix(),
		"jti":         verified.ID,
		"permissions": verified.Permissions,
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	// MapClaims is passed by value; decoding through its address fills the caller's map.
	if mapped, ok := claims.(jwt.MapClaims); ok {
		err = json.Unmarshal(encoded, &mapped)
	} else {
		err = json.Unmarshal(encoded, claims)
	}
	if err != nil {
		return nil, err
	}
	v.validations.Add(ctx, 1, metric.WithAttributes(attribute.String("key_role", "authorization_server")))
	return &jwt.Token{Raw: tokenString, Claims: claims, Valid: true}, nil
}
