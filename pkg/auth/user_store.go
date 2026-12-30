package auth

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

var (
	ErrUserNotFound       = errors.New("user not found")
	ErrUserExists         = errors.New("user already exists")
	ErrEmptyPassword      = errors.New("password cannot be empty")
	ErrWeakPassword       = errors.New("password must be at least 8 characters")
	ErrInvalidUsername    = errors.New("username must be 3-50 alphanumeric characters")
	ErrPasswordHashFailed = errors.New("failed to hash password")
	// ErrUsersNotSaved means the change could not be written to disk safely. It
	// has no effect in the running server, but a restart can show it if the disk
	// failed at the last step. Repeat the change until it succeeds.
	ErrUsersNotSaved = errors.New("the user change could not be saved")
	// ErrTokenRevoked means the token is older than the last password change,
	// role change or revocation of its user.
	ErrTokenRevoked = errors.New("token has been revoked")
)

const (
	MinPasswordLength = 8
	MinUsernameLength = 3
	MaxUsernameLength = 50
	BcryptCost        = 12 // Cost factor for bcrypt
)

var usernameRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// AuthProvider indicates how a user authenticates
type AuthProvider string

const (
	AuthProviderLocal AuthProvider = "local"
	AuthProviderOIDC  AuthProvider = "oidc"
)

// User represents a user in the system
type User struct {
	ID           string `json:"id"`
	Username     string `json:"username"`
	PasswordHash string `json:"-"` // Never serialize password hash
	Role         string `json:"role"`
	CreatedAt    int64  `json:"created_at"`
	// TokenGeneration is the user's revocation counter (security audit
	// M-7). It is embedded in every login-issued JWT, and ActiveUser rejects
	// a token with a different generation. Bumped on password change, role
	// change, or explicit RevokeUserTokens — invalidating all outstanding
	// tokens for the user without rotating the global JWT secret.
	TokenGeneration int `json:"token_generation,omitempty"`

	// OIDC-specific fields (populated for OIDC users)
	AuthProvider  AuthProvider `json:"auth_provider,omitempty"`
	OIDCSubject   string       `json:"oidc_subject,omitempty"` // OIDC 'sub' claim - unique per issuer
	OIDCIssuer    string       `json:"oidc_issuer,omitempty"`  // OIDC issuer URL
	OIDCRole      string       `json:"oidc_role,omitempty"`    // Role that the provider gave at the last login
	Email         string       `json:"email,omitempty"`        // User's email (from OIDC or manual)
	EmailVerified bool         `json:"email_verified,omitempty"`
	DisplayName   string       `json:"display_name,omitempty"`  // Full name from OIDC
	Picture       string       `json:"picture,omitempty"`       // Profile picture URL
	LastLoginAt   int64        `json:"last_login_at,omitempty"` // Last successful login timestamp
}

// revokeTokens moves the user to a new token generation. The clock keeps a value
// from coming back: after the restore of an older file, a count alone would
// reach the generation of a token from before the restore again.
func (u *User) revokeTokens() {
	u.TokenGeneration = max(u.TokenGeneration+1, int(time.Now().Unix()))
}

// IsOIDCUser returns true if the user was provisioned via OIDC
func (u *User) IsOIDCUser() bool {
	return u.AuthProvider == AuthProviderOIDC
}

// UserStore manages user storage and authentication.
//
// A stored User never changes: a change stores a new one. So a caller can read
// the User that it got without a lock.
type UserStore struct {
	users       map[string]*User  // userID -> User
	usernameMap map[string]string // username -> userID
	oidcSubMap  map[string]string // "issuer|subject" -> userID (for OIDC user lookup)
	mu          sync.RWMutex

	// changeMu is held for a complete change or save, so that no older state
	// is written last. Taken before mu. Only a holder writes the maps, so a
	// holder can read them without mu.
	changeMu sync.Mutex
	dataDir  string // where a change is saved; empty for a store in memory
}

