// billsplit: a mobile-friendly bill splitting web app. Upload a receipt photo,
// a vision LLM extracts the line items in the background (see extract.go),
// and the browser UI lets the group drag items onto people.
//
// Usage:
//
//	go run . -addr :8080            # API key from $DEEPINFRA_API_KEY or ./key
package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

const (
	maxUpload = 25 << 20
	jobTTL    = 6 * time.Hour
)

type jobStatus string

const (
	statusProcessing jobStatus = "processing"
	statusDone       jobStatus = "done"
	statusError      jobStatus = "error"
)

type job struct {
	ID      string    `json:"id"`
	Status  jobStatus `json:"status"`
	Error   string    `json:"error,omitempty"`
	Result  *Result   `json:"result,omitempty"`
	Created time.Time `json:"created"`
}

type server struct {
	cfg     config
	client  *http.Client
	sem     chan struct{}
	limiter *limiter // uploads per X-Forwarded-For IP; nil = unlimited
	process func(ctx context.Context, name string, img []byte) Result

	mu   sync.Mutex
	jobs map[string]*job
}

func newServer(cfg config, client *http.Client, workers int) *server {
	s := &server{
		cfg:    cfg,
		client: client,
		sem:    make(chan struct{}, max(1, workers)),
		jobs:   map[string]*job{},
	}
	s.process = func(ctx context.Context, name string, img []byte) Result {
		return processImage(ctx, s.client, s.cfg, name, img)
	}
	return s
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/receipts", s.handleUpload)
	mux.HandleFunc("GET /api/receipts/{id}", s.handleGet)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	static, _ := fs.Sub(webFS, "web")
	fileServer := http.FileServer(http.FS(static))
	mux.Handle("GET /", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		fileServer.ServeHTTP(w, r)
	}))
	return logRequests(mux)
}

func (s *server) handleUpload(w http.ResponseWriter, r *http.Request) {
	// Rate limit by X-Forwarded-For only; requests without it are exempt.
	// The slot is reserved before reading the body (so a limited client can't
	// make us read 25 MB) and given back if the upload turns out invalid.
	ip, xff, limited := clientIP(r)
	var slot time.Time
	if limited {
		at, retry, ok := s.limiter.reserve(ip)
		if !ok {
			mins := int(retry.Minutes()) + 1
			slog.Warn("rate limited", "ip", ip, "xff", xff, "limit", s.limiter.limit,
				"window", s.limiter.window.String(), "retry_after_s", int(retry.Seconds())+1)
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			writeErr(w, http.StatusTooManyRequests, fmt.Sprintf(
				"You've reached the limit of %d bill%s per %s. Please try again in %d minute%s.",
				s.limiter.limit, plural(s.limiter.limit), humanWindow(s.limiter.window), mins, plural(mins)))
			return
		}
		slot = at
	}
	fail := func(code int, msg string) {
		if limited {
			s.limiter.release(ip, slot)
		}
		writeErr(w, code, msg)
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxUpload+1<<20)
	file, hdr, err := r.FormFile("image")
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			fail(http.StatusRequestEntityTooLarge, "image is too large (max 25 MB)")
			return
		}
		fail(http.StatusBadRequest, "expected a multipart form with an 'image' file")
		return
	}
	defer file.Close()
	img, err := io.ReadAll(io.LimitReader(file, maxUpload+1))
	if err != nil {
		fail(http.StatusBadRequest, "could not read upload")
		return
	}
	if len(img) > maxUpload {
		fail(http.StatusRequestEntityTooLarge, "image is too large (max 25 MB)")
		return
	}
	if mime := http.DetectContentType(img); !strings.HasPrefix(mime, "image/") {
		fail(http.StatusUnsupportedMediaType, "that file doesn't look like an image (JPEG, PNG or WebP please)")
		return
	}

	j := &job{ID: newID(), Status: statusProcessing, Created: time.Now()}
	s.mu.Lock()
	s.jobs[j.ID] = j
	s.mu.Unlock()
	slog.Info("job started", "job", j.ID, "file", hdr.Filename, "bytes", len(img), "ip", ip, "xff", xff, "rate_limited", limited)

	go s.run(j.ID, hdr.Filename, img)

	writeJSON(w, http.StatusAccepted, s.snapshot(j.ID))
}

func (s *server) run(id, name string, img []byte) {
	s.sem <- struct{}{}
	defer func() { <-s.sem }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	res := s.process(ctx, name, img)

	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil {
		return
	}
	if res.Receipt == nil {
		j.Status = statusError
		j.Error = res.Error
		if j.Error == "" {
			j.Error = "the model returned no usable result"
		}
	} else {
		j.Status = statusDone
	}
	j.Result = &res
	slog.Info("job finished", "job", id, "status", j.Status, "attempts", res.Attempts,
		"latency_ms", res.LatencyMS, "cost_usd", res.CostUSD, "issues", res.ValidationIssues)
}

func (s *server) handleGet(w http.ResponseWriter, r *http.Request) {
	j := s.snapshot(r.PathValue("id"))
	if j == nil {
		writeErr(w, http.StatusNotFound, "unknown or expired receipt")
		return
	}
	writeJSON(w, http.StatusOK, j)
}

