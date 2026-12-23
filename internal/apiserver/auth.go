// Package apiserver implements the declarative HTTP/WebSocket control-plane API
// server with AuthN/AuthZ, per-tenant APF rate limiting, quota admission,
// correlation logging, and Prometheus metrics.
package apiserver

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// DefaultTenantID is the built-in tenant ensured by BootstrapAdmin.
	DefaultTenantID = "tnt_default"
	// DefaultTenantName is the name of the built-in tenant.
	DefaultTenantName = "default"

	// RoleAdmin grants full cluster-wide administrative privileges.
	RoleAdmin = "admin"
	// RoleMember grants read/write access within the principal's tenant.
	RoleMember = "member"
	// RoleViewer grants read-only access within the principal's tenant.
	RoleViewer = "viewer"

	// APIKeyPrefix is the plaintext prefix for Compute API keys.
	APIKeyPrefix = "cmp_"
	// NodeTokenPrefix is the plaintext prefix for Compute node enrollment tokens.
	NodeTokenPrefix = "cmpn_"

	defaultTokenTTL = 24 * time.Hour
)

// Principal identifies the authenticated caller for a request.
type Principal struct {
	UserID     string
	Username   string
	TenantID   string
	Role       string
	Scopes     []string
	AuthMethod string // "jwt" | "api_key"
}

// IsAdmin reports whether p has the admin role.
func (p *Principal) IsAdmin() bool {
	return p != nil && p.Role == RoleAdmin
}

// CanWrite reports whether p is permitted to perform mutating operations.
func (p *Principal) CanWrite() bool {
	return p != nil && (p.Role == RoleAdmin || p.Role == RoleMember)
}

type principalContextKey struct{}

// WithPrincipal attaches p to ctx.
func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, principalContextKey{}, p)
}

// PrincipalFromContext returns the Principal stored on ctx, or nil if absent.
func PrincipalFromContext(ctx context.Context) *Principal {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(principalContextKey{}).(*Principal)
	return p
}

// RequireAdmin returns an error if p is nil or not an admin.
func RequireAdmin(p *Principal) error {
	if p == nil {
		return errors.New("authentication required")
	}
	if p.Role != RoleAdmin {
		return errors.New("admin role required")
	}
	return nil
}

// RequireTenantAccess returns an error if p cannot access tenantID.
func RequireTenantAccess(p *Principal, tenantID string) error {
	if p == nil {
		return errors.New("authentication required")
	}
	if p.Role == RoleAdmin {
		return nil
	}
	if tenantID == "" || p.TenantID != tenantID {
		return fmt.Errorf("access denied for tenant %q", tenantID)
	}
	return nil
}

// HashPassword hashes plaintext using bcrypt.
func HashPassword(password string) (string, error) {
	if password == "" {
		return "", errors.New("password must not be empty")
	}
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// VerifyPassword compares a bcrypt hash against a plaintext password.
func VerifyPassword(hash, password string) bool {
	if hash == "" || password == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// HashSecret returns the lowercase hex-encoded SHA-256 digest of secret.
func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// GenerateAPIKey generates a new cryptographically random API key ("cmp_<hex>"),
// its short display prefix, and its SHA-256 hash.
func GenerateAPIKey() (plaintext, prefix, keyHash string, err error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", "", "", err
	}
	plaintext = APIKeyPrefix + hex.EncodeToString(raw)
	prefix = plaintext[:12]
	keyHash = HashSecret(plaintext)
	return plaintext, prefix, keyHash, nil
}

// GenerateNodeToken generates a new cryptographically random node enrollment token
// ("cmpn_<hex>") and its SHA-256 hash.
func GenerateNodeToken() (plaintext, tokenHash string, err error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	plaintext = NodeTokenPrefix + hex.EncodeToString(raw)
	tokenHash = HashSecret(plaintext)
	return plaintext, tokenHash, nil
}

// JWTClaims represents the signed HS256 JWT payload.
type JWTClaims struct {
	Sub      string   `json:"sub"`
	Username string   `json:"username"`
	TenantID string   `json:"tenant_id"`
	Role     string   `json:"role"`
	Scopes   []string `json:"scopes,omitempty"`
	Iat      int64    `json:"iat"`
	Exp      int64    `json:"exp"`
}

var jwtHeaderB64 = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))

