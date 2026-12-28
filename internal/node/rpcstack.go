// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.
//
// HTTP / WebSocket / IPC RPC server stack. Wraps net/http with CORS,
// gzip compression, vhost checks and configurable timeouts, then
// mounts the registered JSON-RPC modules. Also owns the lifecycle
// Start / Stop dance called from Node.

package node

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/cors"

	"github.com/n42blockchain/N42/conf"
	n42api "github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
)

type httpConfig struct {
	Modules            []string
	CorsAllowedOrigins []string
	Vhosts             []string
	prefix             string
	jwtSecret          []byte // optional JWT secret
	rateLimiter        *jsonrpc.RateLimiter // optional rate limiter
}

// wsConfig is the JSON-RPC/Websocket configuration
type wsConfig struct {
	Origins     []string
	Modules     []string
	prefix      string               // path prefix on which to mount ws handler
	jwtSecret   []byte               // optional JWT secret
	rateLimiter *jsonrpc.RateLimiter // optional; rate-limits WS connection upgrades
}

type rpcHandler struct {
	http.Handler
	server *jsonrpc.Server
}

type httpServer struct {
	mux      http.ServeMux
	mu       sync.Mutex
	server   *http.Server
	listener net.Listener

	httpConfig  httpConfig
	httpHandler atomic.Value

	// WebSocket handler things.
	wsConfig  wsConfig
	wsHandler atomic.Value // *rpcHandler

	endpoint string
	host     string
	port     int

	handlerNames   map[string]string
	healthProvider HealthProvider // optional health check data source
}

func newHTTPServer() *httpServer {
	h := &httpServer{handlerNames: make(map[string]string)}

	h.httpHandler.Store((*rpcHandler)(nil))
	h.wsHandler.Store((*rpcHandler)(nil))
	return h
}

func (h *httpServer) setListenAddr(host string, port int) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.listener != nil && (host != h.host || port != h.port) {
		return fmt.Errorf("HTTP server already running on %s", h.endpoint)
	}

	h.host, h.port = host, port
	h.endpoint = fmt.Sprintf("%s:%d", host, port)
	return nil
}

func (h *httpServer) listenAddr() string {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.listener != nil {
		return h.listener.Addr().String()
	}
	return h.endpoint
}

func (h *httpServer) start() error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.endpoint == "" || h.listener != nil {
		return nil // already running or not configured
	}

	h.server = &http.Server{Handler: h}

	// Configure HTTP server timeouts
	h.server.ReadTimeout = 60 * time.Second
	h.server.WriteTimeout = 60 * time.Second
	h.server.IdleTimeout = 60 * time.Second

	listener, err := net.Listen("tcp", h.endpoint)
	if err != nil {
		h.disableRPC()
		h.disableWS()
		return err
	}
	h.listener = listener
	go h.server.Serve(listener)

	if h.wsAllowed() {
		url := fmt.Sprintf("ws://%v", listener.Addr())
		if h.wsConfig.prefix != "" {
			url += h.wsConfig.prefix
		}
		log.Info("WebSocket enabled", "url", url)
	}

	if !h.rpcAllowed() {
		return nil
	}
	log.Info("HTTP server started",
		"endpoint", listener.Addr(),
		"prefix", h.httpConfig.prefix,
		"cors", strings.Join(h.httpConfig.CorsAllowedOrigins, ","),
		"vhosts", strings.Join(h.httpConfig.Vhosts, ","),
	)

	var paths []string
	for path := range h.handlerNames {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	logged := make(map[string]bool, len(paths))
	for _, path := range paths {
		name := h.handlerNames[path]
		if !logged[name] {
			log.Info(name+" enabled", "url", "http://"+listener.Addr().String()+path)
			logged[name] = true
		}
	}
	return nil
}

