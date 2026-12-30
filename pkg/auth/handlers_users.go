package auth

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
)

// UserManagementHandler handles user management endpoints
type UserManagementHandler struct {
	userStore  *UserStore
	jwtManager *JWTManager
	// tokenValidator validates incoming access tokens; defaults to
	// jwtManager and is swapped for the composite JWT+OIDC validator via
	// SetTokenValidator so OIDC admins can manage users (M-8 / AUTH-4).
	tokenValidator TokenValidator
}

// NewUserManagementHandler creates a new user management handler
func NewUserManagementHandler(userStore *UserStore, jwtManager *JWTManager) *UserManagementHandler {
	return &UserManagementHandler{
		userStore:      userStore,
		jwtManager:     jwtManager,
		tokenValidator: jwtManager,
	}
}

// SetTokenValidator overrides the access-token validator (nil ignored).
func (h *UserManagementHandler) SetTokenValidator(v TokenValidator) {
	if v != nil {
		h.tokenValidator = v
	}
}

// ServeHTTP implements http.Handler interface for routing
func (h *UserManagementHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// All user management endpoints require authentication and admin role
	claims, err := h.extractAndValidateToken(r)
	if err != nil {
		h.respondError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	if claims.Role != RoleAdmin {
		h.respondError(w, http.StatusForbidden, "Admin access required")
		return
	}

	// The route is the method and the complete path with {id} for the user. A
	// match by prefix sent PUT /api/users/{id}/password to the role handler,
	// which answered 200 and changed nothing.
	path := r.URL.Path
	if tail, ok := strings.CutPrefix(path, "/api/users/"); ok {
		_, action, hasAction := strings.Cut(tail, "/")
		path = "/api/users/{id}"
		if hasAction {
			path += "/" + action
		}
	}

	switch r.Method + " " + path {
	case "GET /api/users":
		h.handleListUsers(w, r)
	case "POST /api/users":
		h.handleCreateUser(w, r)
	case "GET /api/users/{id}":
		h.handleGetUser(w, r)
	case "PUT /api/users/{id}":
		h.handleUpdateUser(w, r)
	case "DELETE /api/users/{id}":
		h.handleDeleteUser(w, r)
	case "PUT /api/users/{id}/password":
		h.handleChangePassword(w, r)
	case "POST /api/users/{id}/revoke-tokens":
		h.handleRevokeTokens(w, r)
	default:
		h.respondError(w, http.StatusNotFound, "Not found")
	}
}

// handleRevokeTokens invalidates every outstanding token for a user by
// bumping its revocation generation (M-7 follow-up — #390 shipped the
// mechanism; this is the explicit admin surface for credential-compromise
// response, without forcing a password or role change).
func (h *UserManagementHandler) handleRevokeTokens(w http.ResponseWriter, r *http.Request) {
	userID := extractUserID(r.URL.Path)
	if userID == "" {
		h.respondError(w, http.StatusBadRequest, "User ID is required")
		return
	}
	if err := h.userStore.RevokeUserTokens(userID); err != nil {
		status, message := userChangeError("revoke tokens", err)
		if errors.Is(err, ErrUserNotFound) {
			status, message = http.StatusNotFound, "User not found"
		}
		h.respondError(w, status, message)
		return
	}
	log.Printf("admin revoked all tokens for user %s", userID)
	h.respondJSON(w, http.StatusOK, map[string]string{"status": "tokens revoked"})
}

// extractUserID extracts user ID from URL path
func extractUserID(path string) string {
	// Path format: /api/users/{id} or /api/users/{id}/password
	parts := strings.Split(strings.TrimPrefix(path, "/api/users/"), "/")
	if len(parts) > 0 {
		return parts[0]
	}
	return ""
}

// handleListUsers returns all users
func (h *UserManagementHandler) handleListUsers(w http.ResponseWriter, _ *http.Request) {
	users := h.userStore.ListUsers()

	response := make([]UserListItem, 0, len(users))
	for _, user := range users {
		response = append(response, UserListItem{
			ID:        user.ID,
			Username:  user.Username,
			Role:      user.Role,
			CreatedAt: user.CreatedAt,
		})
	}

	h.respondJSON(w, http.StatusOK, ListUsersResponse{Users: response})
}

// handleCreateUser creates a new user
func (h *UserManagementHandler) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req CreateUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// Validate request
	if req.Username == "" {
		h.respondError(w, http.StatusBadRequest, "Username is required")
		return
	}
	if req.Password == "" {
		h.respondError(w, http.StatusBadRequest, "Password is required")
		return
	}
	if req.Role == "" {
		req.Role = RoleViewer // Default role
	}

	// Create user
	user, err := h.userStore.CreateUser(req.Username, req.Password, req.Role)
	if err != nil {
		status, message := userChangeError("create user", err)
		h.respondError(w, status, message)
		return
	}

	response := CreateUserResponse{
		User: UserListItem{
			ID:        user.ID,
			Username:  user.Username,
			Role:      user.Role,
			CreatedAt: user.CreatedAt,
		},
	}

	h.respondJSON(w, http.StatusCreated, response)
}