// SignToken creates a compact HS256 JWT signed with secret.
func SignToken(secret []byte, claims JWTClaims) (string, error) {
	if len(secret) == 0 {
		return "", errors.New("jwt secret must not be empty")
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payload)
	signingInput := jwtHeaderB64 + "." + payloadB64
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(signingInput))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signingInput + "." + sigB64, nil
}

// VerifyToken validates an HS256 JWT signature and expiration using constant-time HMAC comparison.
func VerifyToken(secret []byte, tokenStr string) (*JWTClaims, error) {
	if len(secret) == 0 {
		return nil, errors.New("jwt secret not configured")
	}
	parts := strings.Split(tokenStr, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed jwt")
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("invalid jwt header encoding")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}
	if err := json.Unmarshal(headerBytes, &hdr); err != nil || hdr.Alg != "HS256" {
		return nil, errors.New("unsupported jwt algorithm")
	}

	signingInput := parts[0] + "." + parts[1]
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(signingInput))
	expectedSig := mac.Sum(nil)

	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("invalid jwt signature encoding")
	}
	if !hmac.Equal(expectedSig, gotSig) {
		return nil, errors.New("invalid jwt signature")
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("invalid jwt payload encoding")
	}
	var claims JWTClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, errors.New("invalid jwt claims")
	}
	if claims.Exp > 0 && time.Now().Unix() >= claims.Exp {
		return nil, errors.New("jwt expired")
	}
	return &claims, nil
}

// Authenticator validates Bearer JWTs and cmp_ API keys against Store.
type Authenticator struct {
	store     *store.Store
	jwtSecret []byte
	tokenTTL  time.Duration
}

// NewAuthenticator creates a new Authenticator. If jwtSecret is empty, a random 32-byte
// ephemeral secret is generated.
func NewAuthenticator(st *store.Store, jwtSecret []byte, tokenTTL time.Duration) *Authenticator {
	if len(jwtSecret) == 0 {
		jwtSecret = make([]byte, 32)
		_, _ = rand.Read(jwtSecret)
	}
	if tokenTTL <= 0 {
		tokenTTL = defaultTokenTTL
	}
	secretCopy := make([]byte, len(jwtSecret))
	copy(secretCopy, jwtSecret)
	return &Authenticator{
		store:     st,
		jwtSecret: secretCopy,
		tokenTTL:  tokenTTL,
	}
}

// TokenTTL returns the configured JWT lifetime.
func (a *Authenticator) TokenTTL() time.Duration {
	return a.tokenTTL
}

// IssueToken signs a new JWT for user and returns the token and its expiry time.
func (a *Authenticator) IssueToken(user *model.User) (string, time.Time, error) {
	now := time.Now().UTC()
	exp := now.Add(a.tokenTTL)
	claims := JWTClaims{
		Sub:      user.ID,
		Username: user.Username,
		TenantID: user.TenantID,
		Role:     user.Role,
		Iat:      now.Unix(),
		Exp:      exp.Unix(),
	}
	tok, err := SignToken(a.jwtSecret, claims)
	if err != nil {
		return "", time.Time{}, err
	}
	return tok, exp, nil
}

// AuthenticateToken validates a Bearer token (JWT or cmp_ API key) and returns the Principal.
func (a *Authenticator) AuthenticateToken(ctx context.Context, rawToken string) (*Principal, error) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return nil, errors.New("empty bearer token")
	}

	if strings.HasPrefix(rawToken, APIKeyPrefix) {
		return a.authenticateAPIKey(ctx, rawToken)
	}

	claims, err := VerifyToken(a.jwtSecret, rawToken)
	if err != nil {
		return nil, err
	}
	return &Principal{
		UserID:     claims.Sub,
		Username:   claims.Username,
		TenantID:   claims.TenantID,
		Role:       claims.Role,
		Scopes:     claims.Scopes,
		AuthMethod: "jwt",
	}, nil
}