func (h *httpServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// check if ws request and serve if ws enabled
	ws := h.wsHandler.Load().(*rpcHandler)
	if ws != nil && isWebsocket(r) {
		if checkPath(r, h.wsConfig.prefix) {
			ws.ServeHTTP(w, r)
		}
		return
	}
	// if http-rpc is enabled, try to serve request

	rpc := h.httpHandler.Load().(*rpcHandler)
	if rpc != nil {
		muxHandler, pattern := h.mux.Handler(r)
		if pattern != "" {
			muxHandler.ServeHTTP(w, r)
			return
		}

		if checkPath(r, h.httpConfig.prefix) {
			rpc.ServeHTTP(w, r)
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

// enableWS turns on JSON-RPC over WebSocket on the server.
func (h *httpServer) enableWS(apis []jsonrpc.API, config wsConfig) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.wsAllowed() {
		return errors.New("JSON-RPC over WebSocket is already enabled")
	}
	// Create RPC server and handler.
	srv := jsonrpc.NewServer()
	if err := RegisterApisFromWhitelist(apis, config.Modules, srv, false); err != nil {
		return err
	}
	h.wsConfig = config
	h.wsHandler.Store(&rpcHandler{
		Handler: NewWSHandlerStack(srv.WebsocketHandler(config.Origins), config.jwtSecret, config.rateLimiter),
		server:  srv,
	})
	return nil
}

// stopWS disables JSON-RPC over WebSocket and also stops the server if it only serves WebSocket.
func (h *httpServer) stopWS() {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.disableWS() {
		if !h.rpcAllowed() {
			h.doStop()
		}
	}
}

// disableWS disables the WebSocket handler. This is internal, the caller must hold h.mu.
func (h *httpServer) disableWS() bool {
	ws := h.wsHandler.Load().(*rpcHandler)
	if ws != nil {
		h.wsHandler.Store((*rpcHandler)(nil))
		ws.server.Stop()
	}
	return ws != nil
}

// isWebsocket checks the header of an http request for a websocket upgrade request.
func isWebsocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

func checkPath(r *http.Request, path string) bool {
	if path == "" {
		return r.URL.Path == "/"
	}
	return len(r.URL.Path) >= len(path) && r.URL.Path[:len(path)] == path
}

func validatePrefix(what, path string) error {
	if path == "" {
		return nil
	}
	if path[0] != '/' {
		return fmt.Errorf(`%s RPC path prefix %q does not contain leading "/"`, what, path)
	}
	if strings.ContainsAny(path, "?#") {
		// This is just to avoid confusion. While these would match correctly (i.e. they'd
		// match if URL-escaped into path), it's not easy to understand for users when
		// setting that on the command line.
		return fmt.Errorf("%s RPC path prefix %q contains URL metadata-characters", what, path)
	}
	return nil
}

func (h *httpServer) stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.doStop()
}

func (h *httpServer) doStop() {
	if h.listener == nil {
		return // not running
	}

	httpHandler := h.httpHandler.Load().(*rpcHandler)
	if httpHandler != nil {
		h.httpHandler.Store((*rpcHandler)(nil))
		httpHandler.server.Stop()
	}
	h.server.Shutdown(context.Background())
	h.listener.Close()
	log.Info("HTTP server stopped", "endpoint", h.listener.Addr())

	h.host, h.port, h.endpoint = "", 0, ""
	h.server, h.listener = nil, nil
}

func (h *httpServer) enableRPC(apis []jsonrpc.API, config httpConfig) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.rpcAllowed() {
		return errors.New("JSON-RPC over HTTP is already enabled")
	}

	srv := jsonrpc.NewServer()
	if err := RegisterApisFromWhitelist(apis, config.Modules, srv, false); err != nil {
		return err
	}
	h.httpConfig = config
	h.httpHandler.Store(&rpcHandler{
		Handler: NewHTTPHandlerStack(srv, config.CorsAllowedOrigins, config.Vhosts, config.jwtSecret, config.rateLimiter),
		server:  srv,
	})
	// Register /health — but NOT on the JWT-protected port. Mux-mounted
	// handlers are served directly by ServeHTTP, bypassing the middleware
	// stack (CORS/JWT/rate-limit), so mounting /health here would expose an
	// unauthenticated endpoint (uptime, head block, peer count) on the
	// authenticated listener whose entire purpose is JWT. A non-empty
	// jwtSecret marks that listener; only the public server (empty secret)
	// gets the health endpoint.
	if len(config.jwtSecret) == 0 {
		h.mux.Handle("/health", newHealthHandler(h.healthProvider))
		h.handlerNames["/health"] = "health check"
	}
	return nil
}

func (h *httpServer) disableRPC() bool {
	handler := h.httpHandler.Load().(*rpcHandler)
	if handler != nil {
		h.httpHandler.Store((*rpcHandler)(nil))
		handler.server.Stop()
	}
	return handler != nil
}

func (h *httpServer) rpcAllowed() bool {
	return h.httpHandler.Load().(*rpcHandler) != nil
}

// wsAllowed returns true when JSON-RPC over WebSocket is enabled.
func (h *httpServer) wsAllowed() bool {
	return h.wsHandler.Load().(*rpcHandler) != nil
}

