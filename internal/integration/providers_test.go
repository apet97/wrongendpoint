package integration

import (
	"encoding/json"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestProviderCapturesMatchIndependentNodeSignatures(t *testing.T) {
	for _, provider := range []string{"slack", "twilio", "paddle", "square", "discord", "sendgrid"} {
		t.Run(provider, func(t *testing.T) {
			f := newFixture(t, testutil.Options{})
			e := f.c.Post("/endpoints", map[string]any{"name": provider, "verification": map[string]any{"provider": provider}, "reject_invalid": true}).Want(201)
			url := e.Str("url")
			target := url + "/signed%2Fpath?tag=two&tag=one"
			if provider == "square" {
				target = url
			}
			raw, err := exec.Command("node", filepath.Join("..", "..", "scripts", "signature-vectors.mjs"), "--stdout", target).Output()
			if err != nil {
				t.Fatal(err)
			}
			var vectors []struct {
				Provider, Key, URL, Body string
				Headers                  map[string]string
			}
			if err = json.Unmarshal(raw, &vectors); err != nil {
				t.Fatal(err)
			}
			for _, v := range vectors {
				if v.Provider != provider {
					continue
				}
				f.c.Post("/endpoints/"+e.Str("id")+"/secrets", map[string]string{"secret": v.Key}).Want(201)
				status, id := send(t, v.URL, v.Body, v.Headers)
				if status != 200 {
					t.Fatalf("genuine request returned %d", status)
				}
				if res := f.c.Post("/events/"+id+"/verify", map[string]any{}).Want(200).Str("status"); res != "valid" {
					t.Fatal("stored request did not reverify:", res)
				}
				bad, _ := send(t, v.URL, v.Body+"changed", v.Headers)
				if bad == 200 {
					t.Fatal("changed body accepted")
				}
			}
		})
	}
}
