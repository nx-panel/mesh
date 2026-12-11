// Package web is NX Mesh's HTTP side: Headscale's control protocol at the
// root (the paths a Tailscale client asks for), the addon contract the kit
// mounts, and the admin pages under the install's base path.
package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nx-panel/addon-kit/addon"
	"github.com/nx-panel/addon-kit/auth"
	kitweb "github.com/nx-panel/addon-kit/web"
	"gorm.io/gorm"

	"github.com/nx-panel/mesh/internal/config"
	"github.com/nx-panel/mesh/internal/mesh"
	"github.com/nx-panel/mesh/internal/panelsync"
	"github.com/nx-panel/mesh/internal/store"
)

const (
	sessionCookie = "nx_mesh_session"
	langCookie    = "nx_mesh_lang"
	// flashCookie carries an error's text to the page a POST sends the
	// admin back to: signed with a key of this process, so a link, or a
	// cookie a neighbouring site planted, makes up no message.
	flashCookie = "nx_mesh_flash"
)

// confirmJS asks before a form marked data-q is sent: a file of its own,
// so the pages run no inline script.
// The answer goes in the form's confirm field, which the server checks:
// with no script, the action is refused rather than done unasked.
const confirmJS = `document.addEventListener("submit", function (e) {
  var q = e.target.getAttribute("data-q");
  if (!q) return;
  if (!window.confirm(q)) { e.preventDefault(); return; }
  var f = e.target.querySelector("input[name=confirm]");
  if (f) f.value = "yes";
});
`

//go:embed templates/*.html
var templateFS embed.FS

// iconFS holds NX Mesh's icon: favicon.svg for the browser tab and the
// header, apple-touch-icon.png (180 px, no transparency) for a phone's home
// screen; and vazirmatn.woff2, the Persian face (SIL OFL 1.1,
// static/OFL-vazirmatn.txt), served from here so Persian never waits on
// another host.
//
//go:embed static/favicon.svg static/apple-touch-icon.png static/vazirmatn.woff2
var iconFS embed.FS

// Server is NX Mesh's HTTP side.
type Server struct {
	DB      *gorm.DB
	Addon   *addon.Addon
	Mesh    *mesh.Mesh
	Sync    *panelsync.Sync
	Cfg     config.Config
	Version string

	logins *auth.Limiter
	// passwords limits guesses of the current password on the account
	// page, per admin: a stolen session must not get unbounded tries.
	passwords *auth.Limiter
	flashKey  []byte
	tls       *kitweb.TLS
	proxies   kitweb.Proxies
	pages     map[string]*template.Template
	once      sync.Once

	handler     http.Handler
	handlerOnce sync.Once
}

