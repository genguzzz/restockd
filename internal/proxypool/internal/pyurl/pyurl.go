// Package pyurl reproduces the parts of Python's urllib.parse.urlsplit the service relies on
// (scheme, netloc, hostname, port, path, query), so URL validation accepts and rejects exactly
// what the Python code does. Go's net/url is stricter and would diverge on odd inputs.
package pyurl

import (
	"errors"
	"strconv"
	"strings"
)

// Parts is a split URL.
type Parts struct {
	Scheme   string // lowercased
	Netloc   string
	Path     string
	Query    string
	Fragment string
}

// ErrPort mirrors the ValueError Python raises from .port.
var ErrPort = errors.New("port could not be cast to integer value or out of range")

func validScheme(s string) bool {
	if s == "" {
		return false
	}
	for i, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

// Split behaves like urllib.parse.urlsplit (after stripping leading C0/space and removing tab/CR/LF).
func Split(raw string) Parts {
	url := strings.TrimLeft(raw, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\t\n\x0b\x0c\r\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f ")
	url = strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(url)
	var p Parts
	if i := strings.Index(url, ":"); i > 0 && validScheme(url[:i]) {
		p.Scheme = strings.ToLower(url[:i])
		url = url[i+1:]
	}
	if strings.HasPrefix(url, "//") {
		rest := url[2:]
		end := len(rest)
		for _, c := range "/?#" {
			if j := strings.IndexRune(rest, c); j >= 0 && j < end {
				end = j
			}
		}
		p.Netloc = rest[:end]
		url = rest[end:]
	}
	if i := strings.Index(url, "#"); i >= 0 {
		p.Fragment = url[i+1:]
		url = url[:i]
	}
	if i := strings.Index(url, "?"); i >= 0 {
		p.Query = url[i+1:]
		url = url[:i]
	}
	p.Path = url
	return p
}

func (p Parts) hostinfo() (host, port string, hasPort bool) {
	netloc := p.Netloc
	if i := strings.LastIndex(netloc, "@"); i >= 0 {
		netloc = netloc[i+1:]
	}
	if strings.HasPrefix(netloc, "[") {
		j := strings.Index(netloc, "]")
		if j < 0 {
			return netloc[1:], "", false
		}
		host = netloc[1:j]
		rest := netloc[j+1:]
		if strings.HasPrefix(rest, ":") {
			return host, rest[1:], true
		}
		return host, "", false
	}
	if i := strings.Index(netloc, ":"); i >= 0 {
		return netloc[:i], netloc[i+1:], true
	}
	return netloc, "", false
}

// Hostname is the lowercased host without brackets, "" when absent (Python None).
func (p Parts) Hostname() string {
	h, _, _ := p.hostinfo()
	return strings.ToLower(h)
}

// Port returns (0, nil) when absent, an error when Python's .port would raise.
func (p Parts) Port() (int, error) {
	_, port, has := p.hostinfo()
	if !has || port == "" {
		return 0, nil
	}
	for _, c := range port {
		if c < '0' || c > '9' {
			return 0, ErrPort
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 {
		return 0, ErrPort
	}
	return n, nil
}

// Userinfo returns the part before the last '@' in netloc and whether it exists.
func (p Parts) Userinfo() (string, bool) {
	if i := strings.LastIndex(p.Netloc, "@"); i >= 0 {
		return p.Netloc[:i], true
	}
	return "", false
}

// Username / Password like Python's (raw, not unquoted).
func (p Parts) Username() (string, bool) {
	ui, ok := p.Userinfo()
	if !ok {
		return "", false
	}
	if i := strings.Index(ui, ":"); i >= 0 {
		return ui[:i], true
	}
	return ui, true
}

func (p Parts) Password() (string, bool) {
	ui, ok := p.Userinfo()
	if !ok {
		return "", false
	}
	if i := strings.Index(ui, ":"); i >= 0 {
		return ui[i+1:], true
	}
	return "", false
}
