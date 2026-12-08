package config

import (
	"net/netip"
	"net/url"
	"strings"

	"github.com/apet97/wrongendpoint/internal/ids"
)

const SelfReturnPath = "/internal/return/"

func insecureReturnOrigin(u *url.URL) bool {
	ip, _ := netip.ParseAddr(u.Hostname())
	return u.Scheme == "http" && !ip.IsLoopback()
}

func (c *Config) SelfReturnEndpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !c.SelfReturnHost(u.Host, u.Scheme) || u.User != nil || u.ForceQuery || u.RawQuery != "" ||
		u.Fragment != "" || u.RawPath != "" {
		return ""
	}
	id, ok := strings.CutPrefix(u.Path, SelfReturnPath)
	if !ok || !ids.Valid(id) {
		return ""
	}
	return id
}

func (c *Config) SelfReturnHost(host, scheme string) bool {
	if c.Demo {
		return false
	}
	for _, origin := range c.SelfReturnOrigins {
		if (scheme == "" || scheme == origin.Scheme) && MatchesAuthority(origin, host) {
			return true
		}
	}
	return false
}
