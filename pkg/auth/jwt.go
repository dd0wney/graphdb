package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var (
	ErrInvalidToken  = errors.New("invalid token")
	ErrExpiredToken  = errors.New("token has expired")
	ErrInvalidClaims = errors.New("invalid token claims")
	ErrEmptyUserID   = errors.New("userID cannot be empty")
	ErrEmptyUsername = errors.New("username cannot be empty")
	ErrEmptyRole     = errors.New("role cannot be empty")
	ErrInvalidRole   = errors.New("invalid role")
	ErrShortSecret   = errors.New("secret must be at least 32 characters")
)

// Valid roles
const (
	RoleAdmin  = "admin"
	RoleEditor = "editor"
	RoleViewer = "viewer"
)

var validRoles = map[string]bool{
	RoleAdmin:  true,
	RoleEditor: true,
	RoleViewer: true,
}

// Claims represents JWT claims
type Claims struct {
	UserID    string    `json:"user_id"`
	Username  string    `json:"username"`
	Role      string    `json:"role"`
	TenantID  string    `json:"tenant_id,omitempty"` // Multi-tenancy: empty defaults to "default" tenant
	ExpiresAt time.Time `json:"expires_at"`
	IssuedAt  time.Time `json:"issued_at"`
	// TokenGeneration is the user's token-generation counter at issue time
	// (security audit M-7). UserStore.ActiveUser rejects a token whose
	// generation is not the user's current counter, so bumping the counter (on
	// password change, role change, or explicit revoke) invalidates every
	// outstanding token without rotating the global JWT secret. Absent on
	// legacy / offline-minted tokens → 0.
	TokenGeneration int `json:"gen,omitempty"`
	// External marks a token that an identity provider issued. UserID is then
	// the subject at that provider, so the user store cannot check it.
	External bool `json:"-"`
}

// RefreshClaims represents refresh token claims
type RefreshClaims struct {
	UserID    string    `json:"user_id"`
	ExpiresAt time.Time `json:"expires_at"`
	IssuedAt  time.Time `json:"issued_at"`
	// TokenGeneration is the user's counter at issue time, as in Claims.
	// Absent on a token from before it was added → 0.
	TokenGeneration int `json:"gen,omitempty"`
}

// JWTManager manages JWT token generation and validation
type JWTManager struct {
	secretKey            []byte
	tokenDuration        time.Duration
	refreshTokenDuration time.Duration
}

// NewJWTManager creates a new JWT manager.
// Returns an error if the secret is shorter than 32 characters (security requirement).
func NewJWTManager(secret string, tokenDuration, refreshTokenDuration time.Duration) (*JWTManager, error) {
	if len(secret) < 32 {
		return nil, ErrShortSecret
	}

	return &JWTManager{
		secretKey:            []byte(secret),
		tokenDuration:        tokenDuration,
		refreshTokenDuration: refreshTokenDuration,
	}, nil
}

// GenerateToken generates a new JWT token for the default tenant.
// For multi-tenant operations, use GenerateTokenWithTenant instead.
func (m *JWTManager) GenerateToken(userID, username, role string) (string, error) {
	return m.GenerateTokenWithTenant(userID, username, role, "")
}

// GenerateTokenWithTenant generates a new JWT token with tenant context.
// Empty tenantID defaults to "default" tenant for backward compatibility.
// Equivalent to GenerateTokenWithGeneration with generation 0 — used by the
// offline mint-token CLI, which has no UserStore to read the current
// generation from (such tokens are correctly invalidated by a later
// password/role change that bumps the user's counter past 0).
func (m *JWTManager) GenerateTokenWithTenant(userID, username, role, tenantID string) (string, error) {
	return m.GenerateTokenWithGeneration(userID, username, role, tenantID, 0)
}

