package main

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	adminCookieName = "livechat_admin"
	adminSessionTTL = 12 * time.Hour
	pbkdf2KeyLen    = 32
	minAdminPassLen = 8
)

var pbkdf2Iter = 210000

type adminAuth struct {
	mu            sync.Mutex
	passwordHash  string
	sessionSecret []byte
	envPassword   string
}

func newAdminAuth() (*adminAuth, error) {
	a, err := loadAdminFile()
	if err != nil {
		return nil, err
	}
	if a.SessionSecret == "" {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, err
		}
		a.SessionSecret = hex.EncodeToString(secret)
		if err := saveAdminFile(a); err != nil {
			return nil, err
		}
	}
	raw, err := hex.DecodeString(a.SessionSecret)
	if err != nil || len(raw) < 16 {
		return nil, fmt.Errorf("admin session secret is invalid")
	}
	return &adminAuth{
		passwordHash:  a.PasswordHash,
		sessionSecret: raw,
		envPassword:   env("LIVECHAT_ADMIN_PASSWORD", ""),
	}, nil
}

func (a *adminAuth) needsBootstrap() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.envPassword == "" && a.passwordHash == ""
}

func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iter, pbkdf2KeyLen)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2$sha256$%d$%s$%s", pbkdf2Iter,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

func verifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 5 || parts[0] != "pbkdf2" || parts[1] != "sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[2])
	if err != nil || iter < 1 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

func (a *adminAuth) bootstrap(password string) error {
	if len(password) < minAdminPassLen {
		return fmt.Errorf("password must be at least %d characters", minAdminPassLen)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.envPassword != "" || a.passwordHash != "" {
		return fmt.Errorf("admin password is already set")
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	file, err := loadAdminFile()
	if err != nil {
		return err
	}
	file.PasswordHash = hash
	if file.SessionSecret == "" {
		file.SessionSecret = hex.EncodeToString(a.sessionSecret)
	}
	if err := saveAdminFile(file); err != nil {
		return err
	}
	a.passwordHash = hash
	return nil
}

func (a *adminAuth) checkPassword(password string) bool {
	a.mu.Lock()
	envPass, hash := a.envPassword, a.passwordHash
	a.mu.Unlock()
	if envPass != "" {
		return hmac.Equal([]byte(password), []byte(envPass))
	}
	if hash == "" {
		return false
	}
	return verifyPassword(hash, password)
}

func (a *adminAuth) signSession(exp time.Time, nonce string) string {
	payload := strconv.FormatInt(exp.Unix(), 10) + "." + nonce
	mac := hmac.New(sha256.New, a.sessionSecret)
	mac.Write([]byte(payload))
	return "v1." + payload + "." + hex.EncodeToString(mac.Sum(nil))
}

func (a *adminAuth) validSession(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 4 || parts[0] != "v1" {
		return false
	}
	expUnix, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || time.Now().Unix() > expUnix {
		return false
	}
	want := a.signSession(time.Unix(expUnix, 0), parts[2])
	return hmac.Equal([]byte(token), []byte(want))
}

func (a *adminAuth) issueCookie(w http.ResponseWriter, r *http.Request) error {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	exp := time.Now().Add(adminSessionTTL)
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    a.signSession(exp, hex.EncodeToString(nonce)),
		Path:     "/admin",
		Expires:  exp,
		MaxAge:   int(adminSessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   requestIsHTTPS(r),
	})
	return nil
}

func (a *adminAuth) clearCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    "",
		Path:     "/admin",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   requestIsHTTPS(r),
	})
}

func (a *adminAuth) authenticated(r *http.Request) bool {
	c, err := r.Cookie(adminCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	return a.validSession(c.Value)
}

func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (a *adminAuth) require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.authenticated(r) {
			writeAdminJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}
