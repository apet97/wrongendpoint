package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
)

var (
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
	regionName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	objectPart = regexp.MustCompile(`^[A-Za-z0-9_.~-]+$`)
	accessKey  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

func objectPath(key string) bool {
	for _, part := range strings.Split(key, "/") {
		if part == "." || part == ".." || !objectPart.MatchString(part) {
			return false
		}
	}
	return true
}

func S3() connectors.Driver {
	return connectors.Driver{
		ConnectorAction: connectors.Required(connectors.Action("s3.put", "S3 put object", "The S3-compatible endpoint acknowledged PUT for the approved key.",
			api.ConnectorField{Name: "object_key", Label: "Object key", Required: true, MinBytes: 1, MaxBytes: 1024},
			api.ConnectorField{Name: "data_base64", Label: "Object bytes (base64)", Required: true, MaxBytes: base64.StdEncoding.EncodedLen(connectors.MaxPayload)})),
		ValidateBinding: func(b connectors.Binding, p *outbound.Policy) bool {
			u, err := url.Parse(b.Target)
			return err == nil && connectors.HTTP(b, p) && (u.Path == "" || u.Path == "/") && u.RawPath == "" && !u.ForceQuery && u.RawQuery == "" &&
				bucketName.MatchString(b.Resource) && regionName.MatchString(b.Region) &&
				len(b.Qualifier) <= 512 && strings.HasSuffix(b.Qualifier, "/") && objectPath(strings.TrimSuffix(b.Qualifier, "/"))
		},
		CheckCredential: func(_ connectors.Binding, a *api.DestinationAuth, _ *outbound.Policy) bool {
			return connectors.Basic(a) && accessKey.MatchString(a.Username)
		},
		Prepare: func(b connectors.Binding, in api.ConnectorInput) (connectors.Send, error) {
			key := connectors.Text(in.ObjectKey)
			data, err := base64.StdEncoding.Strict().DecodeString(connectors.Text(in.DataBase64))
			if err != nil || len(data) > connectors.MaxPayload || !strings.HasPrefix(key, b.Qualifier) || !objectPath(key) {
				return nil, connectors.ErrInput
			}
			target := strings.TrimSuffix(b.Target, "/") + "/" + b.Resource + "/" + key
			return func(ctx context.Context, c *outbound.Client, a *api.DestinationAuth) connectors.Status {
				return connectors.SendHTTP(ctx, c, b, target, http.MethodPut, signedPut(target, b.Region, a, data, time.Now().UTC()), data)
			}, nil
		},
	}
}

func digest(b []byte) string {
	hash := sha256.Sum256(b)
	return hex.EncodeToString(hash[:])
}

func sign(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

// signedPut signs a path-style, single-part, unescaped object key. Its input
// alphabet is restricted to unreserved path segments by the action validator.
func signedPut(target, region string, a *api.DestinationAuth, data []byte, now time.Time) [][2]string {
	u, _ := url.Parse(target)
	day, stamp := now.Format("20060102"), now.Format("20060102T150405Z")
	content := digest(data)
	credentialScope := day + "/" + region + "/s3/aws4_request"
	const signed = "host;x-amz-content-sha256;x-amz-date"
	canonical := "PUT\n" + u.EscapedPath() + "\n\nhost:" + u.Host + "\nx-amz-content-sha256:" + content + "\nx-amz-date:" + stamp + "\n\n" + signed + "\n" + content
	stringToSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + credentialScope + "\n" + digest([]byte(canonical))
	key := sign(sign(sign(sign([]byte("AWS4"+a.Password), day), region), "s3"), "aws4_request")
	auth := "AWS4-HMAC-SHA256 Credential=" + a.Username + "/" + credentialScope + ", SignedHeaders=" + signed + ", Signature=" + hex.EncodeToString(sign(key, stringToSign))
	return [][2]string{{"Authorization", auth}, {"X-Amz-Content-Sha256", content}, {"X-Amz-Date", stamp}, {"Content-Type", "application/octet-stream"}}
}