func NewHTTPHandlerStack(srv http.Handler, cors []string, vhosts []string, jwtSecret []byte, rl *jsonrpc.RateLimiter) http.Handler {
	// Wrap the CORS-handler within a host-handler
	handler := newCorsHandler(srv, cors)
	handler = newVHostHandler(vhosts, handler)
	if len(jwtSecret) != 0 {
		handler = newJWTHandler(jwtSecret, handler)
	}
	// Apply rate limiting before gzip (reject early to save resources)
	if rl != nil {
		handler = jsonrpc.RateLimitMiddleware(rl, handler)
	}
	return newGzipHandler(handler)
}

// NewWSHandlerStack returns a wrapped ws-related handler. The rate limiter (when
// set) is applied to the WS upgrade request so a client cannot open WebSocket
// connections at an unbounded per-IP rate — previously WS bypassed the limiter
// entirely (only the HTTP path was rate-limited).
func NewWSHandlerStack(srv http.Handler, jwtSecret []byte, rl *jsonrpc.RateLimiter) http.Handler {
	handler := srv
	if len(jwtSecret) != 0 {
		handler = newJWTHandler(jwtSecret, handler)
	}
	if rl != nil {
		handler = jsonrpc.RateLimitMiddleware(rl, handler)
	}
	return handler
}

func newCorsHandler(srv http.Handler, allowedOrigins []string) http.Handler {
	// disable CORS support if user has not specified a custom CORS configuration
	if len(allowedOrigins) == 0 {
		return srv
	}
	c := cors.New(cors.Options{
		AllowedOrigins: allowedOrigins,
		AllowedMethods: []string{http.MethodPost, http.MethodGet},
		AllowedHeaders: []string{"*"},
		MaxAge:         600,
	})
	return c.Handler(srv)
}

type virtualHostHandler struct {
	vhosts map[string]struct{}
	next   http.Handler
}

func newVHostHandler(vhosts []string, next http.Handler) http.Handler {
	vhostMap := make(map[string]struct{})
	for _, allowedHost := range vhosts {
		vhostMap[strings.ToLower(allowedHost)] = struct{}{}
	}
	return &virtualHostHandler{vhostMap, next}
}

func (h *virtualHostHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// if r.Host is not set, we can continue serving since a browser would set the Host header
	if r.Host == "" {
		h.next.ServeHTTP(w, r)
		return
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		// Either invalid (too many colons) or no port specified
		host = r.Host
	}
	if ipAddr := net.ParseIP(host); ipAddr != nil {
		// It's an IP address, we can serve that
		h.next.ServeHTTP(w, r)
		return
	}
	// Not an IP address, but a hostname. Need to validate
	if _, exist := h.vhosts["*"]; exist {
		h.next.ServeHTTP(w, r)
		return
	}
	if _, exist := h.vhosts[host]; exist {
		h.next.ServeHTTP(w, r)
		return
	}
	http.Error(w, "invalid host specified", http.StatusForbidden)
}

var gzPool = sync.Pool{
	New: func() interface{} {
		return gzip.NewWriter(io.Discard)
	},
}

// gzipMinSize is the response size below which compressing costs more than it
// saves. Even from a pool, handing a response to gzip runs
// flate.(*compressor).reset, which memclears the deflate window and hash
// tables -- hundreds of kilobytes of zeroing for a response that is often
// smaller than its own HTTP headers. A JSON-RPC reply to
// eth_sendRawTransaction is a 66-byte hash, and Go's http.Client sends
// "Accept-Encoding: gzip" by default, so every such call took that cost: under
// a submission-heavy load it was 19.5% of a node's CPU, more than the
// transaction pool and the EVM combined.
//
// One MTU: below it the compressed reply still occupies one packet, so there
// is nothing left to win.
const gzipMinSize = 1400

// gzipResponseWriter compresses only once the response has proven large enough
// to be worth it. Until then the body is held in a buffer, and if the handler
// finishes below the threshold it is written through untouched -- with no
// Content-Encoding header, which is why the decision cannot be made up front.
type gzipResponseWriter struct {
	http.ResponseWriter

	buf    []byte
	gz     *gzip.Writer // non-nil once the threshold was crossed
	status int
	wrote  bool // response header already sent
}