// GenerateTokenWithGeneration generates a JWT carrying the user's token
// generation (security audit M-7). Login/refresh paths pass the user's
// current counter so the token can be revoked by bumping it.
func (m *JWTManager) GenerateTokenWithGeneration(userID, username, role, tenantID string, tokenGen int) (string, error) {
	// Validate inputs
	if userID == "" {
		return "", ErrEmptyUserID
	}
	if username == "" {
		return "", ErrEmptyUsername
	}
	if role == "" {
		return "", ErrEmptyRole
	}
	if !validRoles[role] {
		return "", fmt.Errorf("%w: %s", ErrInvalidRole, role)
	}

	now := time.Now()
	expiresAt := now.Add(m.tokenDuration)

	// Create custom claims
	claims := jwt.MapClaims{
		"user_id":    userID,
		"username":   username,
		"role":       role,
		"expires_at": expiresAt.Unix(),
		"issued_at":  now.Unix(),
		"exp":        expiresAt.Unix(), // Standard JWT expiration claim
		"iat":        now.Unix(),       // Standard JWT issued at claim
	}

	// Only include tenant_id if explicitly set
	if tenantID != "" {
		claims["tenant_id"] = tenantID
	}

	// Carry the token generation when non-zero (M-7). Omitting it for the
	// gen-0 case keeps legacy/offline token shape unchanged; absence parses
	// back to 0.
	if tokenGen != 0 {
		claims["gen"] = tokenGen
	}

	// Create token with claims
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

	// Sign token with secret key
	tokenString, err := token.SignedString(m.secretKey)
	if err != nil {
		return "", fmt.Errorf("failed to sign token: %w", err)
	}

	return tokenString, nil
}

// ValidateToken validates a JWT token and returns claims.
// Implements TokenValidator interface.
func (m *JWTManager) ValidateToken(_ context.Context, tokenString string) (*Claims, error) {
	if tokenString == "" {
		return nil, ErrInvalidToken
	}

	// Parse token
	token, err := jwt.Parse(tokenString, func(token *jwt.Token) (any, error) {
		// Verify signing method
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return m.secretKey, nil
	})

	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}

	if !token.Valid {
		return nil, ErrInvalidToken
	}

	// Extract claims
	claimsMap, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, ErrInvalidClaims
	}

	// Extract and validate individual claims
	userID, ok := claimsMap["user_id"].(string)
	if !ok || userID == "" {
		return nil, fmt.Errorf("%w: missing or invalid user_id", ErrInvalidClaims)
	}

	username, ok := claimsMap["username"].(string)
	if !ok || username == "" {
		return nil, fmt.Errorf("%w: missing or invalid username", ErrInvalidClaims)
	}

	role, ok := claimsMap["role"].(string)
	if !ok || role == "" {
		return nil, fmt.Errorf("%w: missing or invalid role", ErrInvalidClaims)
	}

	// Extract timestamps
	expiresAtFloat, ok := claimsMap["expires_at"].(float64)
	if !ok {
		return nil, fmt.Errorf("%w: missing or invalid expires_at", ErrInvalidClaims)
	}
	expiresAt := time.Unix(int64(expiresAtFloat), 0)

	issuedAtFloat, ok := claimsMap["issued_at"].(float64)
	if !ok {
		return nil, fmt.Errorf("%w: missing or invalid issued_at", ErrInvalidClaims)
	}
	issuedAt := time.Unix(int64(issuedAtFloat), 0)

	// Check expiration
	if time.Now().After(expiresAt) {
		return nil, ErrExpiredToken
	}

	// Extract optional tenant_id (empty string if not present for backward compatibility)
	tenantID := ""
	if v, ok := claimsMap["tenant_id"].(string); ok {
		tenantID = v
	}

	// Extract optional token generation (M-7); absent on legacy/offline
	// tokens → 0. JSON numbers decode as float64.
	tokenGen := 0
	if v, ok := claimsMap["gen"].(float64); ok {
		tokenGen = int(v)
	}

	return &Claims{
		UserID:          userID,
		Username:        username,
		Role:            role,
		TenantID:        tenantID,
		ExpiresAt:       expiresAt,
		IssuedAt:        issuedAt,
		TokenGeneration: tokenGen,
	}, nil
}

