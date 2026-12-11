package config

import (
	"errors"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
)

const maxPublicURLBytes = 2 << 10

// PublicOrigin returns the HTTP Origin serialization used by browsers. Reject
// legacy numeric IPv4 spellings which the WHATWG parser interprets as aliases.
func (s ServerConfig) PublicOrigin() (string, error) {
	invalid := errors.New("validate config: server.public_url must be an HTTP(S) origin with a valid host and port")
	if len(s.PublicURL) > maxPublicURLBytes {
		return "", invalid
	}
	u, err := url.ParseRequestURI(s.PublicURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(s.PublicURL, "#") || (u.EscapedPath() != "" && u.EscapedPath() != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return "", invalid
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" || ip.Is4In6() || (strings.HasPrefix(u.Host, "[") && !ip.Is6()) {
			return "", invalid
		}
		host = ip.String()
		if ip.Is6() {
			host = "[" + host + "]"
		}
	} else {
		if strings.HasPrefix(u.Host, "[") {
			return "", invalid
		}
		host, err = idna.Lookup.ToASCII(host)
		if err != nil {
			return "", invalid
		}
		host = strings.ToLower(host)
		labels := strings.Split(strings.TrimSuffix(host, "."), ".")
		for _, label := range labels {
			if label == "" || len(label) > 63 {
				return "", invalid
			}
		}
		last := labels[len(labels)-1]
		if strings.Trim(last, "0123456789") == "" || strings.HasPrefix(last, "0x") && strings.Trim(last[2:], "0123456789abcdef") == "" {
			return "", invalid
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return "", invalid
		}
		if !(n == 80 && u.Scheme == "http" || n == 443 && u.Scheme == "https") {
			host += ":" + strconv.FormatUint(n, 10)
		}
	}
	return u.Scheme + "://" + host, nil
}
