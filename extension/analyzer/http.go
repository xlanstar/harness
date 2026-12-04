package analyzer

import (
	_ "embed"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
)

//go:embed ui.html
var page []byte

// Detail is a record with its messages, tools, sections and response
// resolved. An entry is nil when the Recorder no longer has it (a loaded log
// without it).
type Detail struct {
	Record   Record     `json:"record"`
	Messages []*Message `json:"messages"`
	Tools    []*Tool    `json:"tools"`
	Sections []*Section `json:"sections"`
	Response *Message   `json:"response,omitempty"`
}

// Detail returns the record with seq and the values it references.
func (r *Recorder) Detail(seq int64) (Detail, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i, ok := r.find(seq)
	if !ok {
		return Detail{}, false
	}
	rec := r.records[i]
	d := Detail{
		Record:   rec,
		Messages: resolve(r.messages, rec.Messages),
		Tools:    resolve(r.tools, rec.Tools),
		Sections: resolve(r.sections, rec.Sections),
	}
	if rec.Response != "" {
		d.Response = resolve(r.messages, []string{rec.Response})[0]
	}
	return d, true
}

func resolve[T poolValue](p pool[T], hashes []string) []*T {
	out := make([]*T, len(hashes))
	for i, h := range hashes {
		if v, ok := p.get(h); ok {
			out[i] = &v
		}
	}
	return out
}

// Handler serves the analysis page and its JSON API:
//
//	GET /                    the page
//	GET /api/records?after=N records after seq N, without message, tool and section hashes
//	    &scope=S             only those of scope S (empty S: those without a scope)
//	GET /api/records/{seq}   a Detail
//
// The page uses relative URLs, so it can be mounted under a prefix with
// http.StripPrefix (the prefix ending in "/"). It shows whole
// conversations: serve it on a trusted address only.
//
// Listening on loopback is not enough: through DNS rebinding, a web page
// in the user's browser reaches it under the page's own host name. So the
// Handler answers 403 Forbidden to requests whose Host is neither a
// loopback name (localhost, *.localhost, 127.0.0.0/8 or ::1, with any
// port) nor one of r.AllowedHosts.
func (r *Recorder) Handler() http.Handler {
	allowed := make(map[string]bool, len(r.AllowedHosts))
	for _, h := range r.AllowedHosts {
		allowed[hostName(h)] = true
	}
	mux := r.routes()
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		host := hostName(req.Host)
		if !isLoopbackHost(host) && !allowed[host] {
			http.Error(w, "analyzer: host not allowed", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, req)
	})
}

// hostName returns the host of a Host header or an AllowedHosts entry,
// without port, brackets, trailing dot or case.
func hostName(hostport string) string {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

func isLoopbackHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

func (r *Recorder) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	})
	mux.HandleFunc("GET /api/records", func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		var after int64
		if s := q.Get("after"); s != "" {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				http.Error(w, "bad after", http.StatusBadRequest)
				return
			}
			after = n
		}
		matches := func(Record) bool { return true }
		if q.Has("scope") {
			scope := q.Get("scope")
			matches = func(rec Record) bool { return rec.Scope == scope }
		}
		writeJSON(w, r.summariesAfter(after, matches))
	})
	mux.HandleFunc("GET /api/records/{seq}", func(w http.ResponseWriter, req *http.Request) {
		seq, err := strconv.ParseInt(req.PathValue("seq"), 10, 64)
		if err != nil {
			http.Error(w, "bad seq", http.StatusBadRequest)
			return
		}
		d, ok := r.Detail(seq)
		if !ok {
			http.NotFound(w, req)
			return
		}
		writeJSON(w, d)
	})
	return mux
}

// summariesAfter returns the records after seq that match, without their
// message, tool and section hashes.
func (r *Recorder) summariesAfter(seq int64, matches func(Record) bool) []Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Not find(seq+1): it overflows for the largest seq.
	i, isFound := r.find(seq)
	if isFound {
		i++
	}
	list := []Record{}
	for _, rec := range r.records[i:] {
		if !matches(rec) {
			continue
		}
		rec.Messages, rec.Tools, rec.Sections = nil, nil, nil
		list = append(list, rec)
	}
	return list
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v) // fails only when the client went away
}
