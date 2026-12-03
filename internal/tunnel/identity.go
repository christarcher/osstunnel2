package tunnel

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

// GenerateUUID returns a cryptographically random RFC 4122 UUID v4. Each
// client/server pair needs its own UUID; reusing one also reuses its namespace.
func GenerateUUID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	h := hex.EncodeToString(raw[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

// KeyFromUUID validates UUID v4 and derives a 32-byte AES key from its binary
// representation. Upper/lower case does not change the key. Derivation does
// not increase a random UUID v4's 122 bits of entropy.
func KeyFromUUID(uuid string) ([]byte, error) {
	if len(uuid) != 36 || uuid[8] != '-' || uuid[13] != '-' || uuid[18] != '-' || uuid[23] != '-' {
		return nil, errors.New("uuid must be an RFC 4122 UUID v4: xxxxxxxx-xxxx-4xxx-[89ab]xxx-xxxxxxxxxxxx")
	}
	raw, err := hex.DecodeString(strings.ReplaceAll(uuid, "-", ""))
	if err != nil || len(raw) != 16 || raw[6]>>4 != 4 || raw[8]&0xc0 != 0x80 {
		return nil, errors.New("uuid must be an RFC 4122 UUID v4")
	}
	key := sha256.Sum256(append([]byte("osstunnel-v2/aes256/"), raw...))
	return key[:], nil
}

// Namespace is determined only by the derived key. It does not hide objects
// from a bucket that permits anonymous LIST.
func Namespace(key []byte) string {
	h := hmac.New(sha256.New, key)
	h.Write([]byte("osstunnel-v2/namespace"))
	return hex.EncodeToString(h.Sum(nil)[:16])
}
