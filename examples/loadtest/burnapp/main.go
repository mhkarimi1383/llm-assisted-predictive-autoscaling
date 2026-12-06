// Minimal HTTP service for autoscaling load tests (v2 — realistic mix).
//
// GET /burn burns CPU for a randomly weighted duration and, on "heavy"
// requests, transiently holds a memory buffer — simulating a traffic mix
// of light/medium/heavy requests instead of a uniform cost.
//   60 % light:  ~20 ms CPU
//   30 % medium: ~50 ms CPU
//   10 % heavy:  ~200 ms CPU + transient 48 MiB allocation
// GET /healthz returns immediately (readiness probe).
package main

import (
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"time"
)

var sink float64

func burn(ms int64, holdMB int) {
	deadline := time.Now().Add(time.Duration(ms) * time.Millisecond)
	x := 1.0
	var buf []byte
	if holdMB > 0 {
		buf = make([]byte, holdMB<<20)
		for i := range buf {
			buf[i] = byte(i)
		}
		defer func() { sink = float64(buf[len(buf)-1]) }()
	}
	for time.Now().Before(deadline) {
		for i := 0; i < 20000; i++ {
			x += math.Sqrt(x) * math.Pi
		}
	}
	sink = x
}

func burnHandler(w http.ResponseWriter, r *http.Request) {
	roll := rand.Intn(100)
	var ms int64
	var hold int
	switch {
	case roll < 10: // heavy
		ms, hold = 200, 48
	case roll < 40: // medium
		ms = 50
	default: // light
		ms = 20
	}
	burn(ms, hold)
	fmt.Fprint(w, "ok")
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	fmt.Fprint(w, "healthy")
}

func main() {
	port := "8080"
	if v := os.Getenv("PORT"); v != "" {
		port = v
	}
	_ = strconv.Itoa(0) // keep strconv import stable
	http.HandleFunc("/burn", burnHandler)
	http.HandleFunc("/healthz", healthHandler)
	http.ListenAndServe(":"+port, nil)
}
