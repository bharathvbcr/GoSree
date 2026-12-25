// WITNESS: race
//
// The most common production handler shape: a factory returns the handler closure and the caller
// registers the call's result. handlerRoots does not resolve a call result, so the closure's write
// to its captured counter is never checked, and two concurrent requests race on it.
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

func countingHandler() http.HandlerFunc {
	hits := 0
	return func(w http.ResponseWriter, _ *http.Request) {
		inHandler.Done()
		inHandler.Wait()
		hits++ // HIT(SAFE008): every request runs this closure and shares hits
		w.WriteHeader(http.StatusNoContent)
	}
}

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", countingHandler())
	srv := httptest.NewServer(mux)
	defer srv.Close()
	url := srv.URL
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
