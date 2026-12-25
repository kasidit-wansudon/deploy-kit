package deployer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestHealthCheck(t *testing.T) {
	var asked atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/late", func(w http.ResponseWriter, _ *http.Request) {
		if asked.Add(1) < 3 {
			w.WriteHeader(502)
		}
	})
	mux.HandleFunc("/hang-once", func(_ http.ResponseWriter, r *http.Request) {
		if asked.Add(1) == 1 {
			<-r.Context().Done()
		}
	})
	mux.HandleFunc("/hang", func(_ http.ResponseWriter, r *http.Request) { asked.Add(1); <-r.Context().Done() })
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) { asked.Add(1); http.Redirect(w, r, "/fine", 302) })
	mux.HandleFunc("/fine", func(http.ResponseWriter, *http.Request) {})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for _, tc := range []struct {
		path  string
		asked int32
		fails string
	}{
		{"/late", 3, ""},
		{"/hang-once", 2, ""},
		{"/hang", 4, "failed 4 times"},
		{"/moved", 4, "status 302 instead of 200"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			asked.Store(0)
			h := &HealthCheck{URL: srv.URL + tc.path, ExpectStatus: 200, Timeout: 1200 * time.Millisecond, Retries: 4}
			start := time.Now()
			err := h.wait(context.Background(), "", "")
			if tc.fails == "" && err != nil {
				t.Error(err)
			}
			if tc.fails != "" {
				wantError(t, err, tc.fails)
			}
			if asked.Load() != tc.asked {
				t.Errorf("asked %d times, want %d", asked.Load(), tc.asked)
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("took %s with a timeout of 1.2s", took)
			}
		})
	}
}
