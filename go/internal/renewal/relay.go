// Package renewal carries device operations between an authenticated collector
// session and navcontrol over a local Unix socket. It has no operator methods.
package renewal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/ptudor/navlistener/internal/strictjson"
)

const IDSize = 32
const MaxCSR = 1024
const MaxDER = 1400
const MaxOffer = 1 + IDSize + 2*((MaxDER+2)/3*4) + 1

type Request struct {
	Action      string `json:"action"`
	Observer    string `json:"observer"`
	Enrollment  string `json:"enrollment"`
	Issuer      string `json:"issuer"`
	Fingerprint string `json:"fingerprint"`
	ID          string `json:"id,omitempty"`
	CSR         string `json:"csr,omitempty"`
}

type Reply struct {
	Allowed bool   `json:"allowed,omitempty"`
	ID      string `json:"id,omitempty"`
	Action  string `json:"action,omitempty"`
	Leaves  string `json:"leaves,omitempty"`
}

type Exchange func(context.Context, Request) (Reply, error)

func ValidID(s string) bool {
	if len(s) != IDSize {
		return false
	}
	for _, b := range []byte(s) {
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}

func Client(path string) Exchange {
	dial := net.Dialer{Timeout: time.Second}
	httpClient := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		DialContext:     func(ctx context.Context, _, _ string) (net.Conn, error) { return dial.DialContext(ctx, "unix", path) },
		MaxConnsPerHost: 16, MaxIdleConnsPerHost: 4, IdleConnTimeout: 30 * time.Second,
	}}
	return func(ctx context.Context, q Request) (Reply, error) {
		var out Reply
		body, err := json.Marshal(q)
		if err != nil {
			return out, err
		}
		req, err := http.NewRequestWithContext(ctx, "POST", "http://localhost/device", bytes.NewReader(body))
		if err != nil {
			return out, err
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return out, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return out, errors.New("device renewal relay unavailable")
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 8193))
		if err != nil || len(raw) > 8192 || strictjson.Decode(raw, &out) != nil {
			return Reply{}, errors.New("invalid renewal reply")
		}
		return out, nil
	}
}

func Handler(exchange Exchange) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/device" || r.Method != "POST" {
			http.NotFound(w, r)
			return
		}
		var q Request
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil || strictjson.Decode(raw, &q) != nil {
			http.Error(w, "invalid device request", 400)
			return
		}
		result, err := exchange(r.Context(), q)
		if err != nil {
			http.Error(w, "device request unavailable", 503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	})
}
