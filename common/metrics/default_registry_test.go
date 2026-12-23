package prometheus

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	prom "github.com/prometheus/client_golang/prometheus"
)

// A metric of the client library's default registry (promauto) is served, and a
// name that two sources have is served once.
func TestHandlerServesTheDefaultRegistry(t *testing.T) {
	c := prom.NewCounter(prom.CounterOpts{Name: "n42_test_default_registry_total", Help: "A test counter."})
	if err := prom.Register(c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { prom.Unregister(c) })
	c.Add(3)
	GetOrCreateGaugeFunc("go_goroutines", func() float64 { return 1 })
	GetOrCreateCounter("n42_test_default_registry_total").Set(5)
	srv := httptest.NewServer(Handler(DefaultRegistry))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(body), "\nn42_test_default_registry_total 3\n"); n != 1 {
		t.Fatalf("the counter is served %d times, want once", n)
	}
	seen := make(map[string]struct{})
	for _, line := range strings.Split(string(body), "\n") {
		if line == "" || line[0] == '#' {
			continue
		}
		series := line[:strings.LastIndexByte(line, ' ')]
		if _, dup := seen[series]; dup {
			t.Errorf("series %s is served twice", series)
		}
		seen[series] = struct{}{}
	}
}
