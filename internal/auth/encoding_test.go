package auth

import (
	"encoding/base64"
	"fmt"
	"golang.org/x/crypto/argon2"
	"testing"
)

func TestPasswordOnlyAcceptsFullLengthDigest(t *testing.T) {
	salt := []byte("0123456789abcdef")
	digest := argon2.IDKey([]byte("test passphrase"), salt, argonTime, argonMemory, argonThreads, 16)
	encoded := fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", argonMemory, argonTime, argonThreads, base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(digest))
	if VerifyPassword(encoded, "test passphrase") {
		t.Fatal("accepted a digest shorter than the password storage format")
	}
}
