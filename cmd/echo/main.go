// echo is the demo workload — not part of the platform, just something for the
// operator to deploy and the activator to wake. It's a static Go binary that
// serves a tiny response and a /healthz, writes nothing to disk (so it's happy
// on a read-only root filesystem), and runs fine as non-root. In other words,
// it's a well-behaved citizen of the paved road plinth builds, which is exactly
// what makes it a useful thing to point a sample App at.
package main

import (
	"log/slog"
	"net/http"
	"os"
	"time"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	addr := env("LISTEN_ADDR", ":8080")
	host, _ := os.Hostname()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// The pod name is handy in a demo: hit a scaled-to-zero service, watch a
		// new pod come up, and see its name change in the response.
		log.Info("served", "path", r.URL.Path, "pod", host)
		_, _ = w.Write([]byte("hello from " + host + "\n"))
	})

	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Info("echo listening", "addr", addr, "pod", host)
	if err := srv.ListenAndServe(); err != nil {
		log.Error("server failed", "err", err)
		os.Exit(1)
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