// NewUserStore creates a new user store
func NewUserStore() *UserStore {
	return &UserStore{
		users:       make(map[string]*User),
		usernameMap: make(map[string]string),
		oidcSubMap:  make(map[string]string),
	}
}

// PersistTo saves each later change to dataDir before the change takes effect.
// Without this call the store is in memory only.
func (s *UserStore) PersistTo(dataDir string) {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	s.dataDir = dataDir
}

// ActiveUser returns the user of a token that this server issued. It refuses a
// token of a user that is gone, and a token from before the last password
// change, role change or revocation.
//
// A generation above the present one is refused too. It is from a state that a
// restore or an older release lost, and a later revocation would miss it.
func (s *UserStore) ActiveUser(userID string, tokenGeneration int) (*User, error) {
	user, err := s.GetUserByID(userID)
	if err != nil {
		return nil, err
	}
	if tokenGeneration != user.TokenGeneration {
		return nil, ErrTokenRevoked
	}
	return user, nil
}

// put stores user in place of the one with the same ID. Caller holds changeMu.
func (s *UserStore) put(user *User) error {
	users := maps.Clone(s.users)
	users[user.ID] = user
	return s.replace(users)
}

// replace saves users and then makes them the state of the store. In this order
// no request sees a change that a restart can lose. Caller holds changeMu.
func (s *UserStore) replace(users map[string]*User) error {
	if s.dataDir != "" {
		if err := writeUsers(s.dataDir, users); err != nil {
			return fmt.Errorf("%w: %w", ErrUsersNotSaved, err)
		}
	}
	s.publish(users)
	return nil
}

// publish makes users the state of the store. Caller holds changeMu.
func (s *UserStore) publish(users map[string]*User) {
	usernames := make(map[string]string, len(users))
	subjects := make(map[string]string)
	for id, user := range users {
		usernames[user.Username] = id
		if user.OIDCSubject != "" && user.OIDCIssuer != "" {
			subjects[oidcKey(user.OIDCIssuer, user.OIDCSubject)] = id
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users, s.usernameMap, s.oidcSubMap = users, usernames, subjects
}

// change stores a changed copy of a user. Caller holds changeMu.
func (s *UserStore) change(userID string, apply func(*User)) error {
	user, exists := s.users[userID]
	if !exists {
		return fmt.Errorf("%w: %s", ErrUserNotFound, userID)
	}
	next := *user
	apply(&next)
	return s.put(&next)
}

// oidcKey creates a unique key for OIDC subject lookup (issuer + subject)
func oidcKey(issuer, subject string) string {
	return issuer + "|" + subject
}

// CreateUser creates a new user with hashed password
func (s *UserStore) CreateUser(username, password, role string) (*User, error) {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()

	// Validate username
	if err := validateUsername(username); err != nil {
		return nil, err
	}

	// Check for duplicate username
	if _, exists := s.usernameMap[username]; exists {
		return nil, fmt.Errorf("%w: %s", ErrUserExists, username)
	}

	// Validate password
	if err := validatePassword(password); err != nil {
		return nil, err
	}

	// Validate role
	if !validRoles[role] {
		return nil, fmt.Errorf("%w: %s", ErrInvalidRole, role)
	}

	// Hash password
	hashedPassword, err := hashPassword(password)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPasswordHashFailed, err)
	}

	// Create user
	user := &User{
		ID:           uuid.New().String(),
		Username:     username,
		PasswordHash: hashedPassword,
		Role:         role,
		AuthProvider: AuthProviderLocal,
		CreatedAt:    0, // Will be set by application
	}

	if err := s.put(user); err != nil {
		return nil, err
	}
	return user, nil
}

// GetUserByUsername retrieves a user by username
func (s *UserStore) GetUserByUsername(username string) (*User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if username == "" {
		return nil, ErrInvalidUsername
	}

	userID, exists := s.usernameMap[username]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrUserNotFound, username)
	}

	user, exists := s.users[userID]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrUserNotFound, username)
	}

	return user, nil
}