// handleGetUser returns a specific user
func (h *UserManagementHandler) handleGetUser(w http.ResponseWriter, r *http.Request) {
	userID := extractUserID(r.URL.Path)
	if userID == "" {
		h.respondError(w, http.StatusBadRequest, "User ID is required")
		return
	}

	user, err := h.userStore.GetUserByID(userID)
	if err != nil {
		h.respondError(w, http.StatusNotFound, "User not found")
		return
	}

	response := GetUserResponse{
		User: UserListItem{
			ID:        user.ID,
			Username:  user.Username,
			Role:      user.Role,
			CreatedAt: user.CreatedAt,
		},
	}

	h.respondJSON(w, http.StatusOK, response)
}

// handleUpdateUser updates a user's role
func (h *UserManagementHandler) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	userID := extractUserID(r.URL.Path)
	if userID == "" {
		h.respondError(w, http.StatusBadRequest, "User ID is required")
		return
	}

	var req UpdateUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// Update role if provided
	if req.Role != "" {
		if err := h.userStore.UpdateUserRole(userID, req.Role); err != nil {
			status, message := userChangeError("update user", err)
			h.respondError(w, status, message)
			return
		}
	}

	// Get updated user
	user, err := h.userStore.GetUserByID(userID)
	if err != nil {
		h.respondError(w, http.StatusNotFound, "User not found")
		return
	}

	response := UpdateUserResponse{
		User: UserListItem{
			ID:        user.ID,
			Username:  user.Username,
			Role:      user.Role,
			CreatedAt: user.CreatedAt,
		},
	}

	h.respondJSON(w, http.StatusOK, response)
}

// handleDeleteUser deletes a user
func (h *UserManagementHandler) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	userID := extractUserID(r.URL.Path)
	if userID == "" {
		h.respondError(w, http.StatusBadRequest, "User ID is required")
		return
	}

	if err := h.userStore.DeleteUser(userID); err != nil {
		status, message := userChangeError("delete user", err)
		h.respondError(w, status, message)
		return
	}

	h.respondJSON(w, http.StatusOK, DeleteUserResponse{Success: true})
}

// handleChangePassword changes a user's password
func (h *UserManagementHandler) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	userID := extractUserID(r.URL.Path)
	if userID == "" {
		h.respondError(w, http.StatusBadRequest, "User ID is required")
		return
	}

	var req ChangePasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if req.NewPassword == "" {
		h.respondError(w, http.StatusBadRequest, "New password is required")
		return
	}

	if err := h.userStore.ChangePassword(userID, req.NewPassword); err != nil {
		status, message := userChangeError("change password", err)
		h.respondError(w, status, message)
		return
	}

	h.respondJSON(w, http.StatusOK, ChangePasswordResponse{Success: true})
}

// Helper methods

func (h *UserManagementHandler) extractAndValidateToken(r *http.Request) (*Claims, error) {
	return authenticate(r, h.tokenValidator, h.userStore)
}

func (h *UserManagementHandler) respondJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		log.Printf("Error encoding JSON response: %v", err)
	}
}

func (h *UserManagementHandler) respondError(w http.ResponseWriter, status int, message string) {
	response := ErrorResponse{
		Error:   http.StatusText(status),
		Message: message,
	}
	h.respondJSON(w, status, response)
}

// Request/Response types

// UserListItem represents a user in list responses
type UserListItem struct {
	ID        string `json:"id"`
	Username  string `json:"username"`
	Role      string `json:"role"`
	CreatedAt int64  `json:"created_at"`
}

// ListUsersResponse is the response for listing users
type ListUsersResponse struct {
	Users []UserListItem `json:"users"`
}

// CreateUserRequest is the request for creating a user
type CreateUserRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Role     string `json:"role"`
}

// CreateUserResponse is the response for creating a user
type CreateUserResponse struct {
	User UserListItem `json:"user"`
}

// GetUserResponse is the response for getting a user
type GetUserResponse struct {
	User UserListItem `json:"user"`
}

// UpdateUserRequest is the request for updating a user
type UpdateUserRequest struct {
	Role string `json:"role"`
}

// UpdateUserResponse is the response for updating a user
type UpdateUserResponse struct {
	User UserListItem `json:"user"`
}

// DeleteUserResponse is the response for deleting a user
type DeleteUserResponse struct {
	Success bool `json:"success"`
}

// ChangePasswordRequest is the request for changing password
type ChangePasswordRequest struct {
	NewPassword string `json:"new_password"`
}

// ChangePasswordResponse is the response for changing password
type ChangePasswordResponse struct {
	Success bool `json:"success"`
}
