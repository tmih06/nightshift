package v1

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"
)

const workerTokenVersion = "nsw1"

// WorkerToken mints the bearer token whose scope is parent. The server needs
// no per-lead token database: the token carries parent and proof that it was
// derived from the API's full token. The full token remains the secret input;
// the workers token never contains it.
func WorkerToken(parent, secret string) (string, error) {
	if parent == "" || len(parent) > maxParentName || !modelName.MatchString(parent) {
		return "", errors.New("parent must be at most 100 safe identifier characters")
	}
	if secret == "" {
		return "", errors.New("the full API token is required")
	}
	return workerTokenVersion + "." +
		base64.RawURLEncoding.EncodeToString([]byte(parent)) + "." +
		base64.RawURLEncoding.EncodeToString(workerTokenMAC(parent, secret)), nil
}

// ParseWorkerToken is the parent a workers token is bound to, or false when
// the token is not one secret mints.
func ParseWorkerToken(token, secret string) (string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != workerTokenVersion || secret == "" {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}
	parent := string(raw)
	if parent == "" || len(parent) > maxParentName || !modelName.MatchString(parent) {
		return "", false
	}
	got, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(got) != sha256.Size {
		return "", false
	}
	want := workerTokenMAC(parent, secret)
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return "", false
	}
	return parent, true
}

func workerTokenMAC(parent, secret string) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	// Writing to a hash never fails.
	_, _ = mac.Write([]byte("nightshift-workers-v1\x00" + parent))
	return mac.Sum(nil)
}
