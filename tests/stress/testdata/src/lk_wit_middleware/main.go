// WITNESS: race
//
// A handler struct registered through a standard decorator (http.StripPrefix). The registered value
// is the decorator's result, so ServeHTTP's receiver write is never checked, and concurrent
// requests race on it. RULES.md (SAFE008) covers any net/http.Handler.
package main

import (
	"log"
	"net/http"
	"net/http/httptest"
	"sync"
)

const clients = 8

// inHandler holds every request until all of them are in the handler, so no two of the writes below
// are ordered and the race detector convicts every run, not only those where requests overlap.
var inHandler sync.WaitGroup

type Stats struct{ served int }

func (s *Stats) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	inHandler.Done()
	inHandler.Wait()
	s.served++ // HIT(SAFE008): every request shares the receiver
	w.WriteHeader(http.StatusNoContent)
}

func main() {
	mux := http.NewServeMux()
	mux.Handle("/api/", http.StripPrefix("/api", &Stats{}))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	url := srv.URL + "/api/x"
	inHandler.Add(clients)
	var wg sync.WaitGroup
	for range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Get(url)
			if err != nil {
				log.Fatal(err)
			}
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()
}
