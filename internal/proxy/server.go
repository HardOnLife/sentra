package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sentra/internal/config"
	"sentra/internal/runtime"
	"sentra/internal/store"
)

// Server routes local HTTP and HTTPS requests to PHP-FPM sockets, Node/Vite dev servers, or static files.
type Server struct {
	cfg        *config.Config
	store      *store.Store
	certs      *CertManager
	supervisor *runtime.Supervisor

	httpServer  *http.Server
	httpsServer *http.Server

	wakeMu    sync.Mutex
	wakeLocks map[string]*sync.Mutex
}

// NewServer constructs the HTTP and HTTPS local reverse proxy server.
func NewServer(
	cfg *config.Config,
	st *store.Store,
	certs *CertManager,
	sup *runtime.Supervisor,
) *Server {
	return &Server{
		cfg:        cfg,
		store:      st,
		certs:      certs,
		supervisor: sup,
		wakeLocks:  make(map[string]*sync.Mutex),
	}
}

// Start binds the HTTP and HTTPS listeners on 127.0.0.1 and begins serving requests.
func (s *Server) Start() error {
	httpAddr := fmt.Sprintf("127.0.0.1:%d", s.cfg.HTTPPort)
	httpLn, err := net.Listen("tcp", httpAddr)
	if err != nil {
		return fmt.Errorf("bind HTTP listener on %s: %w", httpAddr, err)
	}

	s.httpServer = &http.Server{
		Addr:              httpAddr,
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		if serveErr := s.httpServer.Serve(httpLn); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "Sentra HTTP proxy stopped: %v\n", serveErr)
		}
	}()

	httpsAddr := fmt.Sprintf("127.0.0.1:%d", s.cfg.HTTPSPort)
	httpsLn, err := net.Listen("tcp", httpsAddr)
	if err != nil {
		_ = s.httpServer.Close()
		return fmt.Errorf("bind HTTPS listener on %s: %w", httpsAddr, err)
	}

	tlsCfg := &tls.Config{
		GetCertificate: s.certs.GetCertificate,
		MinVersion:     tls.VersionTLS12,
	}

	s.httpsServer = &http.Server{
		Addr:              httpsAddr,
		Handler:           s,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		if serveErr := s.httpsServer.ServeTLS(httpsLn, "", ""); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "Sentra HTTPS proxy stopped: %v\n", serveErr)
		}
	}()

	return nil
}

