package auth

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/binary"
	"fmt"
	"time"
)

func totp(secret []byte, step int64) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	mac := hmac.New(sha1.New, secret)
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	offset := int(sum[len(sum)-1] & 15)
	value := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", value%1_000_000)
}

func VerifyTOTP(secret []byte, code string, now time.Time, lastStep int64) (int64, bool) {
	if len(code) != 6 || len(secret) < 20 {
		return 0, false
	}
	current := now.Unix() / 30
	matched := int64(-1)
	for _, step := range []int64{current - 1, current, current + 1} {
		equal := subtle.ConstantTimeCompare([]byte(totp(secret, step)), []byte(code))
		if equal == 1 && step > lastStep && step >= 0 {
			matched = step
		}
	}
	return matched, matched >= 0
}
