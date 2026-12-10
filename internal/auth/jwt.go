package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"kumopod-backend/internal/httpx"
)

type Claims struct {
	UserID   string `json:"uid"`
	Email    string `json:"email"`
	Role     string `json:"role"`
	ViaAPIKey bool  `json:"-"`
	jwt.RegisteredClaims
}

type ctxKey string

const claimsKey ctxKey = "kumopod_claims"

func SignToken(secret string, expiryHours int, userID, email, role string) (string, error) {
	now := time.Now()
	claims := Claims{
		UserID: userID,
		Email:  email,
		Role:   role,
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Duration(expiryHours) * time.Hour)),
			Issuer:    "kumopod-api",
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return tok.SignedString([]byte(secret))
}

func ParseToken(secret, tokenStr string) (*Claims, error) {
	tok, err := jwt.ParseWithClaims(tokenStr, &Claims{}, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, errors.New("unexpected signing method")
		}
		return []byte(secret), nil
	})
	if err != nil {
		return nil, err
	}
	claims, ok := tok.Claims.(*Claims)
	if !ok || !tok.Valid {
		return nil, errors.New("invalid token")
	}
	return claims, nil
}

func HashAPIKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func GetClaims(ctx context.Context) *Claims {
	v, _ := ctx.Value(claimsKey).(*Claims)
	return v
}

func userStatusCacheKey(userID string) string {
	return "auth:ustatus:" + userID
}

func InvalidateUserStatusCache(ctx context.Context, rdb *redis.Client, userID string) {
	if rdb != nil && userID != "" {
		_ = rdb.Del(ctx, userStatusCacheKey(userID)).Err()
	}
}

func lookupUserStatus(ctx context.Context, pool *pgxpool.Pool, rdb *redis.Client, userID string) (string, error) {
	if rdb != nil {
		if cached, err := rdb.Get(ctx, userStatusCacheKey(userID)).Result(); err == nil && cached != "" {
			return cached, nil
		}
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM users WHERE id = $1`, userID).Scan(&status); err != nil {
		return "", err
	}
	if rdb != nil {
		_ = rdb.Set(ctx, userStatusCacheKey(userID), status, 30*time.Second).Err()
	}
	return status, nil
}

func RequireAuth(jwtSecret string, pool *pgxpool.Pool, rdb *redis.Client) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := extractBearer(r)
			if raw == "" {
				httpx.WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED", "Token otorisasi diperlukan.")
				return
			}
			claims, err := ParseToken(jwtSecret, raw)
			if err != nil {
				httpx.WriteError(w, http.StatusUnauthorized, "INVALID_TOKEN", "Sesi tidak valid atau kedaluwarsa.")
				return
			}

			status, err := lookupUserStatus(r.Context(), pool, rdb, claims.UserID)
			if err != nil {
				httpx.WriteError(w, http.StatusUnauthorized, "USER_NOT_FOUND", "Akun tidak ditemukan.")
				return
			}
			if status == "suspended" {
				httpx.WriteError(w, http.StatusForbidden, "ACCOUNT_SUSPENDED", "Akun ini sedang ditangguhkan oleh administrator.")
				return
			}

			ctx := context.WithValue(r.Context(), claimsKey, claims)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := GetClaims(r.Context())
		if c == nil || c.Role != "admin" {
			httpx.WriteError(w, http.StatusForbidden, "FORBIDDEN", "Akses khusus operator Admin.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireAuthOrAPIKey accepts either a JWT Bearer token OR a Customer API Key (kp_live_...).
func RequireAuthOrAPIKey(jwtSecret string, pool *pgxpool.Pool, rdb *redis.Client) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := extractBearer(r)
			if raw == "" {
				httpx.WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED", "Bearer token atau API key diperlukan.")
				return
			}

			if strings.HasPrefix(raw, "kp_live_") {
				keyHash := HashAPIKey(raw)
				var userID, email, role, userStatus, keyID string
				err := pool.QueryRow(r.Context(), `
					SELECT k.id, u.id, u.email, u.role, u.status
					FROM api_keys k
					JOIN users u ON u.id = k.user_id
					WHERE k.key_hash = $1 AND k.status = 'active'
				`, keyHash).Scan(&keyID, &userID, &email, &role, &userStatus)
				if err != nil {
					httpx.WriteError(w, http.StatusUnauthorized, "INVALID_API_KEY", "API key tidak valid atau sudah dicabut.")
					return
				}
				if userStatus == "suspended" {
					httpx.WriteError(w, http.StatusForbidden, "ACCOUNT_SUSPENDED", "Akun pemilik API key sedang ditangguhkan.")
					return
				}
				_, _ = pool.Exec(r.Context(), `
					UPDATE api_keys SET total_requests = total_requests + 1, last_used_at = NOW() WHERE id = $1
				`, keyID)

				ctx := context.WithValue(r.Context(), claimsKey, &Claims{
					UserID:    userID,
					Email:     email,
					Role:      role,
					ViaAPIKey: true,
				})
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			RequireAuth(jwtSecret, pool, rdb)(next).ServeHTTP(w, r)
		})
	}
}

func extractBearer(r *http.Request) string {
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
		return strings.TrimSpace(authHeader[7:])
	}
	return ""
}
