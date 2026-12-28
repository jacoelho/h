package h_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jacoelho/h"
)

func ExampleConfig_onRequest() {
	upper := [...]time.Duration{10 * time.Millisecond, 100 * time.Millisecond, time.Second}
	type counters struct {
		requests atomic.Uint64
		latency  [len(upper) + 1]atomic.Uint64
	}
	byRoute := map[h.Route]*counters{{}: {}}
	r, err := h.New(h.Config{
		OnRequest: func(s h.RequestStats) {
			c := byRoute[s.Route]
			c.requests.Add(1)
			bucket, _ := slices.BinarySearch(upper[:], s.Duration)
			c.latency[bucket].Add(1)
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	r.Handle("GET", "/orders/{id}", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusNoContent)
		return nil
	})

	routes, err := r.Routes()
	if err != nil {
		log.Fatal(err)
	}
	for _, route := range routes {
		byRoute[route] = new(counters)
	}
	handler, err := r.Handler()
	if err != nil {
		log.Fatal(err)
	}

	var wg sync.WaitGroup
	for _, path := range []string{"/orders/1", "/orders/2", "/missing"} {
		wg.Go(func() {
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(context.Background(), "GET", path, http.NoBody))
		})
	}
	wg.Wait()
	for _, route := range routes {
		fmt.Println(route.Method, route.Pattern, byRoute[route].requests.Load())
	}
	fmt.Println("unmatched", byRoute[h.Route{}].requests.Load())
	// Output:
	// GET /orders/{id} 2
	// unmatched 1
}