// snapshot returns a copy of the job that's safe to serialize without the lock.
func (s *server) snapshot(id string) *job {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return nil
	}
	c := *j
	return &c
}

func (s *server) gcLoop(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.limiter.gc()
			s.mu.Lock()
			for id, j := range s.jobs {
				if time.Since(j.Created) > jobTTL {
					delete(s.jobs, id)
				}
			}
			s.mu.Unlock()
		}
	}
}

// ---------- helpers ----------

func humanWindow(d time.Duration) string {
	if d == time.Hour {
		return "hour"
	}
	return d.String()
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: 200}
		next.ServeHTTP(rec, r)
		if strings.HasPrefix(r.URL.Path, "/api/") {
			ip, xff, _ := clientIP(r)
			slog.Info("http", "method", r.Method, "path", r.URL.Path, "status", rec.code,
				"ms", time.Since(start).Milliseconds(), "ip", ip, "xff", xff)
		}
	})
}

func loadAPIKey(envName, keyFile string) string {
	if k := strings.TrimSpace(os.Getenv(envName)); k != "" {
		return k
	}
	if keyFile != "" {
		if b, err := os.ReadFile(keyFile); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}

func main() {
	var cfg config
	var addr, keyFile, mockFile string
	var mockDelay time.Duration
	var workers int
	flag.StringVar(&addr, "addr", ":8080", "listen address")
	flag.StringVar(&cfg.Endpoint, "endpoint", "https://api.deepinfra.com/v1/openai/chat/completions", "OpenAI-compatible chat completions URL")
	flag.StringVar(&cfg.Model, "model", "Qwen/Qwen3.5-397B-A17B", "model ID")
	effort, ok := os.LookupEnv("REASONING_EFFORT")
	if !ok {
		effort = "none"
	}
	flag.StringVar(&cfg.ReasoningEffort, "reasoning-effort", effort, `reasoning_effort sent to the model: none (thinking off), low, medium, high; "" = omit (model default). Default comes from $REASONING_EFFORT if set`)
	flag.IntVar(&cfg.MaxTokens, "max-tokens", 8192, "max output tokens (the line format needs ~40 per receipt line)")
	flag.DurationVar(&cfg.Timeout, "timeout", 240*time.Second, "per-request timeout")
	flag.IntVar(&cfg.MaxRetries, "retries", 1, "retries with validation feedback when arithmetic doesn't add up")
	flag.Float64Var(&cfg.PriceIn, "price-in", 0.45, "USD per 1M input tokens (for cost estimate)")
	flag.Float64Var(&cfg.PriceOut, "price-out", 3.00, "USD per 1M output tokens (for cost estimate)")
	flag.IntVar(&workers, "j", 4, "max receipts processed at once")
	flag.IntVar(&cfg.Hedge, "hedge", 2, "parallel identical requests on the first attempt; the first valid answer wins (1 = off)")
	apiKeyEnv := flag.String("key-env", "DEEPINFRA_API_KEY", "env var holding the API key")
	flag.StringVar(&keyFile, "key-file", "key", "file holding the API key (used when the env var is empty)")
	rateLimit := flag.Int("rate-limit", 5, "max bills per X-Forwarded-For IP per -rate-window (0 = off); requests without the header are exempt")
	rateWindow := flag.Duration("rate-window", time.Hour, "rate limit window")
	flag.StringVar(&mockFile, "mock", "", "dev/demo: skip the model and answer every upload with this receipt JSON (e.g. testdata/mock_restaurant.json)")
	flag.DurationVar(&mockDelay, "mock-delay", 8*time.Second, "simulated processing time with -mock")
	flag.Parse()

	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))

	cfg.APIKey = loadAPIKey(*apiKeyEnv, keyFile)
	if cfg.APIKey == "" && mockFile == "" {
		slog.Error("missing API key", "env", *apiKeyEnv, "key_file", keyFile)
		os.Exit(2)
	}

	s := newServer(cfg, &http.Client{Timeout: cfg.Timeout}, workers)
	s.limiter = newLimiter(*rateLimit, *rateWindow)
	if mockFile != "" {
		raw, err := os.ReadFile(mockFile)
		if err != nil {
			slog.Error("read mock", "err", err)
			os.Exit(2)
		}
		var rc Receipt
		if err := json.Unmarshal(raw, &rc); err != nil {
			slog.Error("parse mock", "err", err)
			os.Exit(2)
		}
		slog.Warn("MOCK MODE: uploads are not sent to the model", "file", mockFile)
		s.process = func(ctx context.Context, name string, _ []byte) Result {
			select {
			case <-time.After(mockDelay):
			case <-ctx.Done():
			}
			r := rc
			return Result{File: name, OK: true, Receipt: &r, ValidationIssues: validate(&r), Attempts: 1}
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go s.gcLoop(ctx)

	srv := &http.Server{Addr: addr, Handler: s.routes(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shCtx)
	}()
	slog.Info("listening", "addr", addr, "model", cfg.Model, "rate_limit", *rateLimit, "rate_window", rateWindow.String())
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server failed", "err", err)
		os.Exit(1)
	}
}
