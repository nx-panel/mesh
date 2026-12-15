package config

import (
	"strings"
	"testing"
)

// TestLoadRefusesWhatCannotRun: each refusal names the option.
func TestLoadRefusesWhatCannotRun(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"no public url", map[string]string{}, "public_url"},
		{"public url not http", map[string]string{"NX_OPT_PUBLIC_URL": "mesh.example"}, "public_url"},
		{"public url with a path", map[string]string{"NX_OPT_PUBLIC_URL": "https://m.example/mesh"}, "public_url"},
		{"port", map[string]string{"NX_OPT_PUBLIC_URL": "https://m.example", "NX_OPT_PORT": "80a"}, "port"},
		{"log level", map[string]string{"NX_OPT_PUBLIC_URL": "https://m.example", "NX_MESH_LOG_LEVEL": "warning"}, "NX_MESH_LOG_LEVEL"},
		{"stun port", map[string]string{"NX_OPT_PUBLIC_URL": "https://m.example", "NX_OPT_STUN_PORT": "70000"}, "stun_port"},
		{"https mode", map[string]string{"NX_OPT_PUBLIC_URL": "https://m.example", "NX_OPT_HTTPS": "sometimes"}, "https"},
		{"listen", map[string]string{"NX_OPT_PUBLIC_URL": "https://m.example", "NX_OPT_LISTEN": "eth0"}, "listen"},
		{"base path on a control path", map[string]string{"NX_OPT_PUBLIC_URL": "https://m.example", "NX_OPT_BASE_PATH": "key"}, "base_path"},
		{"base path on an admin page", map[string]string{"NX_OPT_PUBLIC_URL": "https://m.example", "NX_OPT_BASE_PATH": "login"}, "base_path"},
		{"base path on another admin page", map[string]string{"NX_OPT_PUBLIC_URL": "https://m.example", "NX_OPT_BASE_PATH": "Devices"}, "base_path"},
		{"base path on the admin's font", map[string]string{"NX_OPT_PUBLIC_URL": "https://m.example", "NX_OPT_BASE_PATH": "vazirmatn.woff2"}, "base_path"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v; want an error naming %s", err, c.want)
			}
		})
	}
}

// TestLoadDefaults: what an install that names only the public address
// runs with.
func TestLoadDefaults(t *testing.T) {
	t.Setenv("NX_OPT_PUBLIC_URL", "https://mesh.example:8098/")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.PublicURL != "https://mesh.example:8098" || c.Port != "8098" || c.HTTPS != "off" || c.STUNPort != DefaultSTUNPort {
		t.Fatalf("config %+v", c)
	}
	pub, listen := c.STUN()
	if pub != "mesh.example:3478" || listen != ":3478" {
		t.Fatalf("STUN %q %q", pub, listen)
	}
	t.Setenv("NX_OPT_STUN_PORT", "0")
	if c, _ := Load(); c.STUNPort != 0 {
		t.Fatal("stun_port 0 did not turn STUN off")
	} else if pub, _ := c.STUN(); pub != "" {
		t.Fatal("STUN off still names an address")
	}
}