// GetUserByID retrieves a user by ID
func (s *UserStore) GetUserByID(userID string) (*User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if userID == "" {
		return nil, ErrUserNotFound
	}

	user, exists := s.users[userID]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrUserNotFound, userID)
	}

	return user, nil
}

// VerifyPassword verifies a password against a user's stored hash
func (s *UserStore) VerifyPassword(user *User, password string) bool {
	if user == nil || password == "" {
		return false
	}

	err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password))
	return err == nil
}

// ListUsers returns all users
func (s *UserStore) ListUsers() []*User {
	s.mu.RLock()
	defer s.mu.RUnlock()

	users := make([]*User, 0, len(s.users))
	for _, user := range s.users {
		users = append(users, user)
	}

	return users
}

// UpdateUserRole updates a user's role
func (s *UserStore) UpdateUserRole(userID, newRole string) error {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()

	// Validate role
	if !validRoles[newRole] {
		return fmt.Errorf("%w: %s", ErrInvalidRole, newRole)
	}

	// Update role and bump the generation counter (M-7 / closes AUTH-7):
	// a role downgrade must take effect on outstanding tokens, not linger
	// until they expire — bumping the counter forces re-auth at the new role.
	return s.change(userID, func(user *User) {
		user.Role = newRole
		user.revokeTokens()
	})
}

// DeleteUser deletes a user
func (s *UserStore) DeleteUser(userID string) error {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()

	if _, exists := s.users[userID]; !exists {
		return fmt.Errorf("%w: %s", ErrUserNotFound, userID)
	}
	users := maps.Clone(s.users)
	delete(users, userID)
	return s.replace(users)
}

// ChangePassword changes a user's password
func (s *UserStore) ChangePassword(userID, newPassword string) error {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()

	// Validate password
	if err := validatePassword(newPassword); err != nil {
		return err
	}

	// Hash new password
	hashedPassword, err := hashPassword(newPassword)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPasswordHashFailed, err)
	}

	// Update password and revoke all outstanding tokens (M-7): a password
	// change must invalidate sessions issued under the old password.
	return s.change(userID, func(user *User) {
		user.PasswordHash = hashedPassword
		user.revokeTokens()
	})
}

// RevokeUserTokens invalidates every outstanding token for the user by
// bumping its generation counter (security audit M-7). ActiveUser then refuses
// each access token and refresh token from before the call.
// Use after a credential compromise or to force re-authentication.
func (s *UserStore) RevokeUserTokens(userID string) error {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	return s.change(userID, (*User).revokeTokens)
}

// Helper functions

func validateUsername(username string) error {
	if len(username) < MinUsernameLength || len(username) > MaxUsernameLength {
		return ErrInvalidUsername
	}

	if !usernameRegex.MatchString(username) {
		return ErrInvalidUsername
	}

	return nil
}

func validatePassword(password string) error {
	if password == "" {
		return ErrEmptyPassword
	}

	if len(password) < MinPasswordLength {
		return ErrWeakPassword
	}

	return nil
}

func hashPassword(password string) (string, error) {
	hashedBytes, err := bcrypt.GenerateFromPassword([]byte(password), BcryptCost)
	if err != nil {
		return "", err
	}

	return string(hashedBytes), nil
}

// OIDC User Provisioning

// OIDCUserInfo contains OIDC claims for user provisioning
type OIDCUserInfo struct {
	Subject           string // OIDC 'sub' claim (required)
	Issuer            string // OIDC issuer URL (required)
	Email             string
	EmailVerified     bool
	Name              string // Display name
	PreferredUsername string
	Picture           string
	Role              string // Mapped GraphDB role
}

