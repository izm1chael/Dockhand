// Package endpoint normalizes Docker, Podman and rootless daemon endpoints
// into a single Endpoint value and provides small detection helpers for them.
// It has no dependencies outside the standard library and does not import the
// Docker SDK.
package endpoint

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// Endpoint schemes.
const (
	// SchemeUnix is the Unix domain socket scheme ("unix").
	SchemeUnix = "unix"
	// SchemeTCP is the plain TCP scheme ("tcp").
	SchemeTCP = "tcp"
	// SchemeNpipe is the Windows named pipe scheme ("npipe").
	SchemeNpipe = "npipe"
	// SchemeHTTP is the plain HTTP scheme ("http").
	SchemeHTTP = "http"
	// SchemeHTTPS is the TLS HTTP scheme ("https").
	SchemeHTTPS = "https"
	// SchemeSSH is the SSH scheme ("ssh").
	SchemeSSH = "ssh"
)

// defaultUnixSocket is used when no host configuration is present.
const defaultUnixSocket = "/var/run/docker.sock"

// Endpoint is a normalized daemon endpoint.
type Endpoint struct {
	// Scheme is one of SchemeUnix, SchemeTCP, SchemeNpipe, SchemeHTTP,
	// SchemeHTTPS or SchemeSSH.
	Scheme string
	// Address is the scheme-specific address: the socket path for unix,
	// the pipe path for npipe, host[:port] for tcp, http and https, and
	// [user@]host[:port] for ssh.
	Address string
	// IsLocal reports whether the endpoint refers to a daemon on this
	// machine. It is always true for unix and npipe, true for tcp, http
	// and https on a loopback address, and false for ssh.
	IsLocal bool
}

// Normalize parses and normalizes a daemon endpoint URL. It accepts
//
//	unix:///var/run/docker.sock
//	/var/run/docker.sock              (bare absolute path)
//	tcp://host:2375
//	http://host:2375
//	https://host:2376
//	ssh://user@host
//	npipe:////./pipe/docker_engine
//	unix:///run/user/1000/docker.sock
//	unix:///run/user/1000/podman/podman.sock
//
// For unix endpoints the authority part is treated as a leading path
// element, so unix://var/run/docker.sock means /var/run/docker.sock. Unix
// paths are cleaned. Scheme names are matched case-insensitively.
func Normalize(raw string) (Endpoint, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Endpoint{}, errors.New("endpoint: empty endpoint")
	}
	if !strings.Contains(s, "://") {
		if !strings.HasPrefix(s, "/") {
			return Endpoint{}, fmt.Errorf(
				"endpoint: %q: missing scheme (want unix://, tcp://, npipe://, http://, https:// or ssh://) or an absolute path",
				s,
			)
		}
		return Endpoint{Scheme: SchemeUnix, Address: path.Clean(s), IsLocal: true}, nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return Endpoint{}, fmt.Errorf("endpoint: %q: %w", s, err)
	}
	switch scheme := strings.ToLower(u.Scheme); scheme {
	case SchemeUnix:
		return normalizeUnix(s, u)
	case SchemeNpipe:
		return normalizeNpipe(s, u)
	case SchemeTCP, SchemeHTTP, SchemeHTTPS, SchemeSSH:
		return normalizeNetwork(s, scheme, u)
	default:
		return Endpoint{}, fmt.Errorf(
			"endpoint: %q: unsupported scheme %q (want unix, tcp, npipe, http, https or ssh)",
			s, u.Scheme,
		)
	}
}

// normalizeUnix handles unix:// endpoints.
func normalizeUnix(raw string, u *url.URL) (Endpoint, error) {
	if err := checkURLParts(raw, SchemeUnix, u); err != nil {
		return Endpoint{}, err
	}
	p := u.Path
	if u.Host != "" {
		// unix://var/run/docker.sock is a common shorthand for
		// /var/run/docker.sock.
		p = "/" + u.Host + p
	}
	if p == "" {
		return Endpoint{}, fmt.Errorf("endpoint: %q: unix endpoint requires a socket path", raw)
	}
	if !strings.HasPrefix(p, "/") {
		return Endpoint{}, fmt.Errorf("endpoint: %q: unix socket path %q must be absolute", raw, p)
	}
	return Endpoint{Scheme: SchemeUnix, Address: path.Clean(p), IsLocal: true}, nil
}