func (s *Server) init() {
	s.once.Do(func() {
		s.logins = auth.NewLimiter(5, 10*time.Minute)
		s.passwords = auth.NewLimiter(5, 10*time.Minute)
		s.flashKey = []byte(auth.RandomToken())
		proxies, err := kitweb.ParseProxies(s.Cfg.TrustedProxies)
		if err != nil {
			log.Printf("%v; left out", err)
		}
		s.proxies = proxies
		if s.Cfg.HTTPS != kitweb.HTTPSOff {
			s.tls = &kitweb.TLS{
				Mode: s.Cfg.HTTPS,
				Host: func() string { return kitweb.HostOf(s.Cfg.PublicURL) },
				Dir:  s.Cfg.DataDir, ACMEDirectory: s.Cfg.ACMEDirectory, ACMEInsecure: s.Cfg.ACMEInsecure,
				Panel: s.Addon, HTTPListen: s.Cfg.HTTPListen,
			}
		}
		s.pages = map[string]*template.Template{}
		for _, name := range []string{"login", "overview", "devices", "policy", "account"} {
			s.pages[name] = template.Must(template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/"+name+".html"))
		}
	})
}

// Handler is every route, built once.
func (s *Server) Handler() http.Handler {
	s.init()
	s.handlerOnce.Do(func() { s.handler = s.routes() })
	return s.handler
}

// routes is the admin and the control protocol. A new first path segment
// here goes in config.AdminRoots too, or a base path of that name loops.
func (s *Server) routes() http.Handler {
	admin := http.NewServeMux()
	s.Addon.Mount(admin)
	admin.HandleFunc("GET /login", s.loginPage)
	admin.HandleFunc("POST /login", s.login)
	admin.HandleFunc("POST /logout", s.logout)
	admin.HandleFunc("GET /lang/{code}", s.setLang)
	admin.HandleFunc("GET /confirm.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write([]byte(confirmJS))
	})
	admin.HandleFunc("GET /favicon.svg", serveIcon("favicon.svg", "image/svg+xml"))
	admin.HandleFunc("GET /apple-touch-icon.png", serveIcon("apple-touch-icon.png", "image/png"))
	admin.HandleFunc("GET /vazirmatn.woff2", serveIcon("vazirmatn.woff2", "font/woff2"))
	admin.HandleFunc("GET /{$}", s.signedIn(s.overview))
	admin.HandleFunc("POST /key/new", s.signedIn(s.newKey))
	admin.HandleFunc("POST /sync", s.signedIn(s.syncNow))
	admin.HandleFunc("POST /endpoint/recreate", s.signedIn(s.recreate))
	admin.HandleFunc("POST /panel/forget", s.signedIn(s.forgetPanel))
	admin.HandleFunc("GET /devices", s.signedIn(s.devices))
	admin.HandleFunc("POST /devices/{id}/delete", s.signedIn(s.deleteDevice))
	admin.HandleFunc("GET /policy", s.signedIn(s.policy))
	admin.HandleFunc("POST /policy", s.signedIn(s.savePolicy))
	admin.HandleFunc("POST /policy/default", s.signedIn(s.defaultPolicy))
	admin.HandleFunc("GET /account", s.signedIn(s.account))
	admin.HandleFunc("POST /account/password", s.signedIn(s.changePassword))

	// Headscale answers the paths a Tailscale client asks for at the root,
	// outside the admin's base path; everything else is the admin's. The
	// trusted proxies are applied here, once, before either: Headscale is
	// given none of its own, and reads the address this has put back.
	root := http.NewServeMux()
	control := s.Mesh.Handler()
	for _, p := range config.PublicPaths {
		root.Handle(p, control)
	}
	adminSide := kitweb.RefuseCrossOrigin(securityHeaders(admin))
	if s.Cfg.BasePath == "" {
		root.Handle("/", adminSide)
		return s.proxies.Handler(root)
	}
	root.Handle("/", kitweb.Mount(s.Cfg.BasePath, adminSide))
	return s.proxies.Handler(root)
}

// serveIcon answers with one of the embedded files (the icons, the font). They
// change only with a release, so a browser may keep them for a day, unlike the
// admin's pages.
func serveIcon(name, contentType string) http.HandlerFunc {
	body, err := iconFS.ReadFile("static/" + name)
	if err != nil {
		panic("web: no embedded icon " + name) // a build without the file is a broken build
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(body)
	}
}

// ServeHTTPS serves every route over HTTPS until ctx ends; with https off
// it does nothing and returns nil at once.
func (s *Server) ServeHTTPS(ctx context.Context) error {
	s.init()
	if s.tls == nil {
		return nil
	}
	if s.tls.Mode == kitweb.HTTPSSelfSigned {
		log.Printf("https: a self-signed certificate is one the nodes' Tailscale refuses; use https: panel or acme for the control server")
	}
	return s.tls.Serve(ctx, s.Cfg.Addr(), s.Handler())
}

// HTTPS reports whether NX Mesh serves its port over HTTPS itself.
func (s *Server) HTTPS() bool {
	s.init()
	return s.tls != nil
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("Cache-Control", "no-store")
		h.ServeHTTP(w, r)
	})
}

// view is what every page template gets.
type view struct {
	Lang, Dir, Base, Page, Version string
	Admin                          string
	Flash, FlashErr                string
	Languages                      []struct{ Code, Name string }
	Data                           any
}

func (s *Server) lang(r *http.Request) string {
	if c, err := r.Cookie(langCookie); err == nil {
		if _, ok := words[c.Value]; ok {
			return c.Value
		}
	}
	for _, part := range strings.Split(r.Header.Get("Accept-Language"), ",") {
		code := strings.ToLower(strings.TrimSpace(part))
		if len(code) >= 2 {
			if _, ok := words[code[:2]]; ok {
				return code[:2]
			}
		}
	}
	return "en"
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, page, admin string, data any) {
	s.renderErr(w, r, http.StatusOK, page, admin, data, "")
}

