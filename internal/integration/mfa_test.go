package integration

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"testing"
	"time"
)

func fixtureCode(t *testing.T, secret string, step int64) string {
	t.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	m := hmac.New(sha1.New, key)
	if err = binary.Write(m, binary.BigEndian, uint64(step)); err != nil {
		t.Fatal(err)
	}
	d := m.Sum(nil)
	i := d[19] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(d[i:i+4])&0x7fffffff)%1000000)
}
func enrollFixture(t *testing.T, c *testutil.Client) (string, []any) {
	t.Helper()
	enroll := c.Post("/me/mfa/enroll", nil).Want(200)
	secret := enroll.Str("secret")
	png, e := base64.StdEncoding.DecodeString(enroll.Str("qr_png_base64"))
	if e != nil || !bytes.HasPrefix(png, []byte("\x89PNG")) {
		t.Fatal("not a PNG QR code")
	}
	r := c.Post("/me/mfa/confirm", map[string]string{"code": fixtureCode(t, secret, time.Now().Unix()/30)}).Want(200)
	codes := r.Map()["recovery_codes"].([]any)
	if len(codes) != 10 {
		t.Fatal("expected ten recovery codes")
	}
	return secret, codes
}
func TestMFAEnrollmentChallengeAndWorkspacePolicy(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	member := invite(t, f.env, f.c, "mfa-member@example.org", "member")
	token := member.Post("/tokens", map[string]any{"name": "automation", "scopes": []string{"events:read"}}).Want(201).Str("secret")
	f.c.Patch("/workspace", map[string]any{"require_mfa": true}).Want(403)
	other := f.env.NewClient()
	pw := map[string]string{"email": "owner@example.com", "password": "correct horse battery"}
	other.Post("/auth/login", pw).Want(200)
	secret, codes := enrollFixture(t, f.c)
	other.Get("/auth/me").Want(401)
	f.c.Patch("/workspace", map[string]any{"require_mfa": true}).Want(200)
	if member.Get("/workspace").Want(403).Str("code") != "mfa_required" {
		t.Fatal("wrong workspace gate")
	}
	member.WithToken(token).Get("/events").Want(200)
	var cipher, hashed []byte
	ctx := context.Background()
	if e := f.env.App.Pool.QueryRow(ctx, `select m.secret,r.code_hash from user_mfa m join mfa_recovery_codes r using(user_id) limit 1`).Scan(&cipher, &hashed); e != nil || len(hashed) != 32 || bytes.Contains(cipher, []byte(secret)) {
		t.Fatal("unexpected factor storage", e)
	}
	challenge := other.Post("/auth/login", pw).Want(401).Str("challenge")
	other.Get("/auth/me").Want(401)
	body := map[string]any{"challenge": challenge, "code": fixtureCode(t, secret, time.Now().Unix()/30+1)}
	other.Post("/auth/mfa/complete", body).Want(200)
	other.Post("/auth/mfa/complete", body).Want(401)
	other.Post("/auth/logout", nil).Want(204)
	challenge = other.Post("/auth/login", pw).Want(401).Str("challenge")
	body["challenge"] = challenge
	other.Post("/auth/mfa/complete", body).Want(401)
	body["code"] = codes[0]
	other.Post("/auth/mfa/complete", body).Want(200)
	other.Post("/auth/logout", nil).Want(204)
	body["challenge"] = other.Post("/auth/login", pw).Want(401).Str("challenge")
	other.Post("/auth/mfa/complete", body).Want(401)
	for range 4 {
		body["code"] = "invalid"
		other.Post("/auth/mfa/complete", body).Want(401)
	}
	body["code"] = codes[1]
	other.Post("/auth/mfa/complete", body).Want(429)
	_, _ = enrollFixture(t, member)
	member.Get("/workspace").Want(200)
	mid := member.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	f.c.Post("/workspace/members/"+mid+"/reset-mfa", nil).Want(204)
	member.Get("/auth/me").Want(401)
	var n int
	if e := f.env.App.Pool.QueryRow(ctx, `select count(*) from audit_log where action='member.mfa_reset' and target_id=$1`, mid).Scan(&n); e != nil || n != 1 {
		t.Fatal("missing audit", e)
	}
	member.WithToken(token).Get("/events").Want(200)
}
