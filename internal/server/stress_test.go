//go:build stress

package server

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arkan/llm-pico/internal/config"
	"github.com/arkan/llm-pico/internal/providers"
	"github.com/arkan/llm-pico/internal/proxy"
)

var stressChatBody = []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)

func stressLoad(t *testing.T) (workers, perWorker int) {
	t.Helper()
	workers, perWorker = 100, 30
	if v := os.Getenv("PICO_STRESS_WORKERS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			workers = n
		}
	}
	if v := os.Getenv("PICO_STRESS_REQUESTS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			perWorker = n
		}
	}
	return workers, perWorker
}

func stressClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		MaxIdleConns:        1000,
		MaxIdleConnsPerHost: 1000,
		IdleConnTimeout:     30 * time.Second,
	}}
}

func stressHTTPServer(t *testing.T, entries ...config.ModelEntry) (*httptest.Server, *http.Client) {
	t.Helper()
	cfg := &config.Config{
		ProxyKeys: []string{"sk-test"},
		ModelList: entries,
	}
	svc := proxy.NewService(cfg, providers.NewRegistry(nil), slog.New(slog.DiscardHandler))
	httpSrv := httptest.NewServer(New(Options{
		Proxy:        svc,
		Logger:       slog.New(slog.DiscardHandler),
		MaxBodyBytes: 1 << 20,
	}))
	t.Cleanup(httpSrv.Close)
	return httpSrv, stressClient()
}

func stressNoLeak(t *testing.T, before int, client *http.Client) {
	t.Helper()
	// Idle keep-alives belong to the test client, not to the proxy under test.
	client.CloseIdleConnections()
	time.Sleep(200 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+100 {
		t.Errorf("goroutines rose from %d to %d", before, after)
	}
}

func stressChatEntry(base, key string) config.ModelEntry {
	retries := 0
	return config.ModelEntry{
		ModelName: "m",
		Kind:      config.KindChat,
		Provider:  key,
		Retries:   &retries,
		ModelParams: config.ModelParams{
			Model: "m", APIKey: key, APIBase: base,
		},
	}
}

func TestStressConcurrentChat(t *testing.T) {
	var upstreamHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`))
	}))
	defer upstream.Close()

	srv, client := stressHTTPServer(t, stressChatEntry(upstream.URL, "key"))
	before := runtime.NumGoroutine()
	workers, perWorker := stressLoad(t)
	total := workers * perWorker

	var ok, bad atomic.Int64
	errs := make(chan string, 16)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewReader(stressChatBody))
				if err != nil {
					reportStressErr(errs, err)
					continue
				}
				req.Header.Set("Authorization", "Bearer sk-test")
				req.Header.Set("Content-Type", "application/json")
				resp, err := client.Do(req)
				if err != nil {
					reportStressErr(errs, err)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					ok.Add(1)
				} else {
					bad.Add(1)
					reportStressErr(errs, fmt.Errorf("status %d", resp.StatusCode))
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if ok.Load() != int64(total) || bad.Load() != 0 {
		t.Fatalf("responses: ok=%d bad=%d, want %d and 0", ok.Load(), bad.Load(), total)
	}
	if hits := upstreamHits.Load(); hits != int64(total) {
		t.Errorf("upstream hits = %d, want %d", hits, total)
	}
	stressNoLeak(t, before, client)
}

func TestStress429Failover(t *testing.T) {
	var aHits, bHits atomic.Int64
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"quota exhausted"}}`))
	}))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"total_tokens":5}}`))
	}))
	defer b.Close()

	srv, client := stressHTTPServer(t,
		stressChatEntry(a.URL, "key-a"),
		stressChatEntry(b.URL, "key-b"),
	)
	before := runtime.NumGoroutine()
	workers, perWorker := stressLoad(t)
	total := workers * perWorker

	var ok, bad atomic.Int64
	errs := make(chan string, 16)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewReader(stressChatBody))
				if err != nil {
					reportStressErr(errs, err)
					continue
				}
				req.Header.Set("Authorization", "Bearer sk-test")
				req.Header.Set("Content-Type", "application/json")
				resp, err := client.Do(req)
				if err != nil {
					reportStressErr(errs, err)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					ok.Add(1)
				} else {
					bad.Add(1)
					reportStressErr(errs, fmt.Errorf("status %d", resp.StatusCode))
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if ok.Load() != int64(total) || bad.Load() != 0 {
		t.Fatalf("responses: ok=%d bad=%d, want %d and 0", ok.Load(), bad.Load(), total)
	}
	if aHits.Load() >= int64(total) {
		t.Errorf("failing slot took %d hits, want cooldown to reduce it below %d", aHits.Load(), total)
	}
	if bHits.Load() != int64(total) {
		t.Errorf("healthy slot took %d hits, want %d", bHits.Load(), total)
	}
	stressNoLeak(t, before, client)
}

func TestStressStreamingLoad(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 20; i++ {
			_, _ = fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"content":"x"}}]}`)
			_, _ = fmt.Fprintln(w)
		}
		_, _ = fmt.Fprintln(w, "data: [DONE]")
	}))
	defer upstream.Close()

	srv, client := stressHTTPServer(t, stressChatEntry(upstream.URL, "key"))
	before := runtime.NumGoroutine()
	workers, _ := stressLoad(t)
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`)

	var ok, bad atomic.Int64
	errs := make(chan string, 16)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewReader(body))
			if err != nil {
				reportStressErr(errs, err)
				return
			}
			req.Header.Set("Authorization", "Bearer sk-test")
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err != nil {
				reportStressErr(errs, err)
				return
			}
			payload, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				reportStressErr(errs, err)
				return
			}
			if resp.StatusCode == http.StatusOK && bytes.Contains(payload, []byte("data: [DONE]")) {
				ok.Add(1)
			} else {
				bad.Add(1)
				reportStressErr(errs, fmt.Errorf("stream status %d", resp.StatusCode))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if ok.Load() != int64(workers) || bad.Load() != 0 {
		t.Fatalf("streams: ok=%d bad=%d, want %d and 0", ok.Load(), bad.Load(), workers)
	}
	stressNoLeak(t, before, client)
}

func reportStressErr(errs chan<- string, err error) {
	select {
	case errs <- err.Error():
	default:
	}
}