// renderErr is render with a status and an error to show above the page.
func (s *Server) renderErr(w http.ResponseWriter, r *http.Request, status int, page, admin string, data any, errText string) {
	lang := s.lang(r)
	v := view{
		Lang: lang, Dir: "ltr", Base: kitweb.BaseOf(r.Context()), Page: page, Version: s.Version,
		Admin: admin, Languages: languages, Data: data,
	}
	if rtl(lang) {
		v.Dir = "rtl"
	}
	// A link names a message by its key; one it makes up shows nothing.
	if text, ok := known(lang, "ok."+r.URL.Query().Get("ok")); ok {
		v.Flash = text
	}
	if text, ok := known(lang, "err."+r.URL.Query().Get("err")); ok {
		v.FlashErr = text
	}
	if c, err := r.Cookie(flashCookie); err == nil {
		http.SetCookie(w, s.cookie(r, flashCookie, "", -1))
		if msg, ok := s.openFlash(c.Value); ok && v.FlashErr == "" {
			v.FlashErr = msg
		}
	}
	if errText != "" {
		v.Flash, v.FlashErr = "", errText
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.pages[page].Execute(w, v); err != nil {
		log.Printf("web: %s: %v", page, err)
	}
}

func word(lang, key string) string {
	if w, ok := known(lang, key); ok {
		return w
	}
	return key
}

func known(lang, key string) (string, bool) {
	if w, ok := words[lang][key]; ok {
		return w, true
	}
	w, ok := words["en"][key]
	return w, ok
}

var funcs = template.FuncMap{
	"t": func(lang, key string) string { return word(lang, key) },
	"tf": func(lang, key string, args ...any) string {
		return fmt.Sprintf(word(lang, key), args...)
	},
	"when": func(lang string, t time.Time) string {
		if t.IsZero() {
			return word(lang, "never")
		}
		return t.Local().Format("2006-01-02 15:04")
	},
	"join": strings.Join,
}

// redirect goes back to an admin page with a flash named by its key.
func redirect(w http.ResponseWriter, r *http.Request, path, kind, key string) {
	target := path
	if kind != "" {
		target += "?" + kind + "=" + url.QueryEscape(key)
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// failed goes back to an admin page showing err's text, carried in a
// cookie rather than the link, so the text stays out of the address bar,
// the history and a proxy's log, and no link can make up a message.
func (s *Server) failed(w http.ResponseWriter, r *http.Request, path string, err error) {
	s.failedText(w, r, path, errText(s.lang(r), err))
}

// errText is an error as the admin reads it: NX Mesh's own, in the admin's
// language; any other — Headscale's, the panel's — as it came.
func errText(lang string, err error) string {
	switch {
	case errors.Is(err, panelsync.ErrRefused):
		return word(lang, "sync.refused")
	case errors.Is(err, panelsync.ErrNotRegistered):
		return word(lang, "err.notregistered")
	case errors.Is(err, mesh.ErrEmptyPolicy):
		return word(lang, "err.emptypolicy")
	}
	return err.Error()
}

func (s *Server) failedText(w http.ResponseWriter, r *http.Request, path, msg string) {
	msg = panelsync.Truncate(msg, 1000)
	http.SetCookie(w, s.cookie(r, flashCookie, s.sealFlash(msg), 60))
	http.Redirect(w, r, path, http.StatusSeeOther)
}

// sealFlash and openFlash sign the flash cookie's text with flashKey.
func (s *Server) sealFlash(msg string) string {
	mac := hmac.New(sha256.New, s.flashKey)
	mac.Write([]byte(msg))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)) + "." + base64.RawURLEncoding.EncodeToString([]byte(msg))
}

func (s *Server) openFlash(v string) (string, bool) {
	sig, body, ok := strings.Cut(v, ".")
	if !ok {
		return "", false
	}
	got, err1 := base64.RawURLEncoding.DecodeString(sig)
	msg, err2 := base64.RawURLEncoding.DecodeString(body)
	if err1 != nil || err2 != nil {
		return "", false
	}
	mac := hmac.New(sha256.New, s.flashKey)
	mac.Write(msg)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return "", false
	}
	return string(msg), true
}

// signedIn admits a request with a live session and sends the rest to the
// sign-in page.
func (s *Server) signedIn(next func(http.ResponseWriter, *http.Request, store.Admin)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := ""
		if c, _ := r.Cookie(sessionCookie); c != nil {
			tok = c.Value
		}
		a, err := store.AdminOf(s.DB, tok)
		if err != nil && !errors.Is(err, store.ErrSignedOut) {
			serverError(w, err)
			return
		}
		if err != nil {
			if r.Method != http.MethodGet {
				http.Error(w, "not signed in", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r, a)
	}
}

func (s *Server) cookie(r *http.Request, name, value string, maxAge int) *http.Cookie {
	path := kitweb.BaseOf(r.Context())
	if path == "" {
		path = "/"
	}
	return &http.Cookie{
		Name: name, Value: value, Path: path, MaxAge: maxAge,
		HttpOnly: true, Secure: kitweb.IsSecure(r), SameSite: http.SameSiteStrictMode,
	}
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "login", "", nil)
}

