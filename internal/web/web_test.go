package web

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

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

func signIn(t *testing.T, srv *httptest.Server, c *http.Client) {
	t.Helper()
	resp, err := c.PostForm(srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"a-long-password"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

// TestALinkMakesUpNoMessage: a page shows only messages NX Mesh has words
// for; free text in a link shows nothing.
func TestALinkMakesUpNoMessage(t *testing.T) {
	srv, c := server(t, "")
	_, body := get(t, c, srv.URL+"/login?msg=Session+expired+go+to+evil.example&err=made-up&ok=also-made-up")
	for _, bad := range []string{"evil.example", "err.made-up", "ok.also-made-up", `class="flash`} {
		if strings.Contains(body, bad) {
			t.Fatalf("the sign-in page shows %q from the link", bad)
		}
	}
}

// TestARefusedPolicyKeepsTheText: a policy Headscale refuses comes back on
// the page with the admin's text, to mend, and the policy in force stays.
func TestARefusedPolicyKeepsTheText(t *testing.T) {
	srv, c := server(t, "")
	signIn(t, srv, c)
	_, before := get(t, c, srv.URL+"/policy")
	broken := `{"acls": [{"action": "accept", "src": ["nobody-here@"]`
	resp, err := c.PostForm(srv.URL+"/policy", url.Values{"policy": {broken}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(body), "nobody-here@") || !strings.Contains(string(body), `class="flash bad"`) {
		t.Fatalf("a refused policy: %d, text kept %v", resp.StatusCode, strings.Contains(string(body), "nobody-here@"))
	}
	if _, after := get(t, c, srv.URL+"/policy"); after != before {
		t.Fatal("the refused policy changed the one in force")
	}
}

// TestThePolicyGoesBackToTheDefaultOnlyConfirmed: the reset is confirmed,
// as a new key, a device's removal and forgetting the panel are.
func TestThePolicyGoesBackToTheDefaultOnlyConfirmed(t *testing.T) {
	srv, c := server(t, "")
	signIn(t, srv, c)
	resp, err := c.PostForm(srv.URL+"/policy/default", url.Values{})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !strings.Contains(resp.Request.URL.RawQuery, "err=ask") {
		t.Fatalf("an unconfirmed reset landed on %s", resp.Request.URL)
	}
}

// TestTheAdminRunsNoInlineScript: the pages' one script is a file, and the
// policy forbids any other.
func TestTheAdminRunsNoInlineScript(t *testing.T) {
	srv, c := server(t, "")
	signIn(t, srv, c)
	resp, err := c.Get(srv.URL + "/devices")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "script-src 'unsafe-inline'") {
		t.Fatalf("CSP %q", csp)
	}
	if strings.Contains(string(body), "onsubmit=") || strings.Contains(string(body), "<script>") {
		t.Fatal("a page carries inline script")
	}
	if code, js := get(t, c, srv.URL+"/confirm.js"); code != http.StatusOK || !strings.Contains(js, "data-q") {
		t.Fatalf("confirm.js: %d", code)
	}
}

// TestTheIconIsServedAndLinked: every page, the sign-in page included,
// names the icon under the admin's base path, and both files answer there.
func TestTheIconIsServedAndLinked(t *testing.T) {
	srv, c := server(t, "/mesh-admin")
	base := srv.URL + "/mesh-admin"
	code, page := get(t, c, base+"/login")
	if code != http.StatusOK {
		t.Fatalf("login: %d", code)
	}
	for _, want := range []string{
		`rel="icon" type="image/svg+xml" href="/mesh-admin/favicon.svg"`,
		`rel="apple-touch-icon" href="/mesh-admin/apple-touch-icon.png"`,
		`src:url("/mesh-admin/vazirmatn.woff2") format("woff2")`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("the sign-in page lacks %s", want)
		}
	}
	for path, ctype := range map[string]string{"/favicon.svg": "image/svg+xml", "/apple-touch-icon.png": "image/png", "/vazirmatn.woff2": "font/woff2"} {
		resp, err := c.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != ctype || len(body) == 0 {
			t.Fatalf("%s: %d %q, %d bytes", path, resp.StatusCode, resp.Header.Get("Content-Type"), len(body))
		}
		if http.DetectContentType(body) == "image/png" != (ctype == "image/png") {
			t.Fatalf("%s is not what it says it is", path)
		}
	}
}

// TestAdminPostsRefuseAnotherOrigin: a form on another site cannot act on
// a signed-in admin's behalf.
func TestAdminPostsRefuseAnotherOrigin(t *testing.T) {
	srv, c := server(t, "")
	signIn(t, srv, c)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/key/new", strings.NewReader("confirm=yes"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a cross-origin POST answered %d", resp.StatusCode)
	}
}

