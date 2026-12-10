package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

const (
	argonTime    = 2
	argonMemory  = 19 * 1024
	argonThreads = 1
	argonKeyLen  = 32
	argonSaltLen = 16
)

var hashSlots = make(chan struct{}, 4)

func ValidatePassword(pw string) error {
	n := utf8.RuneCountInString(pw)
	if n < 10 {
		return errors.New("the password must have at least 10 characters")
	}
	if len(pw) > 256 {
		return errors.New("the password must have at most 256 bytes")
	}
	return nil
}

func HashPassword(pw string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	hashSlots <- struct{}{}
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	<-hashSlots
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

var dummyHash, _ = HashPassword("wrongendpoint-dummy-password")

func VerifyPassword(encoded, pw string) bool {
	real := encoded != ""
	if !real {
		encoded = dummyHash
	}
	memory, time, threads, salt, want, valid := parsePasswordVerifier(encoded)
	if !valid {
		return false
	}
	hashSlots <- struct{}{}
	got := argon2.IDKey([]byte(pw), salt, time, memory, threads, argonKeyLen)
	<-hashSlots
	return subtle.ConstantTimeCompare(got, want) == 1 && real
}

func parsePasswordVerifier(encoded string) (memory, time uint32, threads uint8, salt, want []byte, valid bool) {
	if len(encoded) > 256 {
		return 0, 0, 0, nil, nil, false
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return 0, 0, 0, nil, nil, false
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return 0, 0, 0, nil, nil, false
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &time, &threads); err != nil {
		return 0, 0, 0, nil, nil, false
	}
	if memory < 8*uint32(threads) || memory > 1<<20 || time == 0 || time > 10 || threads == 0 || threads > 8 {
		return 0, 0, 0, nil, nil, false
	}
	var err error
	salt, err = base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) != argonSaltLen {
		return 0, 0, 0, nil, nil, false
	}
	want, err = base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(want) != argonKeyLen {
		return 0, 0, 0, nil, nil, false
	}
	return memory, time, threads, salt, want, true
}

// IsRecoveryPasswordVerifier accepts only the current password parameters
// for a replacement supplied by the signed recovery operator.
func IsRecoveryPasswordVerifier(encoded string) bool {
	memory, time, threads, _, _, valid := parsePasswordVerifier(encoded)
	return valid && memory == argonMemory && time == argonTime && threads == argonThreads
}