// dummyHash is compared against when the username is unknown, so a wrong
// name takes as long to refuse as a wrong password.
var dummyHash = sync.OnceValue(func() string {
	h, _ := auth.HashPassword(auth.RandomToken())
	return h
})

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	done, ok := s.logins.Try(auth.ClientAddr(r))
	if !ok {
		redirect(w, r, "/login", "err", "locked")
		return
	}
	failed := true
	defer func() { done(failed) }()
	_ = r.ParseForm()
	a, found, err := store.AdminByName(s.DB, strings.TrimSpace(r.PostFormValue("username")))
	if err != nil {
		serverError(w, err)
		return
	}
	hash := a.PasswordHash
	if !found {
		hash = dummyHash()
	}
	if !auth.CheckPassword(hash, r.PostFormValue("password")) || !found {
		redirect(w, r, "/login", "err", "login")
		return
	}
	failed = false
	tok, err := store.StartSession(s.DB, a.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	http.SetCookie(w, s.cookie(r, sessionCookie, tok, int(store.SessionTTL.Seconds())))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, _ := r.Cookie(sessionCookie); c != nil {
		_ = store.EndSession(s.DB, c.Value)
	}
	http.SetCookie(w, s.cookie(r, sessionCookie, "", -1))
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) setLang(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	if _, ok := words[code]; ok {
		http.SetCookie(w, s.cookie(r, langCookie, code, 365*24*3600))
	}
	back := "/"
	if ref, err := url.Parse(r.Referer()); err == nil && ref.Host == r.Host && ref.Path != "" {
		back = strings.TrimPrefix(ref.Path, kitweb.BaseOf(r.Context()))
		if back == "" {
			back = "/"
		}
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

type overviewData struct {
	ControlURL string
	Plain      bool
	STUN       string
	ClaimCode  string
	PanelURL   string
	Status     panelsync.Status
	Key        string
	Tag        string
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request, a store.Admin) {
	d := overviewData{ControlURL: s.Cfg.PublicURL, Plain: strings.HasPrefix(s.Cfg.PublicURL, "http://"), ClaimCode: s.Addon.ClaimCode(), Tag: mesh.Tag}
	if pub, _ := s.Cfg.STUN(); pub != "" {
		d.STUN = strconv.Itoa(s.Cfg.STUNPort)
	}
	if c := s.Addon.Credentials(); c != nil {
		d.PanelURL = c.Panel.URL
	}
	d.Status = s.Sync.Status()
	d.Key = s.Mesh.PeekKey()
	s.render(w, r, "overview", a.Username, d)
}

func (s *Server) newKey(w http.ResponseWriter, r *http.Request, _ store.Admin) {
	_ = r.ParseForm()
	if r.PostFormValue("confirm") != "yes" {
		redirect(w, r, "/", "err", "confirm")
		return
	}
	if _, err := s.Mesh.NewKey(); err != nil {
		s.failed(w, r, "/", err)
		return
	}
	// The endpoint carries the key: correct it now rather than at the next
	// sync.
	if err := s.Sync.Once(r.Context()); err != nil && !errors.Is(err, panelsync.ErrNotRegistered) {
		s.failed(w, r, "/", err)
		return
	}
	redirect(w, r, "/", "ok", "key")
}

func (s *Server) syncNow(w http.ResponseWriter, r *http.Request, _ store.Admin) {
	if err := s.Sync.Once(r.Context()); err != nil {
		s.failed(w, r, "/", err)
		return
	}
	redirect(w, r, "/", "ok", "synced")
}

func (s *Server) recreate(w http.ResponseWriter, r *http.Request, _ store.Admin) {
	if err := s.Sync.Recreate(r.Context()); err != nil {
		s.failed(w, r, "/", err)
		return
	}
	redirect(w, r, "/", "ok", "synced")
}

// deviceRow is one device as the devices page shows it.
type deviceRow struct {
	mesh.Device
	Public bool
}

func (s *Server) devices(w http.ResponseWriter, r *http.Request, a store.Admin) {
	var rows []deviceRow
	for _, d := range s.Mesh.Devices() {
		rows = append(rows, deviceRow{Device: d, Public: anyPublic(d.Endpoints)})
	}
	s.render(w, r, "devices", a.Username, rows)
}

// anyPublic reports whether one of a device's endpoints is a public
// address another node could dial.
func anyPublic(endpoints []string) bool {
	for _, e := range endpoints {
		ap, err := netip.ParseAddrPort(e)
		if err != nil {
			continue
		}
		ip := ap.Addr().Unmap()
		if ip.IsGlobalUnicast() && !ip.IsPrivate() && !isCGNAT(ip) {
			return true
		}
	}
	return false
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func isCGNAT(ip netip.Addr) bool { return cgnat.Contains(ip) }

func (s *Server) deleteDevice(w http.ResponseWriter, r *http.Request, _ store.Admin) {
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	_ = r.ParseForm()
	if r.PostFormValue("confirm") != "yes" {
		redirect(w, r, "/devices", "err", "ask")
		return
	}
	if err := s.Mesh.DeleteDevice(id); err != nil {
		s.failed(w, r, "/devices", err)
		return
	}
	redirect(w, r, "/devices", "ok", "deleted")
}

func (s *Server) policy(w http.ResponseWriter, r *http.Request, a store.Admin) {
	p, err := s.Mesh.Policy()
	if err != nil {
		serverError(w, err)
		return
	}
	s.render(w, r, "policy", a.Username, p)
}

func (s *Server) savePolicy(w http.ResponseWriter, r *http.Request, a store.Admin) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	text := r.PostFormValue("policy")
	if err := s.Mesh.SetPolicy(text); err != nil {
		// The page again with the admin's text in it, to mend rather than
		// type again.
		s.renderErr(w, r, http.StatusUnprocessableEntity, "policy", a.Username, text, errText(s.lang(r), err))
		return
	}
	redirect(w, r, "/policy", "ok", "saved")
}

func (s *Server) defaultPolicy(w http.ResponseWriter, r *http.Request, _ store.Admin) {
	_ = r.ParseForm()
	if r.PostFormValue("confirm") != "yes" {
		redirect(w, r, "/policy", "err", "ask")
		return
	}
	if err := s.Mesh.SetPolicy(mesh.DefaultPolicy); err != nil {
		s.failed(w, r, "/policy", err)
		return
	}
	redirect(w, r, "/policy", "ok", "saved")
}

func (s *Server) account(w http.ResponseWriter, r *http.Request, a store.Admin) {
	s.render(w, r, "account", a.Username, nil)
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request, a store.Admin) {
	done, ok := s.passwords.Try(strconv.FormatUint(uint64(a.ID), 10))
	if !ok {
		redirect(w, r, "/account", "err", "locked")
		return
	}
	failed := true
	defer func() { done(failed) }()
	_ = r.ParseForm()
	if !auth.CheckPassword(a.PasswordHash, r.PostFormValue("current")) {
		redirect(w, r, "/account", "err", "password")
		return
	}
	failed = false
	keep := ""
	if c, _ := r.Cookie(sessionCookie); c != nil {
		keep = c.Value
	}
	if err := store.ChangePassword(s.DB, a.ID, r.PostFormValue("new"), keep); err != nil {
		switch {
		case errors.Is(err, auth.ErrShortPassword):
			redirect(w, r, "/account", "err", "short")
			return
		case errors.Is(err, auth.ErrLongPassword):
			redirect(w, r, "/account", "err", "long")
			return
		}
		serverError(w, err)
		return
	}
	redirect(w, r, "/account", "ok", "password")
}

// forgetPanel drops the registration and the endpoint id: the way out when
// the panel removed NX Mesh while it could not be told, which leaves a
// token the panel refuses. NX Mesh shows a claim code again.
func (s *Server) forgetPanel(w http.ResponseWriter, r *http.Request, _ store.Admin) {
	_ = r.ParseForm()
	if r.PostFormValue("confirm") != "yes" {
		redirect(w, r, "/", "err", "ask")
		return
	}
	if err := s.Sync.ForgetPanel(); err != nil {
		s.failed(w, r, "/", err)
		return
	}
	redirect(w, r, "/", "ok", "forgotten")
}

// serverError answers 500 without the error's text; the log has it.
func serverError(w http.ResponseWriter, err error) {
	log.Printf("web: %v", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}