func (a *Authenticator) authenticateAPIKey(ctx context.Context, plaintext string) (*Principal, error) {
	if a.store == nil {
		return nil, errors.New("store unavailable")
	}
	targetHash := HashSecret(plaintext)
	keys, _, err := store.ListTyped[model.APIKey](ctx, a.store, model.KindAPIKey, store.ListFilter{})
	if err != nil {
		return nil, fmt.Errorf("lookup api keys: %w", err)
	}
	now := time.Now().UTC()
	for i := range keys {
		k := &keys[i]
		if k.KeyHash == "" {
			continue
		}
		if !hmac.Equal([]byte(k.KeyHash), []byte(targetHash)) {
			continue
		}
		if k.ExpiresAt != nil && now.After(*k.ExpiresAt) {
			return nil, errors.New("api key expired")
		}
		var user model.User
		if err := a.store.Get(ctx, model.KindUser, k.UserID, &user); err != nil {
			return nil, errors.New("api key owner not found")
		}
		if user.Disabled {
			return nil, errors.New("api key owner disabled")
		}
		return &Principal{
			UserID:     user.ID,
			Username:   user.Username,
			TenantID:   k.TenantID,
			Role:       user.Role,
			Scopes:     k.Scopes,
			AuthMethod: "api_key",
		}, nil
	}
	return nil, errors.New("invalid api key")
}

// AuthenticateUser verifies username and password against Store and returns the User.
func (a *Authenticator) AuthenticateUser(ctx context.Context, username, password string) (*model.User, error) {
	if a.store == nil {
		return nil, errors.New("store unavailable")
	}
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return nil, errors.New("invalid credentials")
	}
	users, _, err := store.ListTyped[model.User](ctx, a.store, model.KindUser, store.ListFilter{})
	if err != nil {
		return nil, fmt.Errorf("lookup users: %w", err)
	}
	for i := range users {
		u := &users[i]
		if strings.EqualFold(u.Username, username) || strings.EqualFold(u.Email, username) {
			if u.Disabled {
				return nil, errors.New("user disabled")
			}
			if !VerifyPassword(u.PasswordHash, password) {
				return nil, errors.New("invalid credentials")
			}
			return u, nil
		}
	}
	return nil, errors.New("invalid credentials")
}

// BootstrapAdmin ensures the default tenant (tnt_default) and an admin user exist in Store.
// It is idempotent and safe to call on every daemon startup.
func BootstrapAdmin(ctx context.Context, st *store.Store, username, password string) (*model.Tenant, *model.User, error) {
	if st == nil {
		return nil, nil, errors.New("store must not be nil")
	}
	if strings.TrimSpace(username) == "" {
		username = "admin"
	}
	if strings.TrimSpace(password) == "" {
		return nil, nil, errors.New("bootstrap admin password must not be empty")
	}

	// Ensure default tenant.
	var tenant model.Tenant
	err := st.Get(ctx, model.KindTenant, DefaultTenantID, &tenant)
	if errors.Is(err, store.ErrNotFound) {
		tenant = model.Tenant{
			ObjectMeta: model.ObjectMeta{
				ID:       DefaultTenantID,
				Name:     DefaultTenantName,
				TenantID: DefaultTenantID,
			},
			Spec: model.TenantSpec{
				Weight: 100,
			},
		}
		if createErr := st.Create(ctx, model.KindTenant, &tenant); createErr != nil && !errors.Is(createErr, store.ErrAlreadyExists) {
			return nil, nil, fmt.Errorf("create default tenant: %w", createErr)
		}
	} else if err != nil {
		return nil, nil, fmt.Errorf("get default tenant: %w", err)
	}

	// Ensure admin user.
	users, _, err := store.ListTyped[model.User](ctx, st, model.KindUser, store.ListFilter{TenantID: DefaultTenantID})
	if err != nil {
		return nil, nil, fmt.Errorf("list users: %w", err)
	}
	for i := range users {
		if strings.EqualFold(users[i].Username, username) {
			return &tenant, &users[i], nil
		}
	}

	hash, err := HashPassword(password)
	if err != nil {
		return nil, nil, fmt.Errorf("hash bootstrap admin password: %w", err)
	}
	user := model.User{
		ObjectMeta: model.ObjectMeta{
			ID:       store.NewUserID(),
			Name:     username,
			TenantID: DefaultTenantID,
		},
		Email:        username + "@compute.local",
		Username:     username,
		PasswordHash: hash,
		Role:         RoleAdmin,
	}
	if err := st.Create(ctx, model.KindUser, &user); err != nil {
		return nil, nil, fmt.Errorf("create bootstrap admin user: %w", err)
	}
	return &tenant, &user, nil
}
