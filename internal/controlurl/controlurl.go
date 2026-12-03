// Package controlurl is the one rule for the control server's address —
// the install's public_url, which becomes the panel endpoint's control URL —
// shared by the configuration, which refuses a bad one before anything
// starts, and the mesh, which refuses one handed to it directly.
package controlurl

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Check takes an absolute http(s) URL with a host, an optional numeric
// port, and no path, query, fragment or credentials: the nodes ask for
// /key and /ts2021 at its root, and it is written into every node's
// configuration as it is.
func Check(raw string) error {
	if raw == "" {
		return errors.New("no public address")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("the public address %q: %w", raw, err)
	}
	switch {
	case u.Scheme != "https" && u.Scheme != "http":
		return fmt.Errorf("the public address %q is not an http(s) URL", raw)
	case u.Hostname() == "":
		return fmt.Errorf("the public address %q names no host", raw)
	case u.User != nil:
		return fmt.Errorf("the public address %q carries credentials", raw)
	case (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || u.Opaque != "":
		return fmt.Errorf("the public address %q has a path; the nodes reach Headscale at the root", raw)
	}
	if strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("the public address %q names no valid port", raw)
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("the public address %q names no valid port", raw)
		}
	}
	return nil
}
