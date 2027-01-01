package serve

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/ptudor/navlistener/internal/identity"
)

type connectionContextKey struct{}

// A policy reset closes transports with in-flight responses for that audience.
// Closing a socket interrupts blocked writes without making ingest wait for a
// slow consumer. Bytes already accepted by the transport before Close cannot
// be retracted. An incomplete response is retried in the new epoch by clients.
type responseDelivery struct {
	server     *Server
	ctx        context.Context
	head       bool
	view       requestView
	audience   string
	generation uint64
	connection net.Conn
	obsolete   atomic.Bool
}

func connectionContext(ctx context.Context, connection net.Conn) context.Context {
	return context.WithValue(ctx, connectionContextKey{}, connection)
}

func (s *Server) beginDelivery(r *http.Request, view requestView) *responseDelivery {
	selected := view.audience
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	generation, _ := s.policyEpochs.Current(selected.Key())
	connection, _ := r.Context().Value(connectionContextKey{}).(net.Conn)
	d := &responseDelivery{server: s, ctx: r.Context(), head: r.Method == http.MethodHead, view: view, audience: selected.Key(), generation: generation, connection: connection}
	if s.deliveries == nil {
		s.deliveries = make(map[*responseDelivery]struct{})
	}
	s.deliveries[d] = struct{}{}
	return d
}

func (d *responseDelivery) current() bool {
	generation, _ := d.server.policyEpochs.Current(d.audience)
	return !d.obsolete.Load() && generation == d.generation
}

func (d *responseDelivery) finish() {
	d.server.deliveryMu.Lock()
	delete(d.server.deliveries, d)
	d.server.deliveryMu.Unlock()
}

func (s *Server) invalidateDeliveries(selected identity.Audience) {
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	for d := range s.deliveries {
		if d.audience != selected.Key() {
			continue
		}
		d.obsolete.Store(true)
		if d.connection != nil {
			_ = d.connection.Close()
		}
	}
}

func (d *responseDelivery) write(w http.ResponseWriter, body []byte) {
	d.writeRepresentation(w, body, "", nil)
}

// If-None-Match uses weak comparison for GET and HEAD. Our opaque tags
// contain only hex digits. Match a complete tag, never a substring.
func matchesETag(headers []string, tag string) bool {
	opaque := strings.TrimPrefix(tag, "W/")
	for _, header := range headers {
		for item := range strings.SplitSeq(header, ",") {
			item = strings.TrimSpace(item)
			if item == "*" || strings.TrimPrefix(item, "W/") == opaque {
				return true
			}
		}
	}
	return false
}

func (d *responseDelivery) writeRepresentation(w http.ResponseWriter, body []byte, tag string, validators []string) {
	if !d.server.revalidateRead(w, d.ctx, d.view) {
		return
	}
	if !d.current() {
		// The caller set the success body's cache headers before deciding;
		// writeError replaces them so the transient 503 is never stored.
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "audience policy changed; retry request")
		return
	}
	// A 304 renews the cached representation. It must pass the same
	// policy and authorization gates as returning the bytes.
	if tag != "" {
		w.Header().Set("ETag", tag)
		if matchesETag(validators, tag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if d.head {
		return
	}
	if _, err := w.Write(body); err == nil {
		// Flush while the transport is still registered for revocation. net/http
		// otherwise flushes small buffered bodies after the handler has returned.
		_ = http.NewResponseController(w).Flush()
	}
}

// verifyRead accepts both legacy authorizers and providers that distinguish
// service failures from authoritative denials.
func (s *Server) verifyRead(ctx context.Context, token string) (identity.ReadPrincipal, bool, error) {
	if provider, ok := s.readAuth.(interface {
		VerifyRead(context.Context, string) (identity.ReadPrincipal, bool, error)
	}); ok {
		return provider.VerifyRead(ctx, token)
	}
	p, ok := s.readAuth.AuthorizeRead(ctx, token)
	return p, ok, ctx.Err()
}

func readUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeError(w, http.StatusServiceUnavailable, "read authorization unavailable")
}

// Recheck the exact principal after query and encoding, before committing
// headers. Anonymous public and explicitly embedded views have no bearer.
func (s *Server) revalidateRead(w http.ResponseWriter, ctx context.Context, view requestView) bool {
	if view.token == "" {
		return true
	}
	p, ok, err := s.verifyRead(ctx, view.token)
	if err != nil || ctx.Err() != nil {
		readUnavailable(w)
		return false
	}
	if !ok || !p.AuthorizationEqual(view.principal) || (view.audience.Kind != "" && !p.Allows(view.audience)) {
		writeError(w, http.StatusForbidden, "read authorization changed; retry with current credentials")
		return false
	}
	return true
}