// GetUserByOIDCSubject looks up a user by their OIDC issuer and subject
func (s *UserStore) GetUserByOIDCSubject(issuer, subject string) (*User, error) {
	if issuer == "" || subject == "" {
		return nil, ErrUserNotFound
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	userID, exists := s.oidcSubMap[oidcKey(issuer, subject)]
	if !exists {
		return nil, ErrUserNotFound
	}

	user, exists := s.users[userID]
	if !exists {
		return nil, ErrUserNotFound
	}

	return user, nil
}

// CreateOrUpdateOIDCUser creates a new OIDC user or updates an existing one.
// This implements the "auto-provision on first login" pattern.
// Returns the user and whether it was newly created.
func (s *UserStore) CreateOrUpdateOIDCUser(info *OIDCUserInfo, createdAt int64) (*User, bool, error) {
	if info.Subject == "" || info.Issuer == "" {
		return nil, false, errors.New("OIDC subject and issuer are required")
	}

	s.changeMu.Lock()
	defer s.changeMu.Unlock()

	isNew := false

	// Check if user already exists
	userID, exists := s.oidcSubMap[oidcKey(info.Issuer, info.Subject)]
	var user *User

	if exists {
		// Update existing user
		stored := s.users[userID]
		next := *stored
		user = &next
		user.Email = info.Email
		user.EmailVerified = info.EmailVerified
		user.DisplayName = info.Name
		user.Picture = info.Picture
		user.LastLoginAt = createdAt

		// The last change of the role counts. The provider can raise and lower
		// it, and a login with no change at the provider keeps the role that
		// an administrator set here.
		if info.Role != "" && info.Role != user.OIDCRole {
			user.OIDCRole = info.Role
			if user.Role != info.Role {
				user.Role = info.Role
				user.revokeTokens()
			}
		}

		// The time of the last login alone is not worth a write to disk at
		// each login. It reaches the file with the next change.
		sameButTime := *stored
		sameButTime.LastLoginAt = user.LastLoginAt
		if sameButTime == *user {
			users := maps.Clone(s.users)
			users[userID] = user
			s.publish(users)
			return user, false, nil
		}
	} else {
		// Create new user
		isNew = true
		username := s.generateOIDCUsername(info)
		role := info.Role
		if role == "" {
			role = RoleViewer // Default role
		}

		user = &User{
			ID:            uuid.New().String(),
			Username:      username,
			PasswordHash:  "", // OIDC users don't have passwords
			Role:          role,
			AuthProvider:  AuthProviderOIDC,
			OIDCSubject:   info.Subject,
			OIDCIssuer:    info.Issuer,
			OIDCRole:      info.Role,
			Email:         info.Email,
			EmailVerified: info.EmailVerified,
			DisplayName:   info.Name,
			Picture:       info.Picture,
			CreatedAt:     createdAt,
			LastLoginAt:   createdAt,
		}
	}

	if err := s.put(user); err != nil {
		return nil, false, err
	}
	return user, isNew, nil
}

// generateOIDCUsername creates a username for an OIDC user
// Priority: preferred_username > email (before @) > subject
func (s *UserStore) generateOIDCUsername(info *OIDCUserInfo) string {
	var base string

	if info.PreferredUsername != "" {
		base = info.PreferredUsername
	} else if info.Email != "" {
		// Use part before @ as base
		if idx := indexByte(info.Email, '@'); idx > 0 {
			base = info.Email[:idx]
		} else {
			base = info.Email
		}
	} else {
		base = "oidc_user"
	}

	// Sanitize to valid username characters
	base = sanitizeUsername(base)

	// Ensure minimum length
	if len(base) < MinUsernameLength {
		base += "_user"
	}

	// Ensure uniqueness
	username := base
	counter := 1
	for {
		if _, exists := s.usernameMap[username]; !exists {
			return username
		}
		username = fmt.Sprintf("%s_%d", base, counter)
		counter++
	}
}

// sanitizeUsername removes invalid characters from a username
func sanitizeUsername(s string) string {
	result := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-' {
			result = append(result, c)
		}
	}
	if len(result) > MaxUsernameLength {
		result = result[:MaxUsernameLength]
	}
	return string(result)
}

// indexByte returns the index of the first byte c in s, or -1 if not found
func indexByte(s string, c byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return i
		}
	}
	return -1
}
