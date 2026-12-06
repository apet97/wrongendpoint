package netutil

import (
	"errors"
	"net/netip"
	"strings"
)

func NormalizeCIDRs(input []string) ([]string, error) {
	if len(input) > 128 {
		return nil, errors.New("use at most 128 CIDR ranges")
	}
	out := make([]string, 0, len(input))
	seen := map[string]bool{}
	for _, text := range input {
		p, err := netip.ParsePrefix(strings.TrimSpace(text))
		if err != nil {
			return nil, errors.New("each range must be an IPv4 or IPv6 CIDR prefix")
		}
		if p.Addr().Is4In6() {
			if p.Bits() < 96 {
				return nil, errors.New("mapped IPv4 ranges must have a prefix of at least 96 bits")
			}
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		v := p.Masked().String()
		if !seen[v] {
			out = append(out, v)
			seen[v] = true
		}
	}
	return out, nil
}
func IPAllowed(prefixes []string, ip string) bool {
	if len(prefixes) == 0 {
		return true
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	addr = addr.WithZone("").Unmap()
	for _, s := range prefixes {
		p, err := netip.ParsePrefix(s)
		if err == nil && p.Contains(addr) {
			return true
		}
	}
	return false
}