// Stop gracefully shuts down the HTTP and HTTPS proxy listeners.
func (s *Server) Stop(ctx context.Context) error {
	var firstErr error
	if s.httpServer != nil {
		if err := s.httpServer.Shutdown(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.httpsServer != nil {
		if err := s.httpsServer.Shutdown(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ServeHTTP dispatches incoming requests based on the requested virtual hostname.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := stripHostPort(r.Host)
	projects, err := s.store.ListProjects()
	if err != nil {
		s.renderStatusHTML(w, http.StatusInternalServerError, "Internal State Error", err.Error())
		return
	}

	var matched *store.Project
	for i := range projects {
		if strings.EqualFold(projects[i].Domain, host) {
			matched = &projects[i]
			break
		}
	}

	if matched == nil {
		s.renderUnmatchedHost(w, host, projects)
		return
	}

	if !matched.IsRunning {
		s.renderStatusHTML(
			w,
			http.StatusServiceUnavailable,
			"Project Paused",
			fmt.Sprintf("Routing for %s is currently disabled in Sentra.", matched.Domain),
		)
		return
	}

	if matched.HTTPSEnabled && r.TLS == nil {
		target := fmt.Sprintf("https://%s:%d%s", matched.Domain, s.cfg.HTTPSPort, r.URL.RequestURI())
		if s.cfg.HTTPSPort == 443 {
			target = fmt.Sprintf("https://%s%s", matched.Domain, r.URL.RequestURI())
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	if strings.HasPrefix(matched.RuntimeChannel, "node-") || matched.Framework == "Node/Vite" {
		s.serveNodeProxy(w, r, matched)
		return
	}

	if strings.HasPrefix(matched.RuntimeChannel, "php-") {
		s.servePHPProject(w, r, matched)
		return
	}

	s.serveStaticProject(w, r, matched)
}

func (s *Server) serveNodeProxy(w http.ResponseWriter, r *http.Request, proj *store.Project) {
	port := proj.TargetPort
	if port <= 0 {
		port = 5173
	}

	upstreamURL, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", port))
	if err != nil {
		s.renderStatusHTML(w, http.StatusInternalServerError, "Invalid Upstream Target", err.Error())
		return
	}

	rp := httputil.NewSingleHostReverseProxy(upstreamURL)
	originalDirector := rp.Director
	rp.Director = func(req *http.Request) {
		originalDirector(req)
		req.Host = proj.Domain
		req.Header.Set("X-Forwarded-Host", proj.Domain)
		if r.TLS != nil {
			req.Header.Set("X-Forwarded-Proto", "https")
		} else {
			req.Header.Set("X-Forwarded-Proto", "http")
		}
	}
	rp.ErrorHandler = func(rw http.ResponseWriter, _ *http.Request, proxyErr error) {
		s.renderStatusHTML(
			rw,
			http.StatusBadGateway,
			"Upstream Dev Server Offline",
			fmt.Sprintf(
				"No Node/Vite development server is listening on 127.0.0.1:%d for %s (%v). Start the project dev server and reload.",
				port, proj.Name, proxyErr,
			),
		)
	}

	rp.ServeHTTP(w, r)
}

func (s *Server) servePHPProject(w http.ResponseWriter, r *http.Request, proj *store.Project) {
	channel := strings.TrimPrefix(proj.RuntimeChannel, "php-")
	rt, err := s.store.GetRuntimeByChannel(channel)
	if err != nil || rt == nil || !rt.Installed {
		s.renderStatusHTML(
			w,
			http.StatusServiceUnavailable,
			"PHP Runtime Not Installed",
			fmt.Sprintf("Project %s requires PHP %s. Install PHP %s from the Runtimes view in Sentra.", proj.Name, channel, channel),
		)
		return
	}

	socketPath := filepath.Join(s.cfg.Paths.SocketsDir, fmt.Sprintf("php-%s.sock", channel))
	if err := s.ensurePHPWorkerReady(channel, socketPath); err != nil {
		s.renderStatusHTML(w, http.StatusBadGateway, "PHP-FPM Worker Unavailable", err.Error())
		return
	}

	docRoot := resolveDocumentRoot(proj.Path)
	cleanURLPath := filepath.Clean("/" + r.URL.Path)
	relPath := strings.TrimPrefix(cleanURLPath, "/")
	candidatePath := filepath.Join(docRoot, relPath)

	// Guard against path traversal outside docRoot.
	if !strings.HasPrefix(candidatePath, filepath.Clean(docRoot)) {
		s.renderStatusHTML(w, http.StatusForbidden, "Forbidden", "Invalid request path.")
		return
	}

	if info, statErr := os.Stat(candidatePath); statErr == nil && !info.IsDir() {
		if !strings.HasSuffix(strings.ToLower(candidatePath), ".php") {
			http.ServeFile(w, r, candidatePath)
			return
		}
		if err := ServeFastCGI(w, r, socketPath, docRoot, candidatePath, cleanURLPath); err != nil {
			s.renderStatusHTML(w, http.StatusBadGateway, "FastCGI Execution Error", err.Error())
		}
		return
	}

	indexPHP := filepath.Join(docRoot, "index.php")
	if _, statErr := os.Stat(indexPHP); statErr != nil {
		s.renderStatusHTML(
			w,
			http.StatusNotFound,
			"Entry Script Missing",
			fmt.Sprintf("Neither %s nor index.php was found inside %s.", cleanURLPath, docRoot),
		)
		return
	}

	if err := ServeFastCGI(w, r, socketPath, docRoot, indexPHP, "/index.php"); err != nil {
		s.renderStatusHTML(w, http.StatusBadGateway, "FastCGI Execution Error", err.Error())
	}
}

func (s *Server) serveStaticProject(w http.ResponseWriter, r *http.Request, proj *store.Project) {
	docRoot := resolveDocumentRoot(proj.Path)
	fs := http.FileServer(http.Dir(docRoot))
	fs.ServeHTTP(w, r)
}

func (s *Server) ensurePHPWorkerReady(channel, socketPath string) error {
	lock := s.getWakeLock(channel)
	lock.Lock()
	defer lock.Unlock()

	if _, err := os.Stat(socketPath); err == nil {
		return nil
	}
	if s.supervisor == nil {
		return fmt.Errorf("runtime supervisor is unavailable")
	}
	return s.supervisor.StartPHPWorker(channel)
}

func (s *Server) getWakeLock(channel string) *sync.Mutex {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	lock, ok := s.wakeLocks[channel]
	if !ok {
		lock = &sync.Mutex{}
		s.wakeLocks[channel] = lock
	}
	return lock
}

func resolveDocumentRoot(projectPath string) string {
	publicDir := filepath.Join(projectPath, "public")
	if info, err := os.Stat(publicDir); err == nil && info.IsDir() {
		return publicDir
	}
	return projectPath
}

func (s *Server) renderUnmatchedHost(w http.ResponseWriter, host string, projects []store.Project) {
	var listHTML strings.Builder
	for _, p := range projects {
		scheme := "https"
		port := s.cfg.HTTPSPort
		if !p.HTTPSEnabled {
			scheme = "http"
			port = s.cfg.HTTPPort
		}
		targetURL := fmt.Sprintf("%s://%s:%d", scheme, p.Domain, port)
		listHTML.WriteString(fmt.Sprintf(
			`<li><a href="%s">%s</a> <span>(%s)</span></li>`,
			html.EscapeString(targetURL),
			html.EscapeString(p.Domain),
			html.EscapeString(p.Framework),
		))
	}

	if listHTML.Len() == 0 {
		listHTML.WriteString("<li>No active projects registered in Sentra.</li>")
	}

	body := fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Sentra Local Router</title>
<style>
body { font-family: system-ui, -apple-system, sans-serif; margin: 48px auto; max-width: 640px; padding: 0 20px; color: #1e293b; line-height: 1.5; }
h1 { font-size: 1.4rem; margin-bottom: 8px; }
p { color: #475569; }
ul { padding-left: 20px; }
li { margin: 6px 0; }
a { color: #1d4ed8; text-decoration: none; font-weight: 500; }
span { color: #64748b; font-size: 0.9em; }
</style>
</head>
<body>
<h1>No Project Matched Host: %s</h1>
<p>Sentra reverse proxy is active on HTTP :%d and HTTPS :%d. Available local domains:</p>
<ul>%s</ul>
</body>
</html>`, html.EscapeString(host), s.cfg.HTTPPort, s.cfg.HTTPSPort, listHTML.String())

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(body))
}

func (s *Server) renderStatusHTML(w http.ResponseWriter, code int, title, detail string) {
	body := fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>%d %s — Sentra</title>
<style>
body { font-family: system-ui, -apple-system, sans-serif; margin: 48px auto; max-width: 620px; padding: 0 20px; color: #1e293b; line-height: 1.5; }
.code { font-family: monospace; font-size: 0.9rem; color: #64748b; }
h1 { font-size: 1.35rem; margin: 4px 0 12px; }
p { color: #334155; }
</style>
</head>
<body>
<div class="code">HTTP %d • Sentra Local Proxy</div>
<h1>%s</h1>
<p>%s</p>
</body>
</html>`, code, html.EscapeString(title), code, html.EscapeString(title), html.EscapeString(detail))

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body))
}