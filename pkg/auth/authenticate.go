package auth

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
)

// authenticate returns the claims of the bearer token of r. A token that this
// server issued counts only while its user exists and nothing revoked it. The
// identity provider decides about its own tokens.
func authenticate(r *http.Request, validator TokenValidator, users *UserStore) (*Claims, error) {
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		return nil, errors.New("missing authorization header")
	}
	scheme, token, ok := strings.Cut(authHeader, " ")
	if !ok || scheme != "Bearer" {
		return nil, errors.New("invalid authorization header format")
	}

	claims, err := validator.ValidateToken(r.Context(), token)
	if err != nil {
		return nil, fmt.Errorf("invalid token: %w", err)
	}
	if claims.External {
		return claims, nil
	}
	if _, err := users.ActiveUser(claims.UserID, claims.TokenGeneration); err != nil {
		return nil, fmt.Errorf("invalid token: %w", err)
	}
	return claims, nil
}

// inactiveMessage is the text for a client whose token ActiveUser refused.
func inactiveMessage(err error) string {
	if errors.Is(err, ErrTokenRevoked) {
		return "Token has been revoked"
	}
	return "User not found"
}

// userChangeError returns the status and the text for a failed change of a user.
// A failed save goes to the log only, because its text has a path.
func userChangeError(action string, err error) (status int, message string) {
	if errors.Is(err, ErrUsersNotSaved) {
		log.Printf("failed to %s: %v", action, err)
		return http.StatusInternalServerError, "The server could not save the change. Send the request again."
	}
	return http.StatusBadRequest, fmt.Sprintf("Failed to %s: %v", action, err)
}