// normalizeNpipe handles npipe:// endpoints.
func normalizeNpipe(raw string, u *url.URL) (Endpoint, error) {
	if err := checkURLParts(raw, SchemeNpipe, u); err != nil {
		return Endpoint{}, err
	}
	p := u.Path
	if u.Host != "" {
		p = "//" + u.Host + p
	}
	if p == "" {
		return Endpoint{}, fmt.Errorf("endpoint: %q: npipe endpoint requires a pipe path", raw)
	}
	return Endpoint{Scheme: SchemeNpipe, Address: p, IsLocal: true}, nil
}

// normalizeNetwork handles tcp, http, https and ssh endpoints.
func normalizeNetwork(raw, scheme string, u *url.URL) (Endpoint, error) {
	if err := checkURLParts(raw, scheme, u); err != nil {
		return Endpoint{}, err
	}
	if u.Hostname() == "" {
		return Endpoint{}, fmt.Errorf("endpoint: %q: %s endpoint requires a host", raw, scheme)
	}
	if u.Path != "" && u.Path != "/" {
		return Endpoint{}, fmt.Errorf("endpoint: %q: %s endpoint must not have a path (got %q)", raw, scheme, u.Path)
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return Endpoint{}, fmt.Errorf("endpoint: %q: invalid port %q", raw, port)
		}
	}
	if scheme != SchemeSSH && u.User != nil {
		return Endpoint{}, fmt.Errorf("endpoint: %q: %s endpoint must not include user info", raw, scheme)
	}
	address := u.Host
	if scheme == SchemeSSH && u.User != nil {
		if name := u.User.Username(); name != "" {
			address = name + "@" + address
		}
	}
	e := Endpoint{Scheme: scheme, Address: address}
	switch scheme {
	case SchemeTCP, SchemeHTTP, SchemeHTTPS:
		e.IsLocal = isLoopback(u.Hostname())
	}
	return e, nil
}

// checkURLParts rejects URL components that Endpoint cannot represent.
func checkURLParts(raw, scheme string, u *url.URL) error {
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("endpoint: %q: %s endpoint must not have a query or fragment", raw, scheme)
	}
	return nil
}

// isLoopback reports whether host names the local machine.
func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// IsPodman reports whether e addresses Podman. It inspects the socket path of
// unix endpoints, case-insensitively; endpoints with other schemes report
// false.
func IsPodman(e Endpoint) bool {
	if e.Scheme != SchemeUnix {
		return false
	}
	return strings.Contains(strings.ToLower(e.Address), "podman")
}

// IsRootless reports whether e is a rootless endpoint, that is, a unix socket
// under /run/user/<uid>/ (for example /run/user/1000/docker.sock or
// /run/user/1000/podman/podman.sock). Endpoints with other schemes report
// false.
func IsRootless(e Endpoint) bool {
	return e.Scheme == SchemeUnix && strings.Contains(e.Address, "/run/user/")
}

// SocketPath returns the filesystem path of a unix endpoint's socket, for
// example to bind-mount it into a container. It reports false for any other
// scheme.
func SocketPath(e Endpoint) (string, bool) {
	if e.Scheme != SchemeUnix {
		return "", false
	}
	return e.Address, true
}

// DefaultHost picks the daemon endpoint to use when none is configured. It
// consults env in this order:
//
//  1. DOCKER_HOST, if set and accepted by Normalize;
//  2. PODMAN_HOST, if set and accepted by Normalize;
//  3. $XDG_RUNTIME_DIR/podman/podman.sock, if that socket exists;
//  4. $XDG_RUNTIME_DIR/docker.sock, if that socket exists;
//  5. unix:///var/run/docker.sock.
//
// Invalid DOCKER_HOST or PODMAN_HOST values are ignored rather than returned,
// because DefaultHost has no error result.
func DefaultHost(env map[string]string) Endpoint {
	for _, key := range []string{"DOCKER_HOST", "PODMAN_HOST"} {
		if v := env[key]; v != "" {
			if e, err := Normalize(v); err == nil {
				return e
			}
		}
	}
	if dir := env["XDG_RUNTIME_DIR"]; dir != "" {
		for _, rel := range []string{"podman/podman.sock", "docker.sock"} {
			p := filepath.Join(dir, filepath.FromSlash(rel))
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return Endpoint{Scheme: SchemeUnix, Address: p, IsLocal: true}
			}
		}
	}
	return Endpoint{Scheme: SchemeUnix, Address: defaultUnixSocket, IsLocal: true}
}
