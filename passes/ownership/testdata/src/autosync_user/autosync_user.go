package autosync_user

import (
	"net/http"

	"autosync"
)

// Using an exported verified //gosree:autosync type from another package should be clean
// across goroutine transfers, channel sends, and HTTP handlers via AutoSyncFact.
func useImported(s *autosync.ValidServer, c *autosync.RWMutexCache, ch chan *autosync.ValidServer) {
	go func() {
		s.Record("imported")
		_ = c.Get("k")
	}()
	ch <- s
	s.Record("after")
	http.HandleFunc("/imported", s.Handle)
	http.HandleFunc("/imported-closure", func(w http.ResponseWriter, r *http.Request) {
		s.Record("req")
		c.Set("k", 2)
	})
}
