package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/sharat87/httpbun/ex"
	"github.com/sharat87/httpbun/response"
	"github.com/sharat87/httpbun/routes"
	"github.com/sharat87/httpbun/routes/llm/fake"
	"github.com/sharat87/httpbun/routes/responses"
	"github.com/sharat87/httpbun/server/spec"
)

type Server struct {
	*http.Server
	spec    spec.Spec
	routes  []ex.Route
	closeCh chan error

	// A semaphore with a slot for each request being handled, up to the spec's limit.
	inFlight chan struct{}

	// A semaphore with a slot for each request that can take long, like `/delay`, up to the spec's limit. Handlers take
	// a slot with ex.HoldLongSlot.
	longInFlight chan struct{}

	// The fake LLM, when --llm-scripts is set; nil otherwise.
	fake *fake.Fake

	// The JSON access log, with --log-format json; nil for upstream's text lines.
	logger *slog.Logger

	// The plain /healthz listener, with --health-bind.
	health *http.Server
}

// How long to wait for a client to send a request's headers, so slow clients can't hold connections open.
const readHeaderTimeout = 10 * time.Second

// How long to keep an idle keep-alive connection open.
const idleTimeout = 2 * time.Minute

// No WriteTimeout or ReadTimeout, since endpoints like `/delay`, `/drip`, `/sse` and the `/llm` streams legitimately
// take minutes. Those stop when the client goes away instead.

// New creates a server for the given spec, without starting it. It's an http.Handler, so it can also be used directly,
// like with httptest.NewServer. It panics on a configuration Open refuses.
func New(spec spec.Spec) *Server {
	server, err := Open(spec)
	if err != nil {
		panic(err)
	}
	return server
}

// Open is New, with an error for a configuration that cannot serve, like fake LLM scripts that do not load.
func Open(spec spec.Spec) (*Server, error) {
	if err := check(spec); err != nil {
		return nil, err
	}
	llm, err := fake.New(spec)
	if err != nil {
		return nil, err
	}
	server := &Server{
		Server: &http.Server{
			ReadHeaderTimeout: readHeaderTimeout,
			IdleTimeout:       idleTimeout,
		},
		spec:         spec,
		closeCh:      make(chan error, 1),
		inFlight:     make(chan struct{}, spec.MaxConcurrentRequestsLimit()),
		longInFlight: make(chan struct{}, spec.MaxLongRequestsLimit()),
		fake:         llm,
		logger:       NewLogger(spec, os.Stderr),
	}
	server.Handler = server

	if llm != nil {
		// On the fake's mTLS port, an echo would hand back the caller's Authorization header: LLM routes only.
		server.routes = routes.GetFakeLLMRoutes()
	} else if !spec.RootIsAny {
		// When root is any, we don't need the route handlers at all.
		server.routes = routes.GetRoutes()
	}

	return server, nil
}

// check refuses a configuration that would serve less safely than it says.
func check(s spec.Spec) error {
	// A client CA or half a key pair without TLS would serve plain http, with no client auth.
	if (s.TLSCertFile == "") != (s.TLSKeyFile == "") {
		return errors.New("--tls-cert and --tls-key go together")
	}
	if s.TLSClientCAFile != "" && s.TLSCertFile == "" {
		return errors.New("--tls-client-ca needs --tls-cert and --tls-key")
	}
	if s.LogFormat != "" && s.LogFormat != "text" && s.LogFormat != "json" {
		return fmt.Errorf("--log-format must be text or json, got %q", s.LogFormat)
	}
	// Both answer every path with the request's headers.
	if s.LLMScripts != "" && (s.RootIsAny || len(s.AnyHosts) > 0) {
		return errors.New("--llm-scripts cannot go with --root-is-any or --any-hosts")
	}
	return nil
}

// NewLogger is the JSON logger of --log-format json, or nil for text logs.
func NewLogger(spec spec.Spec, w io.Writer) *slog.Logger {
	if spec.LogFormat != "json" {
		return nil
	}
	return slog.New(slog.NewJSONHandler(w, nil)).With("service", "httpbun")
}

// SetLogOutput sends the JSON access log to w, for tests. It does nothing with text logs.
func (s *Server) SetLogOutput(w io.Writer) {
	s.logger = NewLogger(s.spec, w)
}

func StartNew(spec spec.Spec) Server {
	bindTarget := spec.BindTarget
	if bindTarget == "" {
		if spec.TLSCertFile != "" {
			bindTarget = ":443"
		} else {
			bindTarget = ":80"
		}
	}

	server, err := Open(spec)
	if err != nil {
		log.Fatalf("Error starting: %v", err)
	}
	server.Addr = bindTarget

	if spec.TLSCertFile != "" {
		if server.TLSConfig, err = TLSConfig(spec); err != nil {
			log.Fatalf("Error loading TLS files: %v", err)
		}
	}

	listener, err := net.Listen("tcp", bindTarget)
	if err != nil {
		log.Fatalf("Error listening on %q: %v", spec.BindTarget, err)
	}

	go func() {
		defer close(server.closeCh)
		if spec.TLSCertFile == "" {
			server.closeCh <- server.Serve(listener)
		} else {
			// The files are in TLSConfig, re-read on each handshake.
			server.closeCh <- server.ServeTLS(listener, "", "")
		}
	}()

	if spec.HealthBindTarget != "" {
		healthListener, err := net.Listen("tcp", spec.HealthBindTarget)
		if err != nil {
			log.Fatalf("Error listening on %q: %v", spec.HealthBindTarget, err)
		}
		server.health = &http.Server{Handler: HealthHandler(), ReadHeaderTimeout: readHeaderTimeout, IdleTimeout: idleTimeout}
		go func() {
			if err := server.health.Serve(healthListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Fatalf("Error serving health: %v", err)
			}
		}()
	}

	return *server
}

