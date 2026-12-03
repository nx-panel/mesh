package web

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nx-panel/addon-kit/addon"

	"github.com/nx-panel/mesh/internal/config"
	"github.com/nx-panel/mesh/internal/mesh"
	"github.com/nx-panel/mesh/internal/panelsync"
	"github.com/nx-panel/mesh/internal/store"
)

func TestEveryLanguageHasEveryWord(t *testing.T) {
	for lang, ws := range words {
		for key := range words["en"] {
			if ws[key] == "" {
				t.Errorf("%s is missing %q", lang, key)
			}
		}
		for key := range ws {
			if _, ok := words["en"][key]; !ok {
				t.Errorf("%s has %q, which English has not", lang, key)
			}
		}
	}
}

// server is the whole HTTP side over a fresh data directory, under base.
func server(t *testing.T, base string) (*httptest.Server, *http.Client) {
	t.Helper()
	dir := t.TempDir()
	srv := httptest.NewUnstartedServer(nil)
	public := "http://" + srv.Listener.Addr().String()
	gdb, err := store.Open(filepath.Join(dir, "mesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureFirst(gdb, "admin", "a-long-password"); err != nil {
		t.Fatal(err)
	}
	m, err := mesh.Open(mesh.Options{Dir: filepath.Join(dir, "headscale"), ServerURL: public})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../nx-addon.json")
	if err != nil {
		t.Fatal(err)
	}
	a, err := addon.New(addon.Config{Manifest: raw, DataDir: dir, ClaimCode: "TEST-CLAIM"})
	if err != nil {
		t.Fatal(err)
	}
	ps := &panelsync.Sync{DB: gdb, Mesh: m, ControlURL: public, Panel: func() panelsync.Panel { return nil }}
	app := &Server{DB: gdb, Addon: a, Mesh: m, Sync: ps, Cfg: config.Config{PublicURL: public, BasePath: base, HTTPS: "off", DataDir: dir}, Version: "test"}
	srv.Config.Handler = app.Handler()
	srv.Start()
	t.Cleanup(func() {
		srv.Close()
		_ = m.Close()
	})
	jar, _ := cookiejar.New(nil)
	return srv, &http.Client{Jar: jar}
}

func get(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// TestControlPathsAtTheRootAdminUnderBase: a Tailscale client's /key is
// answered at the root; the admin lives under the base and only there.
func TestControlPathsAtTheRootAdminUnderBase(t *testing.T) {
	srv, c := server(t, "/secret-admin")
	if code, body := get(t, c, srv.URL+"/key?v=120"); code != http.StatusOK || !strings.Contains(body, "publicKey") {
		t.Fatalf("/key: %d %q", code, body)
	}
	if code, _ := get(t, c, srv.URL+"/"); code != http.StatusNotFound {
		t.Fatalf("the root answered %d; it must give the admin away to nobody", code)
	}
	if code, body := get(t, c, srv.URL+"/secret-admin/"); code != http.StatusOK || !strings.Contains(body, `name="password"`) {
		t.Fatalf("the admin without a session: %d, want the sign-in page", code)
	}
	if code, _ := get(t, c, srv.URL+"/secret-admin/.well-known/nx-addon.json"); code != http.StatusOK {
		t.Fatalf("the manifest under the base: %d", code)
	}
}

// TestSignInAndPages: the admin signs in, and every page renders in every
// language.
func TestSignInAndPages(t *testing.T) {
	srv, c := server(t, "")
	resp, err := c.PostForm(srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"wrong-password"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !strings.Contains(resp.Request.URL.RawQuery, "err=login") {
		t.Fatalf("a wrong password landed on %s", resp.Request.URL)
	}
	resp, err = c.PostForm(srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"a-long-password"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for _, lang := range []string{"en", "fa", "ru", "zh"} {
		if code, _ := get(t, c, srv.URL+"/lang/"+lang); code != http.StatusOK {
			t.Fatalf("lang %s: %d", lang, code)
		}
		for _, page := range []string{"/", "/devices", "/policy", "/account"} {
			code, body := get(t, c, srv.URL+page)
			if code != http.StatusOK || !strings.Contains(body, `lang="`+lang+`"`) {
				t.Fatalf("%s in %s: %d", page, lang, code)
			}
			if strings.Contains(body, "<no value>") || strings.Contains(body, "%!") {
				t.Fatalf("%s in %s renders a missing value or a bad format verb", page, lang)
			}
		}
	}
	_, body := get(t, c, srv.URL+"/")
	if !strings.Contains(body, "TEST-CLAIM") {
		t.Fatal("the overview does not give the claim code before registration")
	}
	if !strings.Contains(body, "hskey-auth-") {
		t.Fatal("the overview does not hold the fleet key")
	}
}

// TestNewKeyNeedsTheBox: the new key is made only with the confirmation
// ticked.
func TestNewKeyNeedsTheBox(t *testing.T) {
	srv, c := server(t, "")
	resp, _ := c.PostForm(srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"a-long-password"}})
	resp.Body.Close()
	_, before := get(t, c, srv.URL+"/")
	resp, err := c.PostForm(srv.URL+"/key/new", url.Values{})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !strings.Contains(resp.Request.URL.RawQuery, "err=confirm") {
		t.Fatalf("an unconfirmed new key landed on %s", resp.Request.URL)
	}
	_, same := get(t, c, srv.URL+"/")
	if keyIn(same) != keyIn(before) {
		t.Fatal("the key changed without the box ticked")
	}
	resp, _ = c.PostForm(srv.URL+"/key/new", url.Values{"confirm": {"yes"}})
	resp.Body.Close()
	_, after := get(t, c, srv.URL+"/")
	if keyIn(after) == keyIn(before) || keyIn(after) == "" {
		t.Fatal("the confirmed new key did not change the key")
	}
}

func keyIn(page string) string {
	i := strings.Index(page, "hskey-auth-")
	if i < 0 {
		return ""
	}
	j := strings.IndexByte(page[i:], '<')
	return page[i : i+j]
}

func TestAnyPublic(t *testing.T) {
	cases := map[string]bool{
		"203.0.113.9:41641":         true,
		"10.0.0.4:41641":            false,
		"192.168.1.2:41641":         false,
		"100.70.1.1:41641":          false,
		"[2001:db8::1]:41641":       true,
		"[fd7a:115c:a1e0::1]:41641": false,
		"127.0.0.1:41641":           false,
	}
	for ep, want := range cases {
		if got := anyPublic([]string{ep}); got != want {
			t.Errorf("%s: %v, want %v", ep, got, want)
		}
	}
}

// TestTheEndpointLineFormats: the one line that takes a number renders it
// as one in every language, not as a Go format error.
func TestTheEndpointLineFormats(t *testing.T) {
	for lang := range words {
		got := funcs["tf"].(func(string, string, ...any) string)(lang, "endpoint.tag", "nx-mesh", "28")
		if strings.Contains(got, "%!") || !strings.Contains(got, "28") || !strings.Contains(got, "nx-mesh") {
			t.Errorf("%s: %q", lang, got)
		}
	}
}
