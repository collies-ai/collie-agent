// Package site says which site an address belongs to: the part of a test account's address that decides where poimo-agent
// types the account. Two addresses are of one site when one owner has both: app.example.com and login.example.com are,
// a.vercel.app and b.vercel.app are not.
package site

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

// Site is one site, in one form only, so two are compared with ==:
//
//   - the root domain of a name (example.com), by the public suffix list with its private section;
//   - the name itself when it has no root domain: its ending is not in the list, or it is an ending itself;
//   - the exact host and port of localhost and of an IP address.
type Site string

var (
	errAddress = errors.New("it is not an http or https address")
	// ErrNotSecure is a page that came over plain http from another machine: anyone on the way can change it.
	ErrNotSecure = errors.New("the page is not https")
)

// OfPage is the site of a page the browser has open, whose address the browser itself gave.
func OfPage(address string) (Site, error) {
	s, secure, err := of(address)
	if err == nil && !secure {
		return "", ErrNotSecure
	}
	return s, err
}

// Of is the site a person means with a whole address or only a host[:port]. An http one is taken too: what counts is the
// page the account is typed in (OfPage).
func Of(address string) (Site, error) {
	if !strings.Contains(address, "://") {
		scheme := "https://"
		if u, err := url.Parse("http://" + address); err == nil && local(hostname(u)) {
			scheme = "http://"
		}
		address = scheme + address
	}
	s, _, err := of(address)
	return s, err
}

// Host is an address's exact host, with its port when it is not the usual one, in one form only. Two hosts of one site can
// be two apps (staging and production).
func Host(address string) (string, error) {
	s, err := Of(address)
	if err != nil {
		return "", err
	}
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}
	u, err := url.Parse(address)
	if err != nil {
		return "", errAddress
	}
	host := hostname(u)
	if _, err := netip.ParseAddr(host); err == nil || local(host) {
		return string(s), nil // it has the port
	}
	if port := u.Port(); port != "" && port != map[string]string{"http": "80", "https": "443"}[u.Scheme] {
		return host + ":" + port, nil
	}
	return host, nil
}

// Secure says whether an account is typed in pages of this address: they are https, or of this machine.
func Secure(address string) bool {
	_, secure, err := of(address)
	return err == nil && secure
}

func of(address string) (s Site, secure bool, err error) {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Opaque != "" {
		return "", false, errAddress // the parser's error quotes the address
	}
	host := hostname(u)
	if host == "" {
		return "", false, errAddress
	}
	here := local(host)
	secure = here || u.Scheme == "https"
	_, notIP := netip.ParseAddr(host)
	if !here && notIP != nil {
		return Site(root(host)), secure, nil
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return Site(net.JoinHostPort(host, port)), secure, nil
}

// hostname is an address's host as a browser has it: lowercase, in ASCII and with no final dot; "" when it is none.
func hostname(u *url.URL) string {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.WithZone("").String()
	}
	labels := strings.Split(host, ".")
	for i, l := range labels {
		if l = toASCII(l); l == "" {
			return ""
		}
		for _, c := range l {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return ""
			}
		}
		labels[i] = l
	}
	return strings.Join(labels, ".")
}

// local says whether the host is always this machine.
func local(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap().IsLoopback()
	}
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}

// root is a name's root domain, or the name itself when it has none.
func root(host string) string {
	suffix := current().suffix(host)
	if suffix == "" || suffix == host {
		return host
	}
	rest := strings.TrimSuffix(host, "."+suffix)
	return rest[strings.LastIndexByte(rest, '.')+1:] + "." + suffix
}
