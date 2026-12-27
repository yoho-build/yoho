// Tiny HTTP backend for the Caddy end-to-end test.
package main

import (
	"fmt"
	"net/http"
	"os"
	"time"
)

func main() {
	addr := ":8080"
	if len(os.Args) > 1 {
		addr = os.Args[1]
	}
	http.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * time.Second)
		fmt.Fprint(w, "OK")
	})
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/up" || r.URL.Path == "/" {
			fmt.Fprintf(w, "OK %s", r.Header.Get("X-Forwarded-Proto"))
			return
		}
		http.NotFound(w, r)
	})
	if err := http.ListenAndServe(addr, nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