func (s Server) Wait() error {
	return <-s.closeCh
}

func (s Server) CloseAndWait() {
	if s.health != nil {
		_ = s.health.Close()
	}
	if s.Server != nil {
		ctx, cancelFunc := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelFunc()
		if err := s.Server.Shutdown(ctx); err != nil {
			log.Printf("Error shutting down server: %v", err)
			if err := s.Server.Close(); err != nil {
				log.Printf("Error closing server: %v", err)
			}
		}
	}
	log.Print(s.Wait())
}

func (s Server) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if s.fake != nil {
		req = req.WithContext(fake.WithFake(req.Context(), s.fake))
	}
	if s.logger != nil {
		recorder := &statusRecorder{ResponseWriter: w}
		w = recorder
		start := time.Now()
		// The path only: a query, the body and header values can carry content (personal-data.md).
		defer func() {
			s.logger.Info("request", "method", req.Method, "path", req.URL.Path, "status", recorder.code(),
				"duration_ms", time.Since(start).Milliseconds())
		}()
	}

	if !strings.HasPrefix(req.URL.Path, s.spec.PathPrefix) {
		http.NotFound(w, req)
		return
	}

	// Health checks skip the limit, so a busy server isn't seen as a dead one, and restarted.
	if strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, s.spec.PathPrefix), "/") != "/health" {
		select {
		case s.inFlight <- struct{}{}:
			defer func() { <-s.inFlight }()
		default:
			// Don't queue, since queued requests would use up memory too.
			s.logf("Busy, rejecting %s %s", req.Method, s.target(req))
			w.Header().Set("Retry-After", response.RetryAfterSeconds)
			http.Error(w, "Server is busy, please try again later.", http.StatusServiceUnavailable)
			return
		}
	}

	maxBodySize := s.spec.MaxBodySizeLimit()
	if req.ContentLength > maxBodySize {
		bodyTooLarge(w, maxBodySize)
		return
	}
	body := &limitedBody{ReadCloser: http.MaxBytesReader(w, req.Body, maxBodySize)}
	req.Body = body

	ex := ex.New(w, req, s.spec)
	ex.SetLongSlots(s.longInFlight)
	// Handlers stop when the client goes away, so this also frees the slot then. It runs after Finish, which is where
	// streaming responses are written.
	defer ex.ReleaseLongSlot()

	// A bug in a handler shouldn't look like a network error to the client, so respond with a 500 that says what
	// went wrong. If the handler already started the response, this can only log.
	defer func() {
		if r := recover(); r != nil {
			if r == http.ErrAbortHandler {
				panic(r)
			}
			s.logf("Panic handling %s %s: %v\n%s", req.Method, s.target(req), r, debug.Stack())
			http.Error(w, fmt.Sprintf("Internal server error: %v", r), http.StatusInternalServerError)
		}
	}()

	incomingIP := ex.FindIncomingIPAddress()
	if s.logger == nil {
		log.Printf(
			"From %s %s %s",
			incomingIP,
			req.Method,
			req.URL.String()[2:],
		)
	}

	var resp response.Response

	if s.spec.RootIsAny || s.spec.IsAnyHost(req.Host) {
		// Skip all route checking when root-is-any is enabled, or for any-hosts.
		info, err := responses.InfoJSON(ex)
		if err != nil {
			resp = response.BadRequest("%s", err.Error())
		} else {
			resp = response.Response{Body: info}
		}

	} else {
		found := false
		for _, route := range s.routes {
			if ex.MatchAndLoadFields(route.Pat) {
				resp = route.Fn(ex)
				found = true
				break
			}
		}
		if !found {
			if s.logger != nil {
				// The IP comes from a header the caller can set: the access line is enough.
				s.logf("NotFound %s %s", req.Method, s.target(req))
			} else {
				log.Printf("NotFound ip=%s %s %s", incomingIP, req.Method, req.URL.String())
			}
			http.NotFound(w, req)
			return
		}
	}

	// A handler that read a body without a Content-Length, past the limit, got an error, and made a response for that.
	// Whatever the error looked like to the handler, the client should know the body was too large.
	if body.tooLarge && resp.Status != http.StatusRequestEntityTooLarge {
		bodyTooLarge(w, maxBodySize)
		return
	}

	ex.Finish(resp)
}

func bodyTooLarge(w http.ResponseWriter, limit int64) {
	http.Error(w, fmt.Sprintf("Request body is too large, the limit is %d bytes.", limit), http.StatusRequestEntityTooLarge)
}

// limitedBody is a request body from http.MaxBytesReader, that remembers if a read failed for being over the limit.
type limitedBody struct {
	io.ReadCloser
	tooLarge bool
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		b.tooLarge = true
	}
	return n, err
}

// logf logs a line, through the JSON logger when there is one.
func (s Server) logf(message string, args ...any) {
	if s.logger != nil {
		s.logger.Info(fmt.Sprintf(message, args...))
		return
	}
	log.Printf(message, args...)
}

// target is what a log line names the request by: the path alone in JSON logs, which leave content out.
func (s Server) target(req *http.Request) string {
	if s.logger != nil {
		return req.URL.Path
	}
	return req.URL.String()
}

// statusRecorder remembers the status of a response, for the access log. It flushes, for streams.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func (r *statusRecorder) code() int {
	if r.status == 0 {
		return http.StatusOK
	}
	return r.status
}

// HealthHandler serves `/healthz` alone, for the plain --health-bind listener.
func HealthHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "ok\n")
	})
	return mux
}
