// Package config reads NX Mesh's configuration from the environment, the
// way the install passes it: the answers to the manifest's options as
// NX_OPT_<KEY>, beside NX_DATA_DIR and NX_MANIFEST_FILE.
package config

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/nx-panel/addon-kit/addon"
	"github.com/nx-panel/addon-kit/web"
)

// DefaultSTUNPort is the STUN responder's port when the install does not
// change it: the port STUN is registered at.
const DefaultSTUNPort = 3478

// Config is what NX Mesh starts with.
type Config struct {
	Port     string
	DataDir  string
	BasePath string
	// PublicURL is the address the nodes and the admins reach NX Mesh at:
	// the control URL the panel's endpoint carries. It is a root; the
	// admin is under BasePath beneath it.
	PublicURL string
	// HTTPS is how NX Mesh serves that address itself (web.HTTPSModes).
	HTTPS         string
	HTTPListen    string
	ACMEDirectory string
	ACMEInsecure  bool
	// STUNPort is the STUN responder's UDP port; 0 turns it off, and a
	// node whose public address is not on its interface then has no way to
	// learn it.
	STUNPort int
	// AdminUsername and AdminPassword make the first admin when there is
	// none.
	AdminUsername string
	AdminPassword string
	ManifestFile  string
	// TrustedProxies are the reverse proxies in front of NX Mesh whose
	// X-Forwarded-For is believed; empty trusts none.
	TrustedProxies string
	// Listen is the address the port and the STUN responder are bound on;
	// empty is every interface.
	Listen string
	// LogLevel is Headscale's log level (debug, info, warn, error).
	LogLevel string
}

// Load reads the environment.
func Load() (Config, error) {
	c := Config{
		Port:           option("port", "8098"),
		BasePath:       addon.Option("base_path"),
		PublicURL:      strings.TrimRight(strings.TrimSpace(addon.Option("public_url")), "/"),
		HTTPS:          strings.ToLower(option("https", web.HTTPSOff)),
		HTTPListen:     env("NX_HTTP_LISTEN", ":80"),
		ACMEDirectory:  os.Getenv("NX_ACME_DIRECTORY"),
		ACMEInsecure:   os.Getenv("NX_ACME_INSECURE") == "1",
		DataDir:        env("NX_DATA_DIR", "data"),
		AdminUsername:  option("admin_username", "admin"),
		AdminPassword:  addon.Option("admin_password"),
		ManifestFile:   os.Getenv("NX_MANIFEST_FILE"),
		TrustedProxies: strings.TrimSpace(addon.Option("trusted_proxies")),
		Listen:         strings.Trim(strings.TrimSpace(addon.Option("listen")), "[]"),
		LogLevel:       strings.ToLower(env("NX_MESH_LOG_LEVEL", "warn")),
	}
	stun, err := strconv.Atoi(option("stun_port", strconv.Itoa(DefaultSTUNPort)))
	if err != nil || stun < 0 || stun > 65535 {
		return c, fmt.Errorf("stun_port must be a port, or 0 for none: %q", addon.Option("stun_port"))
	}
	c.STUNPort = stun
	if !slices.Contains(web.HTTPSModes, c.HTTPS) {
		return c, fmt.Errorf("https must be one of %s", strings.Join(web.HTTPSModes, ", "))
	}
	base, err := web.BasePath(c.BasePath)
	if err != nil {
		return c, fmt.Errorf("base_path: %w", err)
	}
	if err := web.CheckBase(base, PublicPaths...); err != nil {
		return c, fmt.Errorf("base_path: %w", err)
	}
	c.BasePath = base
	if c.Listen != "" {
		if _, err := netip.ParseAddr(c.Listen); err != nil {
			return c, fmt.Errorf("listen must be an IP address of this server, such as 127.0.0.1, or empty for every interface: %q", c.Listen)
		}
	}
	if c.PublicURL == "" {
		return c, fmt.Errorf("public_url is required: the address the nodes reach NX Mesh at, such as https://mesh.example.com:8098")
	}
	if web.HostOf(c.PublicURL) == "" {
		return c, fmt.Errorf("public_url must be an http(s) URL: %q", c.PublicURL)
	}
	return c, nil
}

// PublicPaths are the paths Headscale answers at the root, outside the
// admin's base path: the ones a Tailscale client asks for.
var PublicPaths = []string{"/key", "/ts2021", "/register/", "/auth/", "/machine/", "/robots.txt"}

// Addr is where the port listens.
func (c Config) Addr() string { return net.JoinHostPort(c.Listen, c.Port) }

// STUN is the STUN responder's public host:port and where it listens, both
// empty when it is off. The public host is the public address's.
func (c Config) STUN() (public, listen string) {
	if c.STUNPort == 0 {
		return "", ""
	}
	port := strconv.Itoa(c.STUNPort)
	return net.JoinHostPort(web.HostOf(c.PublicURL), port), net.JoinHostPort(c.Listen, port)
}

func option(key, def string) string {
	if v := strings.TrimSpace(addon.Option(key)); v != "" {
		return v
	}
	return def
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