func (w *gzipResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

// start sends the response header, declaring gzip only when compressing.
func (w *gzipResponseWriter) start(compressed bool) {
	if w.wrote {
		return
	}
	w.wrote = true
	if compressed {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Del("Content-Length")
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.ResponseWriter.WriteHeader(w.status)
}

func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	if w.gz != nil {
		return w.gz.Write(b)
	}
	if len(w.buf)+len(b) < gzipMinSize {
		w.buf = append(w.buf, b...)
		return len(b), nil
	}
	// Threshold crossed: switch to compressing, replaying what was buffered.
	w.gz = gzPool.Get().(*gzip.Writer)
	w.start(true)
	w.gz.Reset(w.ResponseWriter)
	if len(w.buf) > 0 {
		if _, err := w.gz.Write(w.buf); err != nil {
			return 0, err
		}
		w.buf = w.buf[:0]
	}
	return w.gz.Write(b)
}

// Flush forces the pending decision, so a handler that flushes mid-response
// (streaming, chunked replies) is not held in the buffer.
func (w *gzipResponseWriter) Flush() {
	if w.gz != nil {
		_ = w.gz.Flush()
	} else {
		w.start(false)
		if len(w.buf) > 0 {
			_, _ = w.ResponseWriter.Write(w.buf)
			w.buf = w.buf[:0]
		}
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// finish completes the response and releases the compressor.
func (w *gzipResponseWriter) finish() {
	if w.gz != nil {
		_ = w.gz.Close()
		gzPool.Put(w.gz)
		w.gz = nil
		return
	}
	w.start(false)
	if len(w.buf) > 0 {
		_, _ = w.ResponseWriter.Write(w.buf)
		w.buf = nil
	}
}

func newGzipHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipResponseWriter{ResponseWriter: w, buf: make([]byte, 0, gzipMinSize)}
		defer gw.finish()
		next.ServeHTTP(gw, r)
	})
}

type ipcServer struct {
	endpoint string

	mu       sync.Mutex
	listener net.Listener
	srv      *jsonrpc.Server
}

func newIPCServer(config *conf.NodeConfig) *ipcServer {
	return &ipcServer{endpoint: ipcEndpoint(config.IPCPath, config.DataDir)}
}

// ipcEndpoint resolves the platform-specific IPC address. On Windows the
// transport is a named pipe, which npipe.Listen requires to be of the form
// \\.\pipe\<name>; the previous datadir/ipcpath join produced a filesystem
// path that npipe rejected with badAddr, so IPC was a silent no-op on every
// Windows node. Elsewhere a bare filename is placed under the datadir (a
// 0700 dir), matching geth's unix-socket convention.
func ipcEndpoint(ipcPath, datadir string) string {
	if runtime.GOOS == "windows" {
		if strings.HasPrefix(ipcPath, `\\.\pipe\`) {
			return ipcPath
		}
		return `\\.\pipe\` + filepath.Base(ipcPath)
	}
	if filepath.Base(ipcPath) == ipcPath {
		return filepath.Join(datadir, ipcPath)
	}
	return ipcPath
}

func (is *ipcServer) start(apis []jsonrpc.API) error {
	is.mu.Lock()
	defer is.mu.Unlock()

	if is.listener != nil {
		return nil // already running
	}
	listener, srv, err := jsonrpc.StartIPCEndpoint(is.endpoint, apis)
	if err != nil {
		log.Warn("IPC opening failed", "url", is.endpoint, "error", err)
		return err
	}
	log.Info("IPC endpoint opened", "url", is.endpoint)
	is.listener, is.srv = listener, srv
	return nil
}

func (is *ipcServer) stop() error {
	is.mu.Lock()
	defer is.mu.Unlock()

	if is.listener == nil {
		return nil // not running
	}
	err := is.listener.Close()
	is.srv.Stop()
	is.listener, is.srv = nil, nil
	log.Info("IPC endpoint closed", "url", is.endpoint)
	return err
}

func RegisterApisFromWhitelist(apis []jsonrpc.API, modules []string, srv *jsonrpc.Server, exposeAll bool) error {
	if bad, available := checkModuleAvailability(modules, apis); len(bad) > 0 {
		log.Error("Unavailable modules in HTTP API list", "unavailable", bad, "available", available)
	}
	whitelist := make(map[string]bool)
	for _, module := range modules {
		whitelist[module] = true
	}
	for _, api := range apis {
		_, always := api.Service.(*n42api.PQAPI)
		if exposeAll || always || whitelist[api.Namespace] {
			if err := srv.RegisterName(api.Namespace, api.Service); err != nil {
				return err
			}
		}
	}
	return nil
}