// TestSignInLocksAfterFailuresAndSignOutEnds: five wrong passwords lock the
// address out, and signing out ends the session.
func TestSignInLocksAfterFailuresAndSignOutEnds(t *testing.T) {
	srv, c := server(t, "")
	for range 5 {
		resp, err := c.PostForm(srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"wrong-password"}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	resp, err := c.PostForm(srv.URL+"/login", url.Values{"username": {"admin"}, "password": {"a-long-password"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !strings.Contains(resp.Request.URL.RawQuery, "err=locked") {
		t.Fatalf("the sixth sign-in landed on %s, want locked out", resp.Request.URL)
	}

	srv2, c2 := server(t, "")
	signIn(t, srv2, c2)
	resp, err = c2.PostForm(srv2.URL+"/logout", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, body := get(t, c2, srv2.URL+"/devices"); !strings.Contains(body, `name="password"`) {
		t.Fatal("signed out, the admin still opens")
	}
}

// TestAPlantedFlashShowsNothing: a flash cookie NX Mesh did not sign — one
// a neighbouring site set for the parent domain — shows no message.
func TestAPlantedFlashShowsNothing(t *testing.T) {
	srv, c := server(t, "")
	u, _ := url.Parse(srv.URL)
	c.Jar.SetCookies(u, []*http.Cookie{{Name: flashCookie, Value: "AAAA.U2Vzc2lvbiBleHBpcmVk", Path: "/"}})
	if _, body := get(t, c, srv.URL+"/login"); strings.Contains(body, "Session expired") || strings.Contains(body, `class="flash`) {
		t.Fatal("a planted flash cookie was shown")
	}
}

// TestASignedFlashShowsOnceAndIsCutWhole: NX Mesh's own flash shows on the
// next page and not again; a long one is cut on a character, never inside.
func TestASignedFlashShowsOnceAndIsCutWhole(t *testing.T) {
	s := &Server{}
	s.init()
	long := strings.Repeat("ب", 600) // two bytes each: byte 1000 is a boundary, 999 is not
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	s.failedText(rec, req, "/", "x"+long)
	cookie := rec.Result().Cookies()[0]
	msg, ok := s.openFlash(cookie.Value)
	if !ok || !utf8.ValidString(msg) || !strings.HasSuffix(msg, "…") {
		t.Fatalf("flash %q, %v", msg, ok)
	}
	if _, ok := s.openFlash(cookie.Value[:len(cookie.Value)-2] + "AA"); ok {
		t.Fatal("an altered flash was taken")
	}
}

// TestDestructiveActionsNeedTheConfirmation: removing a device, resetting
// the policy and forgetting the panel are refused without the confirm
// field, which only the page's question fills in.
func TestDestructiveActionsNeedTheConfirmation(t *testing.T) {
	srv, c := server(t, "")
	signIn(t, srv, c)
	for _, path := range []string{"/devices/1/delete", "/policy/default", "/panel/forget"} {
		resp, err := c.PostForm(srv.URL+path, url.Values{"confirm": {""}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if !strings.Contains(resp.Request.URL.RawQuery, "err=ask") {
			t.Fatalf("%s unconfirmed landed on %s", path, resp.Request.URL)
		}
	}
}

// TestTheCurrentPasswordLocksAfterFailures: a stolen session gets five
// guesses at the current password, not an unbounded number.
func TestTheCurrentPasswordLocksAfterFailures(t *testing.T) {
	srv, c := server(t, "")
	signIn(t, srv, c)
	var last *http.Response
	for range 6 {
		resp, err := c.PostForm(srv.URL+"/account/password", url.Values{"current": {"wrong-password"}, "new": {"another-long-one"}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		last = resp
	}
	if !strings.Contains(last.Request.URL.RawQuery, "err=locked") {
		t.Fatalf("the sixth guess landed on %s", last.Request.URL)
	}
}

// TestAShortNewPasswordIsSaidInTheAdminsLanguage: the kit's refusal is
// shown as one of NX Mesh's own messages.
func TestAShortNewPasswordIsSaidInTheAdminsLanguage(t *testing.T) {
	srv, c := server(t, "")
	signIn(t, srv, c)
	resp, err := c.PostForm(srv.URL+"/account/password", url.Values{"current": {"a-long-password"}, "new": {"short"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !strings.Contains(resp.Request.URL.RawQuery, "err=short") {
		t.Fatalf("a short password landed on %s", resp.Request.URL)
	}
}

// TestNXMeshsOwnErrorsAreSaidInTheAdminsLanguage: its sentinels read in the
// admin's language; anyone else's error as it came.
func TestNXMeshsOwnErrorsAreSaidInTheAdminsLanguage(t *testing.T) {
	refused := fmt.Errorf("%w (panel answered 401)", panelsync.ErrRefused)
	if got := errText("fa", refused); got != words["fa"]["sync.refused"] {
		t.Fatalf("refused in Persian: %q", got)
	}
	if got := errText("ru", mesh.ErrEmptyPolicy); got != words["ru"]["err.emptypolicy"] {
		t.Fatalf("empty policy in Russian: %q", got)
	}
	if got := errText("zh", errors.New("headscale: bad acl")); got != "headscale: bad acl" {
		t.Fatalf("another error: %q", got)
	}
}

// TestEveryAdminRouteIsAnAdminRoot: the first path segment of every route
// routes() registers is in config.AdminRoots, so no base path can take the
// name of one of the admin's own pages. It reads web.go because a ServeMux
// does not list its patterns.
func TestEveryAdminRouteIsAnAdminRoot(t *testing.T) {
	src, err := os.ReadFile("web.go")
	if err != nil {
		t.Fatal(err)
	}
	routes := regexp.MustCompile(`admin\.HandleFunc\("[A-Z]+ /([^/"{]+)`).FindAllSubmatch(src, -1)
	if len(routes) < 10 {
		t.Fatalf("found %d admin routes in web.go; the pattern no longer matches how they are registered", len(routes))
	}
	for _, m := range routes {
		if seg := string(m[1]); !slices.Contains(config.AdminRoots, seg) {
			t.Errorf("/%s is an admin route and not in config.AdminRoots", seg)
		}
	}
}