// GenerateRefreshToken generates a refresh token of generation 0. Use
// GenerateRefreshTokenWithGeneration for a user of a UserStore.
func (m *JWTManager) GenerateRefreshToken(userID string) (string, error) {
	return m.GenerateRefreshTokenWithGeneration(userID, 0)
}

// GenerateRefreshTokenWithGeneration generates a refresh token that carries the
// token generation of the user. Without it a refresh token would outlive a
// password change or a revocation, and give new access tokens.
func (m *JWTManager) GenerateRefreshTokenWithGeneration(userID string, tokenGen int) (string, error) {
	if userID == "" {
		return "", ErrEmptyUserID
	}

	now := time.Now()
	expiresAt := now.Add(m.refreshTokenDuration)

	claims := jwt.MapClaims{
		"user_id":    userID,
		"expires_at": expiresAt.Unix(),
		"issued_at":  now.Unix(),
		"exp":        expiresAt.Unix(),
		"iat":        now.Unix(),
		"type":       "refresh", // Mark as refresh token
	}
	if tokenGen != 0 {
		claims["gen"] = tokenGen
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

	tokenString, err := token.SignedString(m.secretKey)
	if err != nil {
		return "", fmt.Errorf("failed to sign refresh token: %w", err)
	}

	return tokenString, nil
}

// ValidateRefreshToken validates a refresh token and returns the userID. It does
// not check for a revocation: use ValidateRefreshTokenClaims and
// UserStore.ActiveUser for that.
func (m *JWTManager) ValidateRefreshToken(tokenString string) (string, error) {
	claims, err := m.ValidateRefreshTokenClaims(tokenString)
	if err != nil {
		return "", err
	}
	return claims.UserID, nil
}

// ValidateRefreshTokenClaims validates a refresh token and returns its claims.
func (m *JWTManager) ValidateRefreshTokenClaims(tokenString string) (*RefreshClaims, error) {
	if tokenString == "" {
		return nil, ErrInvalidToken
	}

	// Parse token
	token, err := jwt.Parse(tokenString, func(token *jwt.Token) (any, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return m.secretKey, nil
	})

	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}

	if !token.Valid {
		return nil, ErrInvalidToken
	}

	// Extract claims
	claimsMap, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, ErrInvalidClaims
	}

	// Verify it's a refresh token
	tokenType, ok := claimsMap["type"].(string)
	if !ok || tokenType != "refresh" {
		return nil, fmt.Errorf("%w: not a refresh token", ErrInvalidToken)
	}

	// Extract userID
	userID, ok := claimsMap["user_id"].(string)
	if !ok || userID == "" {
		return nil, fmt.Errorf("%w: missing or invalid user_id", ErrInvalidClaims)
	}

	// Check expiration
	expiresAtFloat, ok := claimsMap["expires_at"].(float64)
	if !ok {
		return nil, fmt.Errorf("%w: missing or invalid expires_at", ErrInvalidClaims)
	}
	expiresAt := time.Unix(int64(expiresAtFloat), 0)

	if time.Now().After(expiresAt) {
		return nil, ErrExpiredToken
	}

	refresh := &RefreshClaims{UserID: userID, ExpiresAt: expiresAt}
	if v, ok := claimsMap["issued_at"].(float64); ok {
		refresh.IssuedAt = time.Unix(int64(v), 0)
	}
	if v, ok := claimsMap["gen"].(float64); ok {
		refresh.TokenGeneration = int(v)
	}
	return refresh, nil
}

// Name returns the validator name for logging/debugging.
// Implements TokenValidator interface.
func (m *JWTManager) Name() string {
	return "jwt-hs256"
}

// GetTokenDuration returns the configured token duration
func (m *JWTManager) GetTokenDuration() time.Duration {
	return m.tokenDuration
}
