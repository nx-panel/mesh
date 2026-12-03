package controlurl

import "testing"

func TestTheControlURLMustBeARoot(t *testing.T) {
	for _, bad := range []string{"", "mesh.example", "https://mesh.example/admin", "ftp://x", "https://:8098", "https://user:pass@mesh.example", "https://mesh.example:notaport", "https://mesh.example:0", "https://mesh.example/?x=1", "https://mesh.example#top", "https://mesh.example?", "https://mesh.example#", "https://mesh.example:"} {
		if err := Check(bad); err == nil {
			t.Errorf("%q taken", bad)
		}
	}
	for _, good := range []string{"https://mesh.example", "https://mesh.example/", "http://10.0.0.1:8443"} {
		if err := Check(good); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
}
